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

package eth

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
)

const (
	// chainSyncHeaderTimeout caps how long we wait for the header(s) that seed or
	// advance a downloader sync target.
	chainSyncHeaderTimeout = 5 * time.Second
)

// syncTransactions starts sending all currently pending transactions to the given peer.
func (h *handler) syncTransactions(p *eth.Peer) {
	var hashes []common.Hash
	pending, _ := h.txpool.Pending(txpool.PendingFilter{BlobTxs: false})
	for _, batch := range pending {
		for _, tx := range batch {
			hashes = append(hashes, tx.Hash)
		}
	}
	if len(hashes) == 0 {
		return
	}
	p.AsyncSendPooledTransactionHashes(hashes)
}

// chainSyncer coordinates beacon sync on PoSA chains where there is no consensus
// layer to push forkchoice updates. It substitutes for the CL: it picks the peer
// with the highest reported head and feeds it to the downloader as a sync target,
// and while a snap sync runs it keeps the beacon skeleton head tracking the
// network tip so the downloader can advance the pivot in place.
//
// It is event-driven via two channels:
//
//   - startTrigger: a peer connected; start a sync if we're behind (notifyStart)
//   - feedTrigger:  a new block arrived, i.e. the network advanced; feed a running
//     snap sync and, if idle, start one / mark us caught up (notifyFeed)
//
// The actual work runs in loop()'s goroutine, never in the caller's: external
// events fire in per-peer read-loop goroutines, and a blocking peer request from
// a peer's own read loop would self-deadlock. So the handlers only signal;
// loop() acts.
type chainSyncer struct {
	handler      *handler
	startTrigger chan struct{} // peer connect -> maybe start a sync
	feedTrigger  chan struct{} // block broadcast -> feed skeleton head / maybe start

	// skeletonStarted flips true after the first successful BeaconSync of this
	// session. The skeleton loop never exits once started (errSyncLinked just
	// re-parks it waiting for head events), so a sticky bool is accurate. Only
	// read/written from loop()'s goroutine. Note SkeletonHead() alone is not a
	// liveness signal: it reads persisted progress and can return a stale head
	// from a previous run.
	skeletonStarted bool
}

// newChainSyncer creates a chainSyncer.
func newChainSyncer(h *handler) *chainSyncer {
	return &chainSyncer{
		handler:      h,
		startTrigger: make(chan struct{}, 1),
		feedTrigger:  make(chan struct{}, 1),
	}
}

// start wakes the syncer to consider starting a sync. Called on peer connect.
// Non-blocking and coalesced: one pending wakeup is enough.
func (cs *chainSyncer) start() {
	select {
	case cs.startTrigger <- struct{}{}:
	default:
	}
}

// feedSkeleton wakes the syncer to advance the beacon skeleton head during snap
// sync. Called on block broadcast. Non-blocking and coalesced.
func (cs *chainSyncer) feedSkeleton() {
	select {
	case cs.feedTrigger <- struct{}{}:
	default:
	}
}

// loop runs in its own goroutine, fully event-driven. startSync runs after every
// wakeup (both a peer connecting and a new block can mean we should start a
// sync), so it lives in the loop body rather than a single channel case.
// feedDuringSync runs only on a new block. Both are self-guarding (startSync
// no-ops while a sync is running; feedDuringSync no-ops unless a snap sync is
// running), so calling them in any state is safe.
func (cs *chainSyncer) loop() {
	defer cs.handler.wg.Done()

	for {
		select {
		case <-cs.startTrigger:
			// Peer connected — just a wakeup; startSync below handles it.

		case <-cs.feedTrigger:
			// New block (network advanced): feed a running snap sync so the pivot
			// stays fresh. If we're idle, startSync below will catch us up.
			cs.feedSkeletonHead()

		case <-cs.handler.quitSync:
			return
		}
		cs.startSync()
	}
}

// ourTD returns the total difficulty of the local chain head — the fork-choice
// weight compared against peers in startSync.
//
// The frontier head depends on whether snap sync has finished, mirroring BKC
// bkc/main eth/sync.go modeAndLocalHead(). bkc/main gates on the runtime
// h.snapSync.Load() flag; this geth version has no such flag, so we use
// modeAndLocalHead's other signal: the persisted last pivot. While snap sync is
// unfinished the full head sits below the pivot (state isn't built to the head
// yet), so CurrentBlock < LastPivotNumber means the snap head is the meaningful
// frontier; once snap completes the full head reaches/passes the pivot and we use
// it. This also covers a rewind below the pivot (re-enable snap), exactly like
// bkc/main's second branch.
func (cs *chainSyncer) ourTD() *big.Int {
	h := cs.handler

	head := h.chain.CurrentBlock()
	if pivot := rawdb.ReadLastPivotNumber(h.database); pivot != nil && head.Number.Uint64() < *pivot {
		head = h.chain.CurrentSnapBlock()
	}
	if td := h.chain.GetTd(head.Hash(), head.Number.Uint64()); td != nil {
		return td
	}
	return new(big.Int)
}

// startSync starts a sync toward the peer on the heaviest chain (highest TD), or
// flips the synced flag if no peer outweighs us.
//
// TD is the fork-choice authority, matching pre-merge geth: we sync only when the
// best peer's TD strictly exceeds the local head's TD. Small live gaps are filled
// by the BlockFetcher (NewBlock gossip), so for a 1-2 block lag local TD has
// usually already caught up by the time this runs.
//
// Self-guarding: no-op while a sync is already running, so it is safe to call on
// any startTrigger / feedTrigger wakeup.
func (cs *chainSyncer) startSync() {
	h := cs.handler
	if h.downloader.Synchronising() {
		return // a cycle is already running
	}
	best := h.peers.peerWithHighestTD()
	if best == nil {
		return
	}
	bestHash, bestTd := best.Head()
	if bestTd.Cmp(cs.ourTD()) <= 0 {
		// Not heavier than us: we're effectively caught up. Flip the synced flag
		// so the node accepts inbound transaction broadcasts and announcements.
		// (The downloader.success callback fires only at the end of a real
		// BeaconSync cycle; nodes that boot already in sync would otherwise
		// never reach that path.)
		h.enableSyncedFeatures()
		return
	}

	// If the skeleton is already running, prefer extending it contiguously over
	// a forced retarget: a forced head that gaps the current skeleton head tears
	// the whole sync cycle down (errChainGapped -> "Restarting sync cycle"),
	// cancelling every in-flight header request. A +1 extension is always
	// accepted, and pulling headers by number is gap-tolerant. Only when the
	// immediate child of the skeleton head is rejected (the remote chain forked
	// away from the skeleton) do we fall through to a forced retarget.
	if cs.skeletonStarted && cs.extendSkeleton(best) {
		return
	}

	// Peer is on a heavier chain. Fetch its head header (the BeaconSync target,
	// and the only way to learn an eth/66 peer's head number).
	header, err := fetchHeadHeader(best, bestHash)
	if err != nil {
		// A peer that cannot serve the head it announced is no sync target, and
		// left connected it would be picked again on every wakeup.
		log.Debug("Chain syncer: head header fetch failed, dropping peer", "peer", best.ID(), "err", err)
		h.removePeer(best.ID())
		return
	}
	if err := cs.checkHead(header, bestTd); err != nil {
		// A head just ahead of our clock is no lie; try again on the next wakeup.
		if errors.Is(err, consensus.ErrFutureBlock) {
			return
		}
		log.Debug("Chain syncer: implausible head, dropping peer", "peer", best.ID(), "number", header.Number, "td", bestTd, "err", err)
		h.removePeer(best.ID())
		return
	}
	log.Info("Initiating chain sync", "peer", best.ID(), "to", header.Number, "td", bestTd)
	if err := h.downloader.BeaconSync(header, nil); err != nil {
		log.Debug("Chain syncer: BeaconSync trigger failed", "err", err)
		return
	}
	cs.skeletonStarted = true
}

// checkHead reports whether td is a total difficulty the announced head can
// have. The heaviest claim picks the sync target and nothing else checks it, so
// a peer announcing a weight no chain can reach would be retargeted to on every
// wakeup and keep the node from ever syncing.
func (cs *chainSyncer) checkHead(header *types.Header, td *big.Int) error {
	chain := cs.handler.chain
	number := header.Number.Uint64()

	// With the parent known, the weight is exact and the header can be verified.
	if number > 0 {
		if parentTd := chain.GetTd(header.ParentHash, number-1); parentTd != nil {
			if want := new(big.Int).Add(parentTd, header.Difficulty); td.Cmp(want) != 0 {
				return fmt.Errorf("td %v, want %v", td, want)
			}
			return chain.Engine().VerifyHeader(chain, header)
		}
	}
	// Otherwise bound it: a clique block weighs at most 2 (in turn), so a chain
	// of number blocks weighs at most that much over genesis, wherever it forks.
	limit := new(big.Int).SetUint64(2 * number)
	limit.Add(limit, chain.Genesis().Difficulty())
	if td.Cmp(limit) > 0 {
		return fmt.Errorf("td %v above %v, the most block %d can weigh", td, limit, number)
	}
	return nil
}

// feedSkeletonHead keeps the beacon skeleton head tracking the network tip
// during snap sync. It pulls the headers immediately above the current skeleton
// head from the peer (by number) and extends the skeleton with them one block at
// a time. Advancing the skeleton head is what lets the downloader move the snap
// pivot forward in place (fetchHeaders), keeping the pivot's state root inside
// peers' ~128 block snapshot window; without it the pivot freezes, its root is
// garbage collected, and state sync silently stalls.
//
// This mirrors legacy snap sync, which advanced the pivot by polling the peer
// for headers above it. Pulling by number makes it gap-tolerant: a dropped
// gossip message cannot permanently freeze the head, the next wakeup simply
// fetches whatever is still missing.
//
// Self-guarding: no-op unless a snap sync is actually running, so it is safe to
// call on any feedTrigger.
func (cs *chainSyncer) feedSkeletonHead() {
	d := cs.handler.downloader
	if !d.Synchronising() || d.ConfigSyncMode() != ethconfig.SnapSync {
		return
	}
	best := cs.handler.peers.peerWithHighestTD()
	if best == nil {
		return
	}
	cs.extendSkeleton(best)
}

// extendSkeleton advances the beacon skeleton head by pulling the headers
// immediately above it from the peer (by number, ascending) and feeding them
// one at a time via BeaconExtend. Pulling by number makes it gap-tolerant: a
// dropped gossip message cannot permanently freeze the head, the next wakeup
// simply fetches whatever is still missing. downloader.MaxHeaderFetch is the
// most a single request can return, so a backlog is closed in as few wakeups
// as possible; steady state pulls only the ~1 block produced per tick.
//
// It reports whether the skeleton remains a valid extension target. false
// means the immediate child of the skeleton head was rejected — the remote
// chain has forked/reorged away from the skeleton — and the caller should
// force a BeaconSync retarget. A rejection after at least one successful
// extension is just a benign stop (e.g. duplicate announce) and reports true.
func (cs *chainSyncer) extendSkeleton(best *eth.Peer) bool {
	d := cs.handler.downloader
	head := d.SkeletonHead()
	if head == nil {
		return false
	}
	headers, err := fetchHeaderRange(best, head.Number.Uint64()+1, downloader.MaxHeaderFetch)
	if err != nil {
		log.Debug("Skeleton extend: header fetch failed", "peer", best.ID(), "err", err)
		return true // network hiccup; retry on the next wakeup, don't retarget
	}
	for i, header := range headers {
		if err := d.BeaconExtend(header); err != nil {
			log.Debug("Skeleton extend stopped", "number", header.Number, "err", err)
			return i > 0
		}
	}
	return true
}

// fetchHeadHeader pulls a single header from the peer by hash, used to
// resolve a peer-announced head into the *types.Header that BeaconSync
// requires as its target.
func fetchHeadHeader(peer *eth.Peer, hash common.Hash) (*types.Header, error) {
	sink := make(chan *eth.Response, 1)
	req, err := peer.RequestOneHeader(hash, sink)
	if err != nil {
		return nil, err
	}
	defer req.Close()

	timer := time.NewTimer(chainSyncHeaderTimeout)
	defer timer.Stop()

	select {
	case res := <-sink:
		if res == nil {
			return nil, errors.New("nil response")
		}
		headers := *res.Res.(*eth.BlockHeadersRequest)
		if len(headers) != 1 || headers[0].Hash() != hash {
			res.Done <- errors.New("head header mismatch")
			return nil, errors.New("head header mismatch")
		}
		res.Done <- nil
		return headers[0], nil
	case <-timer.C:
		return nil, errors.New("head header request timed out")
	}
}

// fetchHeaderRange pulls up to amount contiguous headers from the peer starting
// at the given block number, ascending. Used to advance the beacon skeleton head
// during snap sync.
func fetchHeaderRange(peer *eth.Peer, from uint64, amount int) ([]*types.Header, error) {
	sink := make(chan *eth.Response, 1)
	req, err := peer.RequestHeadersByNumber(from, amount, 0, false, sink)
	if err != nil {
		return nil, err
	}
	defer req.Close()

	timer := time.NewTimer(chainSyncHeaderTimeout)
	defer timer.Stop()

	select {
	case res := <-sink:
		if res == nil {
			return nil, errors.New("nil response")
		}
		headers := *res.Res.(*eth.BlockHeadersRequest)
		res.Done <- nil
		return headers, nil
	case <-timer.C:
		return nil, errors.New("header range request timed out")
	}
}
