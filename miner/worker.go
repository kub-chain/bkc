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
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

var (
	errBlockInterruptedByNewHead  = errors.New("new head arrived while building block")
	errBlockInterruptedByRecommit = errors.New("recommit interrupt while building block")
	errBlockInterruptedByTimeout  = errors.New("timeout while building block")
)

// task contains all information for consensus engine sealing and result submitting.
type task struct {
	receipts  []*types.Receipt
	state     *state.StateDB
	block     *types.Block
	createdAt time.Time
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

// worker is the clique sealing sub-system. It owns mutable sealing state
// (coinbase, pending snapshot) and runs the block-production goroutines
// (mainLoop + resultLoop).
type worker struct {
	miner *Miner // back-reference to owner for generateWork, chain, engine access

	// Coinbase used for sealing new blocks.
	coinbase   common.Address
	coinbaseMu sync.RWMutex

	// Snapshot of the latest pre-seal block (for PendingBlock / PendingBlockAndReceipts).
	snapshotMu       sync.RWMutex
	snapshotBlock    *types.Block
	snapshotReceipts types.Receipts
	snapshotState    *state.StateDB

	// Feed for logs emitted by transactions in the pending block.
	pendingLogsFeed event.Feed

	// Buffered channel for SetRecommitInterval; mainLoop drains it.
	resubmitIntervalCh chan time.Duration

	// Sealed block output channel; created fresh in start().
	resultCh chan *types.Block

	// Running state.
	running atomicBool

	// Lifecycle; set in start(), consumed in stop().
	stopFn context.CancelFunc
	exitCh chan struct{}
}

// atomicBool wraps sync/atomic Bool for clarity.
type atomicBool = atomic.Bool

// newWorker creates the worker that is owned by miner.
func newWorker(miner *Miner) *worker {
	return &worker{
		miner:              miner,
		resubmitIntervalCh: make(chan time.Duration, 1),
	}
}

// setCoinbase updates the coinbase address used when sealing new blocks.
func (w *worker) setCoinbase(addr common.Address) {
	w.coinbaseMu.Lock()
	w.coinbase = addr
	w.coinbaseMu.Unlock()
}

// setRecommitInterval sends a new interval to mainLoop. Non-blocking: if
// mainLoop is not running the update is silently dropped.
func (w *worker) setRecommitInterval(interval time.Duration) {
	select {
	case w.resubmitIntervalCh <- interval:
	default:
	}
}

// start begins the clique sealing goroutines. Idempotent.
func (w *worker) start() error {
	if !w.running.CompareAndSwap(false, true) {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.stopFn = cancel
	w.exitCh = make(chan struct{})
	w.resultCh = make(chan *types.Block, 1)

	go w.resultLoop(ctx)
	go w.mainLoop(ctx)
	return nil
}

// stop halts the sealing goroutines and waits for them to exit.
func (w *worker) stop() error {
	if !w.running.CompareAndSwap(true, false) {
		return nil
	}
	if w.stopFn != nil {
		w.stopFn()
	}
	if w.exitCh != nil {
		<-w.exitCh
	}
	return nil
}

// isRunning reports whether the sealing loop is active.
func (w *worker) isRunning() bool { return w.running.Load() }

// updateSnapshot saves a snapshot of the pre-seal block so callers of
// PendingBlock / PendingBlockAndReceipts see the latest work-in-progress.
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

// mainLoop is the clique sealing goroutine. It subscribes to chain head events
// and triggers a new buildAndSeal on each new head. It also runs the recommit
// timer so new transactions get picked up periodically. It exits when ctx is
// cancelled.
func (w *worker) mainLoop(ctx context.Context) {
	defer close(w.exitCh)

	chainHeadCh := make(chan core.ChainHeadEvent, 2)
	sub := w.miner.chain.SubscribeChainHeadEvent(chainHeadCh)
	defer sub.Unsubscribe()

	// Track how to cancel the currently-pending Seal goroutine.
	var cancelSeal func()
	stopPending := func() {
		if cancelSeal != nil {
			cancelSeal()
			cancelSeal = nil
		}
	}

	w.miner.confMu.RLock()
	recommit := w.miner.config.Recommit
	w.miner.confMu.RUnlock()

	timer := time.NewTimer(recommit)
	defer timer.Stop()

	// Kick off the first sealing attempt right away.
	cancelSeal = w.buildAndSeal(ctx)

	for {
		select {
		case <-ctx.Done():
			stopPending()
			return

		case <-sub.Err():
			stopPending()
			return

		case <-chainHeadCh:
			// New head arrived (could be our own sealed block or an external one).
			// Cancel any in-flight Seal for the old head and start fresh.
			stopPending()
			timer.Reset(recommit)
			cancelSeal = w.buildAndSeal(ctx)

		case <-timer.C:
			// Recommit: rebuild to include newly arrived transactions.
			if w.running.Load() {
				stopPending()
				cancelSeal = w.buildAndSeal(ctx)
			}
			// Refresh recommit in case it was updated via SetRecommitInterval.
			w.miner.confMu.RLock()
			recommit = w.miner.config.Recommit
			w.miner.confMu.RUnlock()
			timer.Reset(recommit)

		case interval := <-w.resubmitIntervalCh:
			// Explicit interval update from SetRecommitInterval.
			if interval < time.Second {
				interval = time.Second
			}
			w.miner.confMu.Lock()
			w.miner.config.Recommit = interval
			w.miner.confMu.Unlock()
			recommit = interval
			timer.Reset(recommit)
		}
	}
}

// buildAndSeal builds one clique block on top of the current head and hands it
// to engine.Seal. It updates the pending snapshot before sealing so
// PendingBlock returns the freshest possible block. Returns a cancel func that
// aborts the in-flight Seal goroutine (safe to call multiple times).
func (w *worker) buildAndSeal(ctx context.Context) func() {
	w.coinbaseMu.RLock()
	coinbase := w.coinbase
	w.coinbaseMu.RUnlock()

	if coinbase == (common.Address{}) {
		log.Warn("Clique mining: coinbase not set, skipping")
		return func() {}
	}

	head := w.miner.chain.CurrentHeader()
	timestamp := uint64(time.Now().Unix())
	if head.Time >= timestamp {
		timestamp = head.Time + 1
	}

	result := w.miner.generateWork(ctx, &generateParams{
		timestamp:  timestamp,
		forceTime:  false,
		parentHash: head.Hash(),
		coinbase:   coinbase,
		random:     common.Hash{},
		noTxs:      false,
	}, false)

	if result.err != nil {
		log.Error("Clique: failed to build sealing block", "err", result.err)
		return func() {}
	}
	// For PoSA (Clique), verify we are the in-turn signer before spending time
	// on sealing. RPC pending-block calls skip this path so they are unaffected.
	if posa, ok := w.miner.engine.(consensus.PoSA); ok {
		if !posa.IsInturn(w.miner.chain, result.block.Header(), coinbase) {
			log.Debug("Clique: not in-turn, skipping seal")
			return func() {}
		}
	}
	// Save the pre-seal snapshot so PendingBlock reflects the latest work.
	w.updateSnapshot(result)

	// stopCh is closed to abort the Seal goroutine.
	stopCh := make(chan struct{})
	var once sync.Once
	safeStop := func() { once.Do(func() { close(stopCh) }) }

	// Also abort if the parent context is done.
	go func() {
		select {
		case <-ctx.Done():
			safeStop()
		case <-stopCh:
		}
	}()

	if err := w.miner.engine.Seal(w.miner.chain, result.block, w.resultCh, stopCh); err != nil {
		log.Error("Clique: engine.Seal failed", "err", err)
		safeStop()
		return func() {}
	}
	return safeStop
}

// resultLoop receives sealed blocks from the sealing engine and inserts them
// into the canonical chain. It exits when ctx is cancelled.
func (w *worker) resultLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return

		case block, ok := <-w.resultCh:
			if !ok || block == nil {
				continue
			}
			if _, err := w.miner.chain.InsertChain(types.Blocks{block}); err != nil {
				log.Error("Clique: failed to insert sealed block",
					"number", block.Number(), "hash", block.Hash(), "err", err)
			} else {
				log.Info("Clique: sealed new block",
					"number", block.Number(), "hash", block.Hash(),
					"txs", len(block.Transactions()), "elapsed", common.PrettyDuration(time.Since(time.Unix(int64(block.Time()), 0))))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// The functions below are the core block-building machinery (generateWork and
// helpers). They live on *Miner so payload_building.go and getPending() can
// also call them directly without going through the sealing loop.
// ---------------------------------------------------------------------------

// maxBlobsPerBlock returns the maximum number of blobs per block.
// Users can specify the maximum number of blobs per block if necessary.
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

	forceOverrides    bool // Flag whether we should overwrite extraData and transactions
	overrideExtraData []byte
	overrideTxs       []*types.Transaction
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
	work, err := miner.prepareWork(ctx, genParam, witness)
	if err != nil {
		return &newPayloadResult{err: err}
	}
	defer work.discard()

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
		// If forceOverrides is true and overrideTxs is not empty, commit the override transactions
		// otherwise, fill the block with the current transactions from the txpool
		if genParam.forceOverrides && len(genParam.overrideTxs) > 0 {
			for _, tx := range genParam.overrideTxs {
				work.state.SetTxContext(tx.Hash(), work.tcount)
				if err := miner.commitTransaction(ctx, work, tx); err != nil {
					// all passed transactions HAVE to be valid at this point
					return &newPayloadResult{err: err}
				}
			}
		} else {
			interrupt := new(atomic.Int32)
			timer := time.AfterFunc(miner.config.Recommit, func() {
				interrupt.Store(commitInterruptTimeout)
			})
			defer timer.Stop()

			err := miner.fillTransactions(ctx, interrupt, work)
			if errors.Is(err, errBlockInterruptedByTimeout) {
				log.Warn("Block building is interrupted", "allowance", common.PrettyDuration(miner.config.Recommit))
			}
		}
	}
	body := types.Body{Transactions: work.txs, Withdrawals: genParam.withdrawals}

	allLogs := make([]*types.Log, 0)
	for _, r := range work.receipts {
		allLogs = append(allLogs, r.Logs...)
	}

	// Collect EL→CL requests (EIP-6110/7002/7251) if Prague is enabled.
	// Clique chains have no beacon CL and do not deploy the request system contracts,
	// so collection is skipped. clique.Prepare() already set RequestsHash=EmptyRequestsHash.
	var requests [][]byte
	if miner.chainConfig.IsPrague(work.header.Number, work.header.Time) && miner.chainConfig.Clique == nil {
		requests = [][]byte{}
		// EIP-6110 deposits
		if err := core.ParseDepositLogs(&requests, allLogs, miner.chainConfig); err != nil {
			return &newPayloadResult{err: err}
		}
		// EIP-7002
		if err := core.ProcessWithdrawalQueue(&requests, work.evm); err != nil {
			return &newPayloadResult{err: err}
		}
		// EIP-7251 consolidations
		if err := core.ProcessConsolidationQueue(&requests, work.evm); err != nil {
			return &newPayloadResult{err: err}
		}
	}
	if requests != nil {
		reqHash := types.CalcRequestsHash(requests)
		work.header.RequestsHash = &reqHash
	}

	block, err := miner.engine.FinalizeAndAssemble(ctx, miner.chain, work.header, work.state, &body, work.receipts)
	if err != nil {
		return &newPayloadResult{err: err}
	}
	return &newPayloadResult{
		block:    block,
		fees:     totalFees(block, work.receipts),
		sidecars: work.sidecars,
		stateDB:  work.state,
		receipts: work.receipts,
		requests: requests,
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
	if genParams.forceOverrides {
		header.Extra = genParams.overrideExtraData
	}
	// Set the randomness field from the beacon chain if it's available.
	if genParams.random != (common.Hash{}) {
		header.MixDigest = genParams.random
	}
	// Set baseFee and GasLimit if we are on an EIP-1559 chain
	if miner.chainConfig.IsLondon(header.Number) {
		header.BaseFee = eip1559.CalcBaseFee(miner.chainConfig, parent)
		if !miner.chainConfig.IsLondon(parent.Number) {
			parentGasLimit := parent.GasLimit * miner.chainConfig.ElasticityMultiplier()
			header.GasLimit = core.CalcGasLimit(parentGasLimit, miner.config.GasCeil)
		}
	}
	// Run the consensus preparation with the default or customized consensus engine.
	// Note that the `header.Time` may be changed.
	if err := miner.engine.Prepare(miner.chain, header); err != nil {
		log.Error("Failed to prepare header for sealing", "err", err)
		return nil, err
	}
	// Apply EIP-4844 / EIP-4788 post-Cancun fields.
	// On clique chains there is no beacon CL: clique.Prepare() already set
	// BlobGasUsed=0, ExcessBlobGas=0, ParentBeaconRoot=zeroHash, so we skip
	// this block to avoid overwriting those deterministic empty values with
	// genParams.beaconRoot (which is nil on clique, breaking verifyHeader).
	if miner.chainConfig.IsCancun(header.Number, header.Time) && miner.chainConfig.Clique == nil {
		var excessBlobGas uint64
		if miner.chainConfig.IsCancun(parent.Number, parent.Time) {
			excessBlobGas = eip4844.CalcExcessBlobGas(miner.chainConfig, parent, timestamp)
		}
		header.BlobGasUsed = new(uint64)
		header.ExcessBlobGas = &excessBlobGas
		header.ParentBeaconRoot = genParams.beaconRoot
	}
	// Apply EIP-7843 (Amsterdam / slot number).
	// Clique has no beacon slots; SlotNumber must stay nil (verifyHeader enforces this).
	if miner.chainConfig.IsAmsterdam(header.Number, header.Time) && miner.chainConfig.Clique == nil {
		if genParams.slotNum == nil {
			return nil, errors.New("no slot number set post-amsterdam")
		}
		header.SlotNumber = genParams.slotNum
	}
	// Could potentially happen if starting to mine in an odd state.
	// Note genParams.coinbase can be different with header.Coinbase
	// since clique algorithm can modify the coinbase field in header.
	env, err := miner.makeEnv(parent, header, genParams.coinbase, witness)
	if err != nil {
		log.Error("Failed to create sealing context", "err", err)
		return nil, err
	}
	// EIP-4788: call the BeaconRoots system contract. Skip on clique — the contract
	// is not deployed and the beacon root is the zero hash (no beacon CL).
	if header.ParentBeaconRoot != nil && miner.chainConfig.Clique == nil {
		core.ProcessBeaconBlockRoot(*header.ParentBeaconRoot, env.evm)
	}
	// EIP-2935: store parent block hash in history storage contract. Skip on clique — the
	// contract is not deployed and there is no beacon CL.
	if miner.chainConfig.IsPrague(header.Number, header.Time) && miner.chainConfig.Clique == nil {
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
		MinTip: uint256.MustFromBig(tip),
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
