// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package miner

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

const (
	// resultQueueSize is the size of channel listening to sealing result.
	resultQueueSize = 10

	// txChanSize is the size of channel listening to NewTxsEvent.
	txChanSize = 4096

	// chainHeadChanSize is the size of channel listening to ChainHeadEvent.
	chainHeadChanSize = 10

	// resubmitAdjustChanSize is the size of resubmitting interval adjustment channel.
	resubmitAdjustChanSize = 10

	// minRecommitInterval is the minimal time interval to recreate the sealing block with
	// any newly arrived transactions.
	minRecommitInterval = 1 * time.Second

	// maxRecommitInterval is the maximum time interval to recreate the sealing block with
	// maxRecommitInterval is the maximum time interval to recreate the sealing block with
	// any newly arrived transactions.
	maxRecommitInterval = 15 * time.Second

	// intervalAdjustRatio is the impact a single interval adjustment has on sealing work
	// resubmitting interval.
	intervalAdjustRatio = 0.1

	// intervalAdjustBias is applied during the new resubmit interval calculation in favor of
	// increasing upper limit or decreasing lower limit so that the limit can be reachable.
	intervalAdjustBias = 200 * 1000.0 * 1000.0

	// staleThreshold is the maximum depth of the acceptable stale block.
	staleThreshold = 7
)

var (
	errBlockInterruptedByNewHead  = errors.New("new head arrived while building block")
	errBlockInterruptedByRecommit = errors.New("recommit interrupt while building block")
	errBlockInterruptedByTimeout  = errors.New("timeout while building block")
	errUnauthorizedSigner         = errors.New("unauthorized signer")
)

// task contains all information for consensus engine sealing and result submitting.
type task struct {
	receipts  []*types.Receipt
	state     *state.StateDB
	block     *types.Block
	createdAt time.Time
	phases    phaseTimings // BBT: phase-metrics — build-side per-phase durations, carried to resultLoop
}

// phaseTimings captures the wall-clock cost of the build-side block-production
// phases for a single block, so the whole slot can later be decomposed into a
// stacked bar (prepare | fill | finalize | seal | insert). The build-side
// phases (prepare, fill, finalize) are measured inside generateWork; seal and
// insert are measured in resultLoop where the sealed block lands, and are not
// carried here. deadlineFired records whether the slot-deadline timer (the
// --miner.delayleftover feature) cut transaction packing short, i.e. the block
// hit MECO and shipped partial.
//
// BBT: phase-metrics
type phaseTimings struct {
	prepare       time.Duration
	fill          time.Duration
	finalize      time.Duration
	deadlineFired bool
}

// newWorkReq represents a request for new sealing work submitting with relative interrupt notifier.
type newWorkReq struct {
	interrupt *atomic.Int32
	timestamp int64
}

// intervalAdjust represents a resubmitting interval adjustment.
type intervalAdjust struct {
	ratio float64
	inc   bool
}

// worker is the main object which takes care of submitting new work to consensus
// engine and gathering the sealing result. It owns four long-lived goroutines
// (mainLoop, newWorkLoop, taskLoop, resultLoop) that run for the full lifetime of
// the worker (from newWorker to close).
type worker struct {
	miner *Miner // back-reference; used to call generateWork, access chain/engine

	// Coinbase for sealing new blocks.
	coinbase   common.Address
	coinbaseMu sync.RWMutex

	// Snapshot of the latest pre-seal block (for PendingBlock / PendingBlockAndReceipts).
	snapshotMu       sync.RWMutex
	snapshotBlock    *types.Block
	snapshotReceipts types.Receipts
	snapshotState    *state.StateDB

	// Feed for logs emitted by transactions in the pending block.
	pendingLogsFeed event.Feed

	// Subscriptions (registered in newWorker, torn down in mainLoop).
	txsCh        chan core.NewTxsEvent
	txsSub       event.Subscription
	chainHeadCh  chan core.ChainHeadEvent
	chainHeadSub event.Subscription

	// Internal goroutine pipeline channels.
	newWorkCh          chan *newWorkReq     // newWorkLoop → mainLoop
	taskCh             chan *task           // mainLoop → taskLoop
	resultCh           chan *types.Block    // taskLoop (engine.Seal) → resultLoop
	startCh            chan struct{}        // worker.start() → newWorkLoop
	exitCh             chan struct{}        // closed by close() to terminate all goroutines
	resubmitIntervalCh chan time.Duration   // SetRecommitInterval → newWorkLoop
	resubmitAdjustCh   chan *intervalAdjust // internal feedback → newWorkLoop

	// Pending seal tasks: sealhash → task (used by resultLoop to get elapsed time).
	pendingTasksMu sync.RWMutex
	pendingTasks   map[common.Hash]*task

	// Atomic counters.
	running atomic.Bool  // true while Start has been called and Stop has not
	newTxs  atomic.Int32 // new-arrival tx count since last sealing work submit

	// WaitGroup for the four goroutines; used by close().
	wg sync.WaitGroup

	// BBT: phase-metrics — optional per-block phase-timing writer (nil unless
	// --miner.blockprofile.influxdb.endpoint is set). resultLoop feeds it via a
	// non-blocking record(); close() tears it down.
	profiler *blockProfiler
}

// newWorker creates a worker, subscribes to chain events, and launches the four
// sealing goroutines. The goroutines run until close() is called.
func newWorker(miner *Miner) *worker {
	w := &worker{
		miner:              miner,
		txsCh:              make(chan core.NewTxsEvent, txChanSize),
		chainHeadCh:        make(chan core.ChainHeadEvent, chainHeadChanSize),
		newWorkCh:          make(chan *newWorkReq),
		taskCh:             make(chan *task),
		resultCh:           make(chan *types.Block, resultQueueSize),
		startCh:            make(chan struct{}, 1),
		exitCh:             make(chan struct{}),
		resubmitIntervalCh: make(chan time.Duration),
		resubmitAdjustCh:   make(chan *intervalAdjust, resubmitAdjustChanSize),
		pendingTasks:       make(map[common.Hash]*task),
	}
	w.txsSub = miner.txpool.SubscribeTransactions(w.txsCh, true)
	w.chainHeadSub = miner.chain.SubscribeChainHeadEvent(w.chainHeadCh)

	recommit := miner.config.Recommit
	if recommit < minRecommitInterval {
		log.Warn("Sanitizing miner recommit interval", "provided", recommit, "updated", minRecommitInterval)
		recommit = minRecommitInterval
	}

	// BBT: deadline-interrupt — log when the opt-in deadline feature is active
	// so operators can confirm it from startup logs. Implies the recommit cycle
	// is disabled (see newWorkLoop).
	if miner.config.DelayLeftOver != nil {
		log.Info("miner: deadline-bounded block production enabled (recommit cycle disabled)",
			"delayLeftOver", *miner.config.DelayLeftOver)
	}

	// BBT: phase-metrics — start the per-block InfluxDB profiler if configured.
	// A setup failure (bad endpoint) is logged and the feature is left off
	// rather than aborting node startup — profiling must never gate mining.
	if miner.config.BlockProfile != nil {
		if p, err := newBlockProfiler(miner.config.BlockProfile); err != nil {
			log.Error("miner/blockprofile: disabled (setup failed)", "err", err)
		} else {
			w.profiler = p
		}
	}

	w.wg.Add(4)
	go w.mainLoop()
	go w.newWorkLoop(recommit)
	go w.resultLoop()
	go w.taskLoop()
	return w
}

// setCoinbase updates the coinbase address used when sealing new blocks.
func (w *worker) setCoinbase(addr common.Address) {
	w.coinbaseMu.Lock()
	w.coinbase = addr
	w.coinbaseMu.Unlock()
}

// getCoinbase returns the coinbase address used when sealing new blocks.
func (w *worker) getCoinbase() common.Address {
	w.coinbaseMu.RLock()
	defer w.coinbaseMu.RUnlock()
	return w.coinbase
}

// setRecommitInterval sends a new recommit interval to newWorkLoop.
// Blocks until newWorkLoop receives it or the worker is closed.
func (w *worker) setRecommitInterval(interval time.Duration) {
	select {
	case w.resubmitIntervalCh <- interval:
	case <-w.exitCh:
	}
}

// start sets the running flag and triggers initial sealing work.
func (w *worker) start() {
	w.running.Store(true)
	w.startCh <- struct{}{}
}

// stop clears the running flag. Goroutines continue to run but will not
// produce new sealed blocks.
func (w *worker) stop() {
	w.running.Store(false)
}

// isRunning reports whether the worker is actively producing blocks.
func (w *worker) isRunning() bool { return w.running.Load() }

// close terminates all four goroutines and waits for them to exit.
// Must be called exactly once.
func (w *worker) close() {
	w.running.Store(false)
	close(w.exitCh)
	w.wg.Wait()
	// BBT: phase-metrics — drain and stop the profiler after the sealing
	// goroutines (which feed it) have exited, so no record() races the close.
	w.profiler.close()
}

// updateSnapshot saves a snapshot of the latest pre-seal work so that
// PendingBlock / PendingBlockAndReceipts always return the freshest state.
func (w *worker) updateSnapshot(r *newPayloadResult) {
	w.snapshotMu.Lock()
	defer w.snapshotMu.Unlock()
	w.snapshotBlock = r.block
	w.snapshotReceipts = r.receipts
	if r.stateDB != nil {
		w.snapshotState = r.stateDB.Copy()
	}
}

// pendingBlock returns the latest pre-seal snapshot block.
func (w *worker) pendingBlock() *types.Block {
	w.snapshotMu.RLock()
	defer w.snapshotMu.RUnlock()
	return w.snapshotBlock
}

// pendingBlockAndReceipts returns the latest pre-seal snapshot block and receipts.
func (w *worker) pendingBlockAndReceipts() (*types.Block, types.Receipts) {
	w.snapshotMu.RLock()
	defer w.snapshotMu.RUnlock()
	return w.snapshotBlock, w.snapshotReceipts
}

// recalcRecommit recalculates the resubmitting interval upon feedback.
func recalcRecommit(minRecommit, prev time.Duration, target float64, inc bool) time.Duration {
	var (
		prevF = float64(prev.Nanoseconds())
		next  float64
	)
	if inc {
		next = prevF*(1-intervalAdjustRatio) + intervalAdjustRatio*(target+intervalAdjustBias)
		max := float64(maxRecommitInterval.Nanoseconds())
		if next > max {
			next = max
		}
	} else {
		next = prevF*(1-intervalAdjustRatio) + intervalAdjustRatio*(target-intervalAdjustBias)
		min := float64(minRecommit.Nanoseconds())
		if next < min {
			next = min
		}
	}
	return time.Duration(int64(next))
}

// ---------------------------------------------------------------------------
// The four long-lived goroutines
// ---------------------------------------------------------------------------

// newWorkLoop is a standalone goroutine that submits new sealing work upon
// received events (chain head, recommit timer, explicit start signal).
func (w *worker) newWorkLoop(recommit time.Duration) {
	defer w.wg.Done()
	var (
		interrupt   *atomic.Int32
		minRecommit = recommit
		timestamp   int64
	)

	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C // discard the initial tick

	// commit aborts any in-flight transaction execution with the given signal
	// and submits a fresh work request.
	commit := func(s int32) {
		if interrupt != nil {
			interrupt.Store(s)
		}
		interrupt = new(atomic.Int32)
		select {
		case w.newWorkCh <- &newWorkReq{interrupt: interrupt, timestamp: timestamp}:
		case <-w.exitCh:
			return
		}
		// BBT: deadline-interrupt — when the feature is active the recommit
		// cycle is disabled (the timer is never re-armed): on clique with
		// sleep-and-sign seal and 1s slots the recommit timer aligns with the
		// slot boundary and only issues mid-slot commitWorks that fire the
		// deadline timer immediately, producing empty competing seals that race
		// the legitimate full block. Leaving the timer stopped makes the
		// recommit branch inert so exactly one commitWork runs per slot, driven
		// only by ChainHeadEvent.
		if w.miner.config.DelayLeftOver == nil {
			timer.Reset(recommit)
		}
		w.newTxs.Store(0)
	}
	// clearPending removes stale pending tasks.
	clearPending := func(number uint64) {
		w.pendingTasksMu.Lock()
		for h, t := range w.pendingTasks {
			if t.block.NumberU64()+staleThreshold <= number {
				delete(w.pendingTasks, h)
			}
		}
		w.pendingTasksMu.Unlock()
	}

	for {
		select {
		case <-w.startCh:
			clearPending(w.miner.chain.CurrentBlock().Number.Uint64())
			timestamp = time.Now().Unix()
			commit(commitInterruptNewHead)

		case head := <-w.chainHeadCh:
			// Only build sealing work if mining is actually started. Without this
			// guard a node that is merely syncing/following the chain (no --mine,
			// no miner_start) would try to seal on every imported block and spam
			// "Clique: failed to build sealing block" (it isn't the in-turn
			// validator). Mirrors the isRunning() gate on the recommit timer below.
			if !w.isRunning() {
				continue
			}
			clearPending(head.Header.Number.Uint64())
			timestamp = time.Now().Unix()
			commit(commitInterruptNewHead)

		case <-timer.C:
			// BBT: deadline-interrupt — when the feature is active this branch
			// is unreachable: the timer is never re-armed (see commit closure
			// above), so the recommit cadence cannot fight the slot-deadline
			// timer. The guard here is belt-and-suspenders for the event that
			// the timer fires once before being abandoned.
			if w.miner.config.DelayLeftOver != nil {
				continue
			}
			// Recommit: only if running and there are new transactions.
			if w.isRunning() && w.miner.chainConfig.Clique.Period > 0 {
				if w.newTxs.Load() == 0 {
					timer.Reset(recommit)
					continue
				}
				commit(commitInterruptResubmit)
			}

		case interval := <-w.resubmitIntervalCh:
			if interval < minRecommitInterval {
				log.Warn("Sanitizing miner recommit interval", "provided", interval, "updated", minRecommitInterval)
				interval = minRecommitInterval
			}
			log.Info("Miner recommit interval update", "from", minRecommit, "to", interval)
			minRecommit, recommit = interval, interval

		case adjust := <-w.resubmitAdjustCh:
			if adjust.inc {
				before := recommit
				target := float64(recommit.Nanoseconds()) / adjust.ratio
				recommit = recalcRecommit(minRecommit, recommit, target, true)
				log.Trace("Increase miner recommit interval", "from", before, "to", recommit)
			} else {
				before := recommit
				recommit = recalcRecommit(minRecommit, recommit, float64(minRecommit.Nanoseconds()), false)
				log.Trace("Decrease miner recommit interval", "from", before, "to", recommit)
			}

		case <-w.exitCh:
			return
		}
	}
}

// mainLoop is responsible for generating and submitting sealing work based on
// the events received from newWorkLoop.
func (w *worker) mainLoop() {
	defer w.wg.Done()
	defer w.txsSub.Unsubscribe()
	defer w.chainHeadSub.Unsubscribe()

	for {
		select {
		case req := <-w.newWorkCh:
			w.commitWork(req.interrupt, req.timestamp)

		case ev := <-w.txsCh:
			// Count new transactions so the recommit timer knows whether to
			// resubmit. (When not running we could incrementally apply txs to
			// the pending snapshot, but that is a future optimisation.)
			w.newTxs.Add(int32(len(ev.Txs)))

		case <-w.exitCh:
			return
		case <-w.txsSub.Err():
			return
		case <-w.chainHeadSub.Err():
			return
		}
	}
}

// taskLoop is a standalone goroutine that fetches sealing tasks from mainLoop
// and submits them to the consensus engine.
func (w *worker) taskLoop() {
	defer w.wg.Done()
	var (
		stopCh chan struct{}
		prev   common.Hash
	)
	// interrupt aborts the in-flight sealing task.
	interrupt := func() {
		if stopCh != nil {
			close(stopCh)
			stopCh = nil
		}
	}
	for {
		select {
		case t := <-w.taskCh:
			sealHash := w.miner.engine.SealHash(t.block.Header())
			// Reject duplicate sealing work due to resubmitting.
			if sealHash == prev {
				continue
			}
			interrupt()
			stopCh, prev = make(chan struct{}), sealHash

			w.pendingTasksMu.Lock()
			w.pendingTasks[sealHash] = t
			w.pendingTasksMu.Unlock()

			if err := w.miner.engine.Seal(w.miner.chain, t.block, w.resultCh, stopCh); err != nil {
				log.Warn("Block sealing failed", "err", err)
				w.pendingTasksMu.Lock()
				delete(w.pendingTasks, sealHash)
				w.pendingTasksMu.Unlock()
			}

		case <-w.exitCh:
			interrupt()
			return
		}
	}
}

// resultLoop is a standalone goroutine that handles sealing results and inserts
// the sealed block into the canonical chain.
func (w *worker) resultLoop() {
	defer w.wg.Done()
	for {
		select {
		case block := <-w.resultCh:
			// Short circuit when receiving empty result.
			if block == nil {
				continue
			}
			// BBT: phase-metrics — timestamp the moment the sealed block returns
			// from the engine, so the seal window (sign + hold until header.Time)
			// can be measured as recvTime - task.createdAt, separate from the
			// subsequent write (DB commit) time.
			recvTime := time.Now()
			// Short circuit when receiving duplicate result caused by resubmitting.
			if w.miner.chain.HasBlock(block.Hash(), block.NumberU64()) {
				continue
			}
			var (
				sealhash = w.miner.engine.SealHash(block.Header())
				hash     = block.Hash()
			)
			w.pendingTasksMu.RLock()
			task, exist := w.pendingTasks[sealhash]
			w.pendingTasksMu.RUnlock()
			if !exist {
				log.Error("Block found but no relative pending task", "number", block.Number(), "sealhash", sealhash, "hash", hash)
				continue
			}
			// Different block could share same sealhash, deep copy here to prevent write-write conflict.
			var (
				receipts = make([]*types.Receipt, len(task.receipts))
				logs     []*types.Log
			)
			for i, taskReceipt := range task.receipts {
				receipt := new(types.Receipt)
				receipts[i] = receipt
				*receipt = *taskReceipt

				// add block location fields
				receipt.BlockHash = hash
				receipt.BlockNumber = block.Number()
				receipt.TransactionIndex = uint(i)

				// Update the block hash in all logs since it is now available and not when the
				// receipt/log of individual transactions were created.
				receipt.Logs = make([]*types.Log, len(taskReceipt.Logs))
				for j, taskLog := range taskReceipt.Logs {
					l := new(types.Log)
					receipt.Logs[j] = l
					*l = *taskLog
					l.BlockHash = hash
				}
				logs = append(logs, receipt.Logs...)
			}
			// Commit block and state to database.
			writeStart := time.Now()
			_, err := w.miner.chain.WriteBlockAndSetHead(block, receipts, logs, task.state, true)
			if err != nil {
				log.Error("Failed writing block to chain", "err", err)
				continue
			}
			log.Info("Successfully sealed new block", "number", block.Number(), "sealhash", sealhash, "hash", hash,
				"txs", len(block.Transactions()), "elapsed", common.PrettyDuration(time.Since(task.createdAt)))

			// BBT: deadline-interrupt — write-elapsed + slot-slack telemetry.
			// pastHeaderTime = now - header.Time. On clique with
			// sleep-and-sign seal, Seal sleeps until exactly header.Time then
			// signs, so by the time the block is inserted we are always at
			// least writeElapsed past header.Time — a small structural
			// lateness that is not a problem. The smoking-gun condition is
			// whether we've eaten into the next slot's safety budget, i.e.
			// pastHeaderTime > DelayLeftOver: then the next commitWork's
			// deadline timer fires effectively immediately. The threshold
			// defaults to DefaultDelayLeftOver when the feature is off so the
			// Warn still fires on genuinely catastrophic slowdowns. This
			// signal is independent of the deadline-interrupt feature.
			writeElapsed := time.Since(writeStart)
			pastHeaderTime := time.Since(time.Unix(int64(block.Time()), 0))
			lateThreshold := DefaultDelayLeftOver
			if w.miner.config.DelayLeftOver != nil {
				lateThreshold = *w.miner.config.DelayLeftOver
			}
			if pastHeaderTime > lateThreshold {
				log.Warn("miner/phase block finished AFTER header.Time + DelayLeftOver — chain behind schedule",
					"number", block.Number(), "txs", len(block.Transactions()),
					"gas", block.GasUsed(), "writeElapsed", common.PrettyDuration(writeElapsed),
					"pastHeaderTime", common.PrettyDuration(pastHeaderTime),
					"threshold", common.PrettyDuration(lateThreshold))
			} else {
				log.Info("miner/phase block write complete",
					"number", block.Number(), "txs", len(block.Transactions()),
					"gas", block.GasUsed(), "writeElapsed", common.PrettyDuration(writeElapsed),
					"pastHeaderTime", common.PrettyDuration(pastHeaderTime))
			}

			// BBT: phase-metrics — emit the full per-phase breakdown for this
			// block. The build-side phases (prepare/fill/finalize) travel on
			// the task from generateWork; hold, signRel and insert are
			// derived here.
			//
			// Split the old single "seal" window (createdAt → sealed
			// block received) into hold and signRel. We do NOT measure
			// the wait directly — it happens inside clique.Seal's
			// goroutine. We RECONSTRUCT it from the clique contract
			// "sleep until header.Time, then release": the deliberate
			// wait is the gap from build-done (createdAt) to the slot
			// boundary (header.Time); the release lands just past
			// header.Time by the signing + scheduling cost. Hence:
			//   hold    = header.Time - createdAt   (leftover headroom)
			//   signRel = recvTime   - header.Time  (sign + scheduling)
			// Exact for the common case (in-turn, local signer). Extra
			// in-engine waits the miner can't see — out-of-turn wiggle,
			// the post-Chaophraya OfficialNode window, slashing waits —
			// inflate release past header.Time and fall into signRel. A
			// block built past its own slot has no headroom: hold = 0.
			headerTime := time.Unix(int64(block.Time()), 0)
			var hold, signRel time.Duration
			if task.createdAt.Before(headerTime) {
				hold = headerTime.Sub(task.createdAt)
				if signRel = recvTime.Sub(headerTime); signRel < 0 {
					signRel = 0
				}
			} else {
				signRel = recvTime.Sub(task.createdAt)
			}
			slack := -pastHeaderTime // +ve landed early, -ve landed late

			// BBT: cross-node handoff — raw timings of the handoff from the peer's
			// parent block to this block's build:
			//   parentArrival = parent.ReceivedAt - parent.Time: gossip+propagation
			//                   latency of the peer's parent block.
			//   parentImport  = time this node spent validating+inserting the peer's
			//                   parent block. Both zero when we sealed the parent
			//                   ourselves (no handoff).
			var parentArrival, parentImport time.Duration
			if parent := w.miner.chain.GetHeaderByHash(block.ParentHash()); parent != nil {
				if arrival, importDur, ok := w.miner.chain.ImportTiming(block.ParentHash()); ok {
					if !arrival.IsZero() {
						parentArrival = arrival.Sub(time.Unix(int64(parent.Time), 0))
					}
					parentImport = importDur
				}
			}
			w.recordBlockPhases(block, task.phases, hold, signRel, writeElapsed, slack)

			// BBT: phase-metrics — per-block point for the "by block"
			// dashboard (non-blocking; dropped if the writer is behind).
			if w.profiler != nil {
				w.profiler.record(phaseSample{
					number:        block.NumberU64(),
					blockTime:     block.Time(),
					prepare:       task.phases.prepare,
					fill:          task.phases.fill,
					finalize:      task.phases.finalize,
					hold:          hold,
					signRel:       signRel,
					insert:        writeElapsed,
					slack:         slack,
					txs:           len(block.Transactions()),
					gas:           block.GasUsed(),
					deadline:      task.phases.deadlineFired,
					parentArrival: parentArrival,
					parentImport:  parentImport,
				})
			}

		case <-w.exitCh:
			return
		}
	}
}

// commitWork builds one clique block on top of the current head, verifies we
// are the in-turn signer, updates the pending snapshot, and sends the task to
// taskLoop for sealing.
func (w *worker) commitWork(interrupt *atomic.Int32, timestamp int64) {
	// Set the coinbase if the worker is running or it's required.
	var coinbase common.Address
	if w.isRunning() {
		w.coinbaseMu.RLock()
		coinbase = w.coinbase
		w.coinbaseMu.RUnlock()
		if coinbase == (common.Address{}) {
			log.Error("Refusing to mine without coinbase")
			return
		}
	}

	head := w.miner.chain.CurrentHeader()
	ts := uint64(timestamp)
	if head.Time >= ts {
		ts = head.Time + 1
	}

	// BBT: deadline-interrupt — when the feature is enabled, thread the
	// newWorkLoop-supplied interrupt into generateWork so transaction packing
	// stops at the slot deadline (header.Time-DelayLeftOver, armed inside
	// generateWork once the real header exists) and the partial block ships on
	// time. When disabled (DelayLeftOver == nil) the interrupt is NOT passed, so
	// generateWork falls back to its original config.Recommit local timer —
	// keeping this path byte-identical to current behavior.
	var genInterrupt *atomic.Int32
	if w.miner.config.DelayLeftOver != nil {
		genInterrupt = interrupt
	}

	result := w.miner.generateWork(context.Background(), &generateParams{
		timestamp:  ts,
		forceTime:  false,
		parentHash: head.Hash(),
		coinbase:   coinbase,
		random:     common.Hash{},
		noTxs:      false,
		interrupt:  genInterrupt,
		inturnOnly: true,
	}, false)

	if result.err != nil {
		if errors.Is(result.err, errUnauthorizedSigner) {
			return
		}
		log.Error("Clique: failed to build sealing block", "err", result.err)
		return
	}

	// Always refresh the pending snapshot so RPC pending queries see the latest state,
	// even while the miner is paused.
	w.updateSnapshot(result)

	// Submit the generated block for consensus sealing only if the worker is running.
	w.commit(result, coinbase)
}

// commit submits the generated block to taskLoop for sealing. It is a no-op
// when the worker is not running (mirrors go-ethereum-13's w.commit pattern).
func (w *worker) commit(result *newPayloadResult, coinbase common.Address) {
	if !w.isRunning() {
		return
	}
	// For PoSA (Clique), only seal when we're the in-turn signer.
	if posa, ok := w.miner.engine.(consensus.PoSA); ok {
		if !posa.IsInturn(w.miner.chain, result.block.Header(), coinbase) {
			log.Debug("Clique: not in-turn, skipping seal")
			return
		}
	}
	select {
	case w.taskCh <- &task{
		receipts:  result.receipts,
		state:     result.stateDB,
		block:     result.block,
		createdAt: time.Now(),
		phases:    result.phases, // BBT: phase-metrics
	}:
	case <-w.exitCh:
	}
}

// ---------------------------------------------------------------------------
// Block-building machinery (generateWork and helpers). These live on *Miner so
// payload_building.go and getPending() can call them without touching the
// sealing loop.
// ---------------------------------------------------------------------------

// maxBlobsPerBlock returns the maximum number of blobs per block.
func (miner *Miner) maxBlobsPerBlock(time uint64) int {
	maxBlobs := eip4844.MaxBlobsPerBlock(miner.chainConfig, time)
	if miner.config.MaxBlobsPerBlock != 0 {
		maxBlobs = miner.config.MaxBlobsPerBlock
	}
	return maxBlobs
}

// environment is the worker's current environment and holds all
// information of the sealing block generation.
type environment struct {
	signer   types.Signer
	state    *state.StateDB // apply state changes here
	tcount   int            // tx count in cycle
	size     uint64         // size of the block we are building
	gasPool  *core.GasPool  // available gas used to pack transactions
	coinbase common.Address
	evm      *vm.EVM

	header   *types.Header
	txs      []*types.Transaction
	receipts []*types.Receipt
	sidecars []*types.BlobTxSidecar
	blobs    int

	witness *stateless.Witness
}

// txFitsSize reports whether the transaction fits into the block size limit.
func (env *environment) txFitsSize(tx *types.Transaction) bool {
	return env.size+tx.Size() < params.MaxBlockSize-maxBlockSizeBufferZone
}

// discard terminates the background threads before discarding it.
func (env *environment) discard() {
	env.state.StopPrefetcher()
}

const (
	commitInterruptNone int32 = iota
	commitInterruptNewHead
	commitInterruptResubmit
	commitInterruptTimeout
)

// Block size is capped by the protocol at params.MaxBlockSize. When producing blocks, we
// try to say below the size including a buffer zone, this is to avoid going over the
// maximum size with auxiliary data added into the block.
const maxBlockSizeBufferZone = 1_000_000

// newPayloadResult is the result of payload generation.
type newPayloadResult struct {
	err      error
	block    *types.Block
	fees     *big.Int               // total block fees
	sidecars []*types.BlobTxSidecar // collected blobs of blob transactions
	stateDB  *state.StateDB         // StateDB after executing the transactions
	receipts []*types.Receipt       // Receipts collected during construction
	requests [][]byte               // Consensus layer requests collected during block construction
	witness  *stateless.Witness     // Witness is an optional stateless proof
	phases   phaseTimings           // BBT: phase-metrics — per-phase build durations for this block
}

// generateParams wraps various settings for generating sealing task.
type generateParams struct {
	timestamp   uint64            // The timestamp for sealing task
	forceTime   bool              // Flag whether the given timestamp is immutable or not
	parentHash  common.Hash       // Parent block hash, empty means the latest chain head
	coinbase    common.Address    // The fee recipient address for including transaction
	random      common.Hash       // The randomness generated by beacon chain, empty before the merge
	withdrawals types.Withdrawals // List of withdrawals to include in block (shanghai field)
	beaconRoot  *common.Hash      // The beacon root (cancun field).
	slotNum     *uint64           // The slot number (amsterdam field).
	noTxs       bool              // Flag whether an empty block without any transaction is expected

	// BBT: deadline-interrupt — externally-owned interrupt for the clique mining
	// loop. When non-nil, generateWork packs transactions against THIS interrupt
	// (armed by commitWork's scheduleStopTimer at the slot deadline) instead of
	// creating its own config.Recommit-based timer. Left nil by the payload
	// paths (getPending/buildPayload), which keep their original behavior — so
	// the disabled path stays byte-identical.
	interrupt *atomic.Int32

	// inturnOnly makes generateWork stop with errUnauthorizedSigner, right after
	// the header is prepared, when this node may not seal the block. Set by the
	// clique mining loop only; the payload paths (getPending/buildPayload) build
	// anyway.
	inturnOnly bool
}

// scheduleStopTimer arms a time.AfterFunc that flips the interrupt to
// commitInterruptTimeout when the block's time budget elapses, computed as
// header.Time minus the configured DelayLeftOver safety margin.
//
// Returns nil (a no-op) if the feature is disabled (DelayLeftOver == nil), the
// engine doesn't support deadlines, or the deadline has already passed. In the
// already-passed case it fires the interrupt IMMEDIATELY via CAS so the
// in-flight commitTransactions returns at once and the block still seals —
// rather than the loop hanging on an expired slot forever.
//
// Engine support is detected by type-assertion to *clique.Clique rather than
// adding Delay() to the consensus.Engine interface — keeps the change
// clique-scoped and avoids touching ethash / beacon.
//
// DelayLeftOver, when non-nil, is guaranteed positive (validated at flag-parse
// time in cmd/utils.setMiner) so there is no <=0 guard here.
//
// BBT: deadline-interrupt
func (miner *Miner) scheduleStopTimer(header *types.Header, interrupt *atomic.Int32) *time.Timer {
	if interrupt == nil || miner.config.DelayLeftOver == nil {
		return nil
	}
	c, ok := miner.engine.(*clique.Clique)
	if !ok {
		return nil
	}
	delay := c.Delay(miner.chain, header, *miner.config.DelayLeftOver)
	if delay <= 0 {
		// Deadline already passed — fire immediately so commitTransactions
		// returns without doing any work and the chain still advances (guards
		// against the chain-halt-on-expired-slot case). CAS so a peer-driven
		// NewHead or a resubmit that landed first wins.
		interrupt.CompareAndSwap(commitInterruptNone, commitInterruptTimeout)
		return nil
	}
	return time.AfterFunc(delay, func() {
		interrupt.CompareAndSwap(commitInterruptNone, commitInterruptTimeout)
	})
}

// generateWork generates a sealing block based on the given parameters.
func (miner *Miner) generateWork(ctx context.Context, genParam *generateParams, witness bool) (result *newPayloadResult) {
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.generateWork")
	defer func() {
		if result != nil && result.err == nil {
			span.SetAttributes(
				telemetry.Int64Attribute("txs.count", int64(len(result.block.Transactions()))),
				telemetry.Int64Attribute("gas.used", int64(result.block.GasUsed())),
				telemetry.StringAttribute("fees", result.fees.String()),
			)
		}
		if result != nil {
			spanEnd(&result.err)
		} else {
			spanEnd(nil)
		}
	}()
	// BBT: phase-metrics — measure each build phase so resultLoop can emit the
	// per-block stacked-bar breakdown. Cheap wall-clock deltas; measured on
	// every generateWork call (including the payload/pending paths) but only
	// emitted for sealed blocks in resultLoop.
	var phases phaseTimings

	prepareStart := time.Now()
	work, err := miner.prepareWork(ctx, genParam, witness)
	if err != nil {
		return &newPayloadResult{err: err}
	}
	phases.prepare = time.Since(prepareStart)
	defer work.discard()

	// Check that this node may seal the block before filling and finalizing it.
	// FinalizeAndAssemble sends system transactions from the coinbase
	// (distributeReward), which StakeManager rejects for an address that is not
	// a validator, so a node that cannot seal would log a failed build on every
	// block that carries fees.
	if genParam.inturnOnly {
		if posa, ok := miner.engine.(consensus.PoSA); ok && !posa.IsInturn(miner.chain, work.header, genParam.coinbase) {
			return &newPayloadResult{err: errUnauthorizedSigner}
		}
	}

	// Check withdrawals fit max block size.
	// Due to the cap on withdrawal count, this can actually never happen, but we still need to
	// check to ensure the CL notices there's a problem if the withdrawal cap is ever lifted.
	maxBlockSize := params.MaxBlockSize - maxBlockSizeBufferZone
	if genParam.withdrawals.Size() > maxBlockSize {
		return &newPayloadResult{err: errors.New("withdrawals exceed max block size")}
	}
	// Also add size of withdrawals to work block size.
	work.size += uint64(genParam.withdrawals.Size())

	if !genParam.noTxs {
		// BBT: deadline-interrupt — when the caller supplies an interrupt (the
		// clique mining loop, commitWork), pack transactions against it and arm
		// a slot-deadline timer at header.Time-DelayLeftOver. The real header
		// (with the clique-adjusted Time) only exists after prepareWork, so the
		// timer is armed here rather than in commitWork. When no interrupt is
		// supplied (the payload paths, and the clique loop with the feature
		// disabled) the behavior is byte-identical to upstream: a fresh local
		// interrupt armed by a config.Recommit AfterFunc.
		interrupt := genParam.interrupt
		if interrupt == nil {
			interrupt = new(atomic.Int32)
			timer := time.AfterFunc(miner.config.Recommit, func() {
				interrupt.Store(commitInterruptTimeout)
			})
			defer timer.Stop()
		} else if stopTimer := miner.scheduleStopTimer(work.header, interrupt); stopTimer != nil {
			defer stopTimer.Stop()
		}

		fillStart := time.Now()
		err := miner.fillTransactions(ctx, interrupt, work)
		phases.fill = time.Since(fillStart)
		if errors.Is(err, errBlockInterruptedByTimeout) {
			// BBT: phase-metrics — record that this block hit MECO (the slot
			// deadline cut packing short) only when the deadline feature drove
			// it, so the stacked bar can flag partial blocks. A Recommit-timer
			// timeout on the disabled path is not a MECO event.
			phases.deadlineFired = genParam.interrupt != nil && miner.config.DelayLeftOver != nil
			// Partial block: ship whatever was applied so the block seals on
			// schedule (mirrors upstream's ship-on-timeout shape). The work env
			// below carries env.txs/receipts gathered so far into
			// FinalizeAndAssemble.
			if genParam.interrupt != nil && miner.config.DelayLeftOver != nil {
				// BBT: deadline-interrupt — the slot-deadline timer fired.
				// Expected, healthy behavior under load (the feature doing its
				// job), so log at Info, and report the budget actually in
				// force (DelayLeftOver) plus gas packed so far — not the
				// unrelated config.Recommit allowance, which would mislead
				// operators tuning --miner.delayleftover.
				log.Info("miner/phase commitTransactions interrupted by timeout",
					"number", work.header.Number, "txs", work.tcount,
					"gas", work.header.GasUsed,
					"delayLeftOver", common.PrettyDuration(*miner.config.DelayLeftOver))
			} else {
				log.Warn("Block building is interrupted", "number", work.header.Number,
					"txs", work.tcount, "allowance", common.PrettyDuration(miner.config.Recommit))
			}
		}
	}
	body := types.Body{Transactions: work.txs, Withdrawals: genParam.withdrawals}

	allLogs := make([]*types.Log, 0)
	for _, r := range work.receipts {
		allLogs = append(allLogs, r.Logs...)
	}

	finalizeStart := time.Now()
	// The receipts that come back include the ones for any system transactions the
	// engine appended, which work.receipts does not have. They are what the block's
	// ReceiptHash commits to, so they are what has to be persisted -- see the note
	// on fees below for why work.receipts is still the right input there.
	block, receipts, err := miner.engine.FinalizeAndAssemble(ctx, miner.chain, work.header, work.state, &body, work.receipts)
	if err != nil {
		return &newPayloadResult{err: err}
	}
	phases.finalize = time.Since(finalizeStart)
	return &newPayloadResult{
		block:    block,
		fees:     totalFees(block, work.receipts),
		phases:   phases,
		sidecars: work.sidecars,
		stateDB:  work.state,
		receipts: receipts,
		requests: nil, // Clique has no beacon CL; EIP-6110/7002/7251 requests are never collected
		witness:  work.witness,
	}
}

// prepareWork constructs the sealing task according to the given parameters,
// either based on the last chain head or specified parent. In this function
// the pending transactions are not filled yet, only the empty task returned.
func (miner *Miner) prepareWork(ctx context.Context, genParams *generateParams, witness bool) (result *environment, err error) {
	_, _, spanEnd := telemetry.StartSpan(ctx, "miner.prepareWork")
	defer spanEnd(&err)
	miner.confMu.RLock()
	defer miner.confMu.RUnlock()

	// Find the parent block for sealing task
	parent := miner.chain.CurrentBlock()
	if genParams.parentHash != (common.Hash{}) {
		block := miner.chain.GetBlockByHash(genParams.parentHash)
		if block == nil {
			return nil, errors.New("missing parent")
		}
		parent = block.Header()
	}
	// Sanity check the timestamp correctness, recap the timestamp
	// to parent+1 if the mutation is allowed.
	timestamp := genParams.timestamp
	if parent.Time >= timestamp {
		if genParams.forceTime {
			return nil, fmt.Errorf("invalid timestamp, parent %d given %d", parent.Time, timestamp)
		}
		timestamp = parent.Time + 1
	}
	// Construct the sealing block header.
	header := &types.Header{
		ParentHash: parent.Hash(),
		Number:     new(big.Int).Add(parent.Number, common.Big1),
		GasLimit:   core.CalcGasLimit(parent.GasLimit, miner.config.GasCeil),
		Time:       timestamp,
		Coinbase:   genParams.coinbase,
	}
	// Set the extra field.
	if len(miner.config.ExtraData) != 0 {
		header.Extra = miner.config.ExtraData
	}
	// Set the randomness field from the beacon chain if it's available.
	if genParams.random != (common.Hash{}) {
		header.MixDigest = genParams.random
	}
	// Set baseFee and GasLimit if we are on an EIP-1559 chain
	if miner.chainConfig.IsLondon(header.Number) {
		// Price the block with the parameters Prepare writes into its vanity. They
		// are kept local: miner.chainConfig is shared with the rest of the node.
		kip1559 := eip1559.HeaderParams(miner.chainConfig, parent)
		if config, ok := miner.engine.(consensus.EIP1559Config); ok {
			if p, err := config.EIP1559Config(miner.chain, parent); err == nil {
				kip1559 = eip1559.EIP1559Config{
					ElasticityMultiplier:     p.ElasticityMultiplier,
					BaseFee:                  p.BaseFee,
					BaseFeeChangeDenominator: p.BaseFeeChangeDenominator,
				}
			}
		}
		header.BaseFee = eip1559.CalcBaseFeeWithParams(miner.chainConfig, kip1559, parent)
		if !miner.chainConfig.IsLondon(parent.Number) {
			// Fork activation: gasLimit didn't represent "2x target" yet, so
			// rescale by the new elasticity outright to keep target continuous.
			parentGasLimit := parent.GasLimit * kip1559.ElasticityMultiplier
			header.GasLimit = core.CalcGasLimit(parentGasLimit, miner.config.GasCeil)
		}
	}
	// Run the consensus preparation with the default or customized consensus engine.
	// Note that the `header.Time` may be changed.
	if err := miner.engine.Prepare(miner.chain, header); err != nil {
		log.Error("Failed to prepare header for sealing", "err", err)
		return nil, err
	}

	// Could potentially happen if starting to mine in an odd state.
	// Note genParams.coinbase can be different with header.Coinbase
	// since clique algorithm can modify the coinbase field in header.
	env, err := miner.makeEnv(parent, header, genParams.coinbase, witness)
	if err != nil {
		log.Error("Failed to create sealing context", "err", err)
		return nil, err
	}

	// Install the Cancun/Prague system contracts on the fork boundary block, before
	// the call below that writes into one of them. Mirrors state_processor.Process.
	systemcontracts.ApplyUpgrades(miner.chainConfig, header.Number, parent.Time, header.Time, env.state, true, systemcontracts.UpgradeContext{})

	// EIP-2935 / UBT: store the parent block hash in the history storage contract.
	// Kept on clique, matching state_processor.Process: the contract is EL-internal
	// and does not require a beacon CL. Both paths must do this or they compute
	// different state roots and every sealed block is rejected as "invalid merkle
	// root". EIP-4788 stays skipped on clique, as on the import path.
	if miner.chainConfig.IsPrague(header.Number, header.Time) || miner.chainConfig.IsUBT(header.Number, header.Time) {
		core.ProcessParentBlockHash(header.ParentHash, env.evm)
	}

	return env, nil
}

// makeEnv creates a new environment for the sealing block.
func (miner *Miner) makeEnv(parent *types.Header, header *types.Header, coinbase common.Address, witness bool) (*environment, error) {
	// Retrieve the parent state to execute on top.
	state, err := miner.chain.StateAtForkBoundary(parent, header)
	if err != nil {
		return nil, err
	}
	var bundle *stateless.Witness
	if witness {
		bundle, err = stateless.NewWitness(header, miner.chain, false)
		if err != nil {
			return nil, err
		}
	}
	state.StartPrefetcher("miner", bundle)
	// Note the passed coinbase may be different with header.Coinbase.
	env := &environment{
		signer:   types.MakeSigner(miner.chainConfig, header.Number, header.Time),
		state:    state,
		size:     uint64(header.Size()),
		coinbase: coinbase,
		header:   header,
		witness:  state.Witness(),
		evm:      vm.NewEVM(core.NewEVMBlockContext(header, miner.chain, &coinbase), state, miner.chainConfig, vm.Config{}),
	}

	return env, nil
}

func (miner *Miner) commitTransaction(ctx context.Context, env *environment, tx *types.Transaction) (err error) {
	_, _, spanEnd := telemetry.StartSpan(ctx, "miner.commitTransaction")
	defer spanEnd(&err)
	if tx.Type() == types.BlobTxType {
		return miner.commitBlobTransaction(env, tx)
	}
	receipt, err := miner.applyTransaction(env, tx)
	if err != nil {
		return err
	}
	env.txs = append(env.txs, tx)
	env.receipts = append(env.receipts, receipt)
	env.size += tx.Size()
	env.tcount++
	return nil
}

func (miner *Miner) commitBlobTransaction(env *environment, tx *types.Transaction) error {
	sc := tx.BlobTxSidecar()
	if sc == nil {
		panic("blob transaction without blobs in miner")
	}
	// Checking against blob gas limit: It's kind of ugly to perform this check here, but there
	// isn't really a better place right now. The blob gas limit is checked at block validation time
	// and not during execution. This means core.ApplyTransaction will not return an error if the
	// tx has too many blobs. So we have to explicitly check it here.
	maxBlobs := miner.maxBlobsPerBlock(env.header.Time)
	if env.blobs+len(sc.Blobs) > maxBlobs {
		return errors.New("max data blobs reached")
	}
	receipt, err := miner.applyTransaction(env, tx)
	if err != nil {
		return err
	}
	txNoBlob := tx.WithoutBlobTxSidecar()
	env.txs = append(env.txs, txNoBlob)
	env.receipts = append(env.receipts, receipt)
	env.sidecars = append(env.sidecars, sc)
	env.blobs += len(sc.Blobs)
	env.size += txNoBlob.Size()
	*env.header.BlobGasUsed += receipt.BlobGasUsed
	env.tcount++
	return nil
}

// applyTransaction runs the transaction. If execution fails, state and gas pool are reverted.
func (miner *Miner) applyTransaction(env *environment, tx *types.Transaction) (*types.Receipt, error) {
	var (
		snap = env.state.Snapshot()
		gp   = env.gasPool.Snapshot()
	)
	receipt, err := core.ApplyTransaction(env.evm, env.gasPool, env.state, env.header, tx)
	if err != nil {
		env.state.RevertToSnapshot(snap)
		env.gasPool.Set(gp)
		return nil, err
	}
	used := env.gasPool.Used()

	env.header.GasUsed = used
	return receipt, nil
}

func (miner *Miner) commitTransactions(ctx context.Context, env *environment, plainTxs, blobTxs *transactionsByPriceAndNonce, interrupt *atomic.Int32) error {
	ctx, _, spanEnd := telemetry.StartSpan(ctx, "miner.commitTransactions")

	defer spanEnd(nil)
	if env.gasPool == nil {
		env.gasPool = core.NewGasPool(env.header.GasLimit)
		if miner.chainConfig.IsChaophraya(env.header.Number) {
			// On dev/test networks where GasLimit < SystemTxsGas the reserve
			// would underflow remaining, leaving the pool inconsistent and
			// crashing later in Used(). Surface the failure here instead.
			if err := env.gasPool.Reserve(params.SystemTxsGas); err != nil {
				return fmt.Errorf("reserve system-tx gas (limit=%d, reserve=%d): %w",
					env.header.GasLimit, params.SystemTxsGas, err)
			}
		}
	}
	isCancun := miner.chainConfig.IsCancun(env.header.Number, env.header.Time)
	for {
		// Check interruption signal and abort building if it's fired.
		if interrupt != nil {
			if signal := interrupt.Load(); signal != commitInterruptNone {
				return signalToErr(signal)
			}
		}
		// If we don't have enough gas for any further transactions then we're done.
		if env.gasPool.Gas() < params.TxGas {
			log.Trace("Not enough gas for further transactions", "have", env.gasPool, "want", params.TxGas)
			break
		}
		// If we don't have enough blob space for any further blob transactions,
		// skip that list altogether
		if !blobTxs.Empty() && env.blobs >= miner.maxBlobsPerBlock(env.header.Time) {
			log.Trace("Not enough blob space for further blob transactions")
			blobTxs.Clear()
			// Fall though to pick up any plain txs
		}
		// Retrieve the next transaction and abort if all done.
		var (
			ltx *txpool.LazyTransaction
			txs *transactionsByPriceAndNonce
		)
		pltx, ptip := plainTxs.Peek()
		bltx, btip := blobTxs.Peek()

		switch {
		case pltx == nil:
			txs, ltx = blobTxs, bltx
		case bltx == nil:
			txs, ltx = plainTxs, pltx
		default:
			if ptip.Lt(btip) {
				txs, ltx = blobTxs, bltx
			} else {
				txs, ltx = plainTxs, pltx
			}
		}
		if ltx == nil {
			break
		}
		// If we don't have enough space for the next transaction, skip the account.
		if env.gasPool.Gas() < ltx.Gas {
			log.Trace("Not enough gas left for transaction", "hash", ltx.Hash, "left", env.gasPool.Gas(), "needed", ltx.Gas)
			txs.Pop()
			continue
		}

		// Most of the blob gas logic here is agnostic as to if the chain supports
		// blobs or not, however the max check panics when called on a chain without
		// a defined schedule, so we need to verify it's safe to call.
		if isCancun {
			left := miner.maxBlobsPerBlock(env.header.Time) - env.blobs
			if left < int(ltx.BlobGas/params.BlobTxBlobGasPerBlob) {
				log.Trace("Not enough blob space left for transaction", "hash", ltx.Hash, "left", left, "needed", ltx.BlobGas/params.BlobTxBlobGasPerBlob)
				txs.Pop()
				continue
			}
		}

		// Transaction seems to fit, pull it up from the pool
		tx := ltx.Resolve()
		if tx == nil {
			log.Trace("Ignoring evicted transaction", "hash", ltx.Hash)
			txs.Pop()
			continue
		}

		// if inclusion of the transaction would put the block size over the
		// maximum we allow, don't add any more txs to the payload.
		if !env.txFitsSize(tx) {
			break
		}
		// Error may be ignored here. The error has already been checked
		// during transaction acceptance in the transaction pool.
		from, _ := types.Sender(env.signer, tx)

		// Check whether the tx is replay protected. If we're not in the EIP155 hf
		// phase, start ignoring the sender until we do.
		if tx.Protected() && !miner.chainConfig.IsEIP155(env.header.Number) {
			log.Trace("Ignoring replay protected transaction", "hash", ltx.Hash, "eip155", miner.chainConfig.EIP155Block)
			txs.Pop()
			continue
		}
		// Start executing the transaction
		env.state.SetTxContext(tx.Hash(), env.tcount)

		err := miner.commitTransaction(ctx, env, tx)
		switch {
		case errors.Is(err, core.ErrNonceTooLow):
			// New head notification data race between the transaction pool and miner, shift
			log.Trace("Skipping transaction with low nonce", "hash", ltx.Hash, "sender", from, "nonce", tx.Nonce())
			txs.Shift()

		case errors.Is(err, nil):
			// Everything ok, collect the logs and shift in the next transaction from the same account
			txs.Shift()

		default:
			// Transaction is regarded as invalid, drop all consecutive transactions from
			// the same sender because of `nonce-too-high` clause.
			log.Debug("Transaction failed, account skipped", "hash", ltx.Hash, "err", err)
			txs.Pop()
		}
	}
	return nil
}

// fillTransactions retrieves the pending transactions from the txpool and fills them
// into the given sealing block. The transaction selection and ordering strategy can
// be customized with the plugin in the future.
func (miner *Miner) fillTransactions(ctx context.Context, interrupt *atomic.Int32, env *environment) (err error) {
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.fillTransactions")
	defer spanEnd(&err)
	miner.confMu.RLock()
	tip := miner.config.GasPrice
	prio := miner.prio
	miner.confMu.RUnlock()

	// Retrieve the pending transactions pre-filtered by the 1559/4844 dynamic fees
	filter := txpool.PendingFilter{
		MinTip: uint256.MustFromBig(eip1559.MinTip(miner.chainConfig, tip, env.header.BaseFee)),
	}
	if env.header.BaseFee != nil {
		filter.BaseFee = uint256.MustFromBig(env.header.BaseFee)
	}
	if env.header.ExcessBlobGas != nil {
		filter.BlobFee = uint256.MustFromBig(eip4844.CalcBlobFee(miner.chainConfig, env.header))
	}
	if miner.chainConfig.IsOsaka(env.header.Number, env.header.Time) {
		filter.GasLimitCap = params.MaxTxGas
	}
	filter.BlobTxs = false
	pendingPlainTxs, plainTxCount := miner.txpool.Pending(filter)

	filter.BlobTxs = true
	if miner.chainConfig.IsOsaka(env.header.Number, env.header.Time) {
		filter.BlobVersion = types.BlobSidecarVersion1
	} else {
		filter.BlobVersion = types.BlobSidecarVersion0
	}
	pendingBlobTxs, blobTxCount := miner.txpool.Pending(filter)
	span.SetAttributes(
		telemetry.Int64Attribute("pending.plain.count", int64(plainTxCount)),
		telemetry.Int64Attribute("pending.blob.count", int64(blobTxCount)),
	)

	// Split the pending transactions into locals and remotes.
	prioPlainTxs, normalPlainTxs := make(map[common.Address][]*txpool.LazyTransaction), pendingPlainTxs
	prioBlobTxs, normalBlobTxs := make(map[common.Address][]*txpool.LazyTransaction), pendingBlobTxs

	for _, account := range prio {
		if txs := normalPlainTxs[account]; len(txs) > 0 {
			delete(normalPlainTxs, account)
			prioPlainTxs[account] = txs
		}
		if txs := normalBlobTxs[account]; len(txs) > 0 {
			delete(normalBlobTxs, account)
			prioBlobTxs[account] = txs
		}
	}
	// Fill the block with all available pending transactions.
	if len(prioPlainTxs) > 0 || len(prioBlobTxs) > 0 {
		plainTxs := newTransactionsByPriceAndNonce(env.signer, prioPlainTxs, env.header.BaseFee)
		blobTxs := newTransactionsByPriceAndNonce(env.signer, prioBlobTxs, env.header.BaseFee)

		if err := miner.commitTransactions(ctx, env, plainTxs, blobTxs, interrupt); err != nil {
			return err
		}
	}
	if len(normalPlainTxs) > 0 || len(normalBlobTxs) > 0 {
		plainTxs := newTransactionsByPriceAndNonce(env.signer, normalPlainTxs, env.header.BaseFee)
		blobTxs := newTransactionsByPriceAndNonce(env.signer, normalBlobTxs, env.header.BaseFee)

		if err := miner.commitTransactions(ctx, env, plainTxs, blobTxs, interrupt); err != nil {
			return err
		}
	}
	return nil
}

// totalFees computes total consumed miner fees in Wei. Block transactions and receipts have to have the same order.
// In PoSA, FinalizeAndAssemble appends system transactions after user transactions, so receipts may be shorter
// than block.Transactions(); iterating receipts correctly covers only the user-transaction portion.
func totalFees(block *types.Block, receipts []*types.Receipt) *big.Int {
	feesWei := new(big.Int)
	txs := block.Transactions()
	for i, receipt := range receipts {
		minerFee, _ := txs[i].EffectiveGasTip(block.BaseFee())
		feesWei.Add(feesWei, new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), minerFee))
	}
	return feesWei
}

// signalToErr converts the interruption signal to a concrete error type for return.
// The given signal must be a valid interruption signal.
func signalToErr(signal int32) error {
	switch signal {
	case commitInterruptNewHead:
		return errBlockInterruptedByNewHead
	case commitInterruptResubmit:
		return errBlockInterruptedByRecommit
	case commitInterruptTimeout:
		return errBlockInterruptedByTimeout
	default:
		panic(fmt.Errorf("undefined signal %d", signal))
	}
}
