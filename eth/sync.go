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
	"slices"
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

	// maxHeadVerifyGap is the most headers checkHead pulls from a peer to link
	// a head whose parent is unknown to the local chain and verify it. While a
	// trusted peer is connected, a head further ahead is a sync target only if
	// a trusted peer announced it.
	maxHeadVerifyGap = 2048

	// maxHeadersAboveHead is the most headers startSync asks a peer for above its
	// head. They are used if the head is not in strict form.
	maxHeadersAboveHead = 16

	// maxSyncCandidates is how many peers startSync checks, first in order first,
	// before giving up until the next wakeup.
	maxSyncCandidates = 4

	// maxSyncCheckTime bounds the time one wakeup spends checking candidates.
	maxSyncCheckTime = 30 * time.Second

	// syncPenalty is how long a peer whose head failed its check is passed
	// over as a sync candidate, also after it reconnects.
	syncPenalty = time.Minute

	// tryLastTime is how long a peer whose head was ahead of the local clock, or
	// not in strict form, is tried after the others. Checking one that answers slowly can take a minute,
	// so this has to be long enough to get past many of them.
	tryLastTime = time.Hour

	// farHeadWarnInterval is how often startSync warns that the heads it is
	// untrusted peers offer are too far ahead to take while a trusted peer is
	// connected.
	farHeadWarnInterval = time.Minute
)

var (
	// errAncestryTooLong is returned when a head does not link to the local
	// chain within maxHeadVerifyGap headers.
	errAncestryTooLong = errors.New("head too far ahead to verify")

	// errUntrustedFarHead is returned for a head too far ahead to verify that
	// an untrusted peer announced.
	errUntrustedFarHead = errors.New("head too far ahead to verify, announced by an untrusted peer")
)

// headerSource is the part of a peer the chain syncer pulls headers from to
// check a sync target.
type headerSource interface {
	ID() string

	// ancestors returns up to amount headers, starting at the header with the
	// given hash and walking towards genesis.
	ancestors(hash common.Hash, amount int) ([]*types.Header, error)
}

// peerSource is a headerSource over a connected eth peer.
type peerSource struct{ *eth.Peer }

func (p peerSource) ancestors(hash common.Hash, amount int) ([]*types.Header, error) {
	return fetchAncestors(p.Peer, hash, amount)
}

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

	// penalized holds, by peer ID, until when a peer whose head failed its
	// check is passed over as a sync candidate. Only used from loop()'s
	// goroutine.
	penalized map[string]time.Time

	// farHeadWarned is when startSync last warned of a far head it could not
	// take. Only used from loop()'s goroutine.
	farHeadWarned time.Time

	// ahead holds the peers whose head was ahead of the local clock, or not in
	// strict form, and until when they are tried after the others.
	ahead map[string]time.Time

	// trustedOnline, if set, replaces the connected peer scan in
	// trustedConnected. Tests use it.
	trustedOnline func() bool
}

// penalize drops a peer whose head failed its check and passes it over as a
// sync candidate for syncPenalty, also if it reconnects.
func (cs *chainSyncer) penalize(id string) {
	if cs.penalized == nil {
		cs.penalized = make(map[string]time.Time)
	}
	now := time.Now()
	for p, until := range cs.penalized {
		if now.After(until) {
			delete(cs.penalized, p)
		}
	}
	cs.penalized[id] = now.Add(syncPenalty)
	if cs.handler.peers != nil {
		cs.handler.removePeer(id)
	}
}

// passOver passes a peer over as a sync candidate for syncPenalty, keeping it
// connected: its head is not wrong, only not one to sync to.
func (cs *chainSyncer) passOver(id string) {
	if cs.penalized == nil {
		cs.penalized = make(map[string]time.Time)
	}
	cs.penalized[id] = time.Now().Add(syncPenalty)
}

// tryLast has a peer tried after the others for tryLastTime, or until its head
// passes a check. Its head may still be valid, but peers with such heads must not
// use up every check.
func (cs *chainSyncer) tryLast(id string) {
	if cs.ahead == nil {
		cs.ahead = make(map[string]time.Time)
	}
	cs.ahead[id] = time.Now().Add(tryLastTime)
}

// isPenalized reports whether a peer is passed over as a sync candidate.
func (cs *chainSyncer) isPenalized(id string) bool {
	until, ok := cs.penalized[id]
	return ok && time.Now().Before(until)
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
	head := cs.localHead()
	if td := cs.handler.chain.GetTd(head.Hash(), head.Number.Uint64()); td != nil {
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
	peers := h.peers.peersByTD()
	if len(peers) == 0 {
		return
	}
	ourTD := cs.ourTD()
	if _, bestTd := peers[0].Head(); bestTd.Cmp(ourTD) <= 0 {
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
	// accepted, and pulling headers by number is gap-tolerant. When the peer
	// serves nothing above the skeleton head, or the immediate child of the
	// skeleton head is rejected, fall through: its head is checked as a fresh
	// target below.
	// Trusted peers go first: while one is connected, only they can set a
	// target too far ahead to verify.
	cs.order(peers)
	if cs.skeletonStarted && cs.extendSkeleton(peers[0], true) {
		return
	}

	// Try the peers in that order. Nothing becomes a sync target before
	// checkHead has linked it to the local chain and verified it. Peers whose
	// head failed a check recently are passed over and not counted.
	deadline := time.Now().Add(maxSyncCheckTime)
	checked := 0
	for _, peer := range peers {
		if checked == maxSyncCandidates || time.Now().After(deadline) {
			break
		}
		hash, td := peer.Head()
		if td.Cmp(ourTD) <= 0 {
			continue // not ahead of us
		}
		if cs.isPenalized(peer.ID()) {
			continue
		}
		checked++
		// Fetch its head header (the only way to learn an eth/66 peer's head
		// number).
		headers, err := fetchHead(peer, hash)
		if err != nil {
			// A peer that cannot serve the head it announced is no sync target, and
			// left connected it would be picked again on every wakeup.
			log.Debug("Chain syncer: head header fetch failed, dropping peer", "peer", peer.ID(), "err", err)
			cs.penalize(peer.ID())
			continue
		}
		header := headers[0]
		if !h.strictSeal(header) {
			// Not a head to stop at, but the peer's chain may go on above it.
			tip := strictTip(headers, h.strictSeal)
			if len(tip) == 0 {
				log.Debug("Chain syncer: head not built on yet", "peer", peer.ID(), "number", header.Number)
				cs.tryLast(peer.ID())
				continue
			}
			header, td = tip[len(tip)-1], weigh(td, tip[1:])
		}
		target, err := cs.checkHead(peerSource{peer}, header, td, cs.vouched(peer))
		if errors.Is(err, errUntrustedFarHead) {
			// Maybe the real head, but too far ahead to verify; while a
			// trusted peer is connected only a trusted peer's is taken. The
			// peer stays connected and is not counted against the trusted
			// peers behind it.
			checked--
			cs.passOver(peer.ID())
			cs.warnFarHead(peer.ID(), header.Number)
			continue
		}
		if err != nil {
			// A head just ahead of our clock may still be valid; try again on the
			// next wakeup.
			if errors.Is(err, consensus.ErrFutureBlock) {
				log.Debug("Chain syncer: head not usable yet", "peer", peer.ID(), "number", header.Number, "err", err)
				cs.tryLast(peer.ID())
				continue
			}
			log.Debug("Chain syncer: implausible head, dropping peer", "peer", peer.ID(), "number", header.Number, "td", td, "err", err)
			cs.penalize(peer.ID())
			continue
		}
		delete(cs.ahead, peer.ID())
		log.Info("Initiating chain sync", "peer", peer.ID(), "trusted", peer.Trusted(), "head", header.Number, "to", target.Number, "td", td)
		if err := h.downloader.BeaconSync(target, nil); err != nil {
			log.Debug("Chain syncer: BeaconSync trigger failed", "err", err)
			return
		}
		cs.skeletonStarted = true
		return
	}
}

// strictTip cuts headers, given oldest first, down to the run that links to the
// first one and ends in the last header of it that strict accepts. The headers
// below that one need not be accepted by strict: the chain was built on them.
// It returns nothing if strict accepts none.
func strictTip(headers []*types.Header, strict func(*types.Header) bool) []*types.Header {
	end := 0
	for i, h := range headers {
		if i > 0 && (h.ParentHash != headers[i-1].Hash() || h.Number.Uint64() != headers[i-1].Number.Uint64()+1) {
			break
		}
		if strict(h) {
			end = i + 1
		}
	}
	return headers[:end]
}

// checkHead checks header, announced by src with total difficulty td, and
// returns the sync target it allows. Every target is linked to the local chain
// and verified here before the skeleton syncer uses it.
//
//   - With the parent known, the weight is exact and the header is verified;
//     the header is the target.
//   - Otherwise the headers between the head and the local chain are pulled
//     from src, linked by hash and verified, and the weight is exact; the
//     header is the target.
//   - A head more than maxHeadVerifyGap headers ahead cannot be verified that
//     way. It is the target if src is vouched for (see vouched), and refused
//     otherwise.
func (cs *chainSyncer) checkHead(src headerSource, header *types.Header, td *big.Int, vouched bool) (*types.Header, error) {
	chain := cs.handler.chain
	number := header.Number.Uint64()

	// With the parent known, the weight is exact and the header can be verified.
	if number > 0 {
		if parentTd := chain.GetTd(header.ParentHash, number-1); parentTd != nil {
			if want := new(big.Int).Add(parentTd, header.Difficulty); td.Cmp(want) != 0 {
				return nil, fmt.Errorf("td %v, want %v", td, want)
			}
			if err := chain.Engine().VerifyHeader(chain, header); err != nil {
				return nil, err
			}
			return header, nil
		}
	}
	// A clique block weighs at most 2 (in turn), so a chain of number blocks
	// weighs at most that much over genesis, wherever it forks.
	limit := new(big.Int).SetUint64(2 * number)
	limit.Add(limit, chain.Genesis().Difficulty())
	if td.Cmp(limit) > 0 {
		return nil, fmt.Errorf("td %v above %v, the most block %d can weigh", td, limit, number)
	}
	if number == 0 {
		return nil, errors.New("unknown genesis")
	}
	return cs.checkUnlinkedHead(src, header, td, vouched)
}

// order sorts peers, given heaviest first, into the order to try them in:
// trusted peers first, and among both kinds the ones to try last at the end. Of
// those, the one put there first comes first, so that each gets its turn.
func (cs *chainSyncer) order(peers []*eth.Peer) {
	now := time.Now()
	for p, until := range cs.ahead {
		if now.After(until) {
			delete(cs.ahead, p)
		}
	}
	slices.SortStableFunc(peers, func(a, b *eth.Peer) int {
		return cs.ahead[a.ID()].Compare(cs.ahead[b.ID()])
	})
	moveFirst(peers, (*eth.Peer).Trusted)
}

// moveFirst moves the peers that first accepts to the front of peers, keeping
// the order within them and within the other peers.
func moveFirst(peers []*eth.Peer, first func(*eth.Peer) bool) {
	slices.SortStableFunc(peers, func(a, b *eth.Peer) int {
		switch fa, fb := first(a), first(b); {
		case fa == fb:
			return 0
		case fa:
			return -1
		default:
			return 1
		}
	})
}

// vouched reports whether a peer's head is taken as a sync target when it is
// too far ahead to verify. While a trusted peer is connected only a trusted
// peer's is; with no trusted nodes configured, or none of them connected,
// every peer's is.
func (cs *chainSyncer) vouched(peer *eth.Peer) bool {
	return cs.handler.noTrusted || peer.Trusted() || !cs.trustedConnected()
}

// trustedConnected reports whether any connected peer is trusted.
func (cs *chainSyncer) trustedConnected() bool {
	if cs.trustedOnline != nil {
		return cs.trustedOnline()
	}
	if cs.handler.peers == nil {
		return false
	}
	for _, p := range cs.handler.peers.all() {
		if p.Trusted() {
			return true
		}
	}
	return false
}

// checkUnlinkedHead checks a head whose parent is unknown to the local chain
// and returns it as the sync target once it is linked through src and
// verified. If it is ahead of the local clock, the target is the last header
// below it that is not. A head too far ahead to verify is the target only if
// src is vouched for.
func (cs *chainSyncer) checkUnlinkedHead(src headerSource, header *types.Header, td *big.Int, vouched bool) (*types.Header, error) {
	headers, anchorTd, err := cs.linkHead(src, header)
	if errors.Is(err, errAncestryTooLong) {
		if vouched {
			return header, nil
		}
		return nil, errUntrustedFarHead
	}
	if err != nil {
		return nil, err
	}
	want := weigh(anchorTd, headers)
	if td.Cmp(want) != 0 {
		return nil, fmt.Errorf("td %v, want %v", td, want)
	}
	if headers, err = cs.usableHeaders(headers); err != nil {
		return nil, err
	}
	return headers[len(headers)-1], nil
}

// warnFarHead warns, at most every farHeadWarnInterval, that an untrusted
// peer's head is too far ahead to take while a trusted peer is connected.
func (cs *chainSyncer) warnFarHead(peer string, number *big.Int) {
	if time.Since(cs.farHeadWarned) < farHeadWarnInterval {
		return
	}
	cs.farHeadWarned = time.Now()
	log.Warn("Chain head too far ahead to verify, syncing from a trusted peer instead", "peer", peer, "head", number, "local", cs.localHead().Number, "limit", maxHeadVerifyGap)
}

// weigh returns the total difficulty of headers on top of a block weighing td.
func weigh(td *big.Int, headers []*types.Header) *big.Int {
	sum := new(big.Int).Set(td)
	for _, h := range headers {
		sum.Add(sum, h.Difficulty)
	}
	return sum
}

// verifyHeaders verifies a contiguous run of headers whose first parent is in
// the local chain.
func (cs *chainSyncer) verifyHeaders(headers []*types.Header) error {
	_, err := cs.countValid(headers)
	return err
}

// countValid verifies like verifyHeaders and also returns how many headers are
// valid before the one the error is about.
func (cs *chainSyncer) countValid(headers []*types.Header) (int, error) {
	chain := cs.handler.chain
	abort, results := chain.Engine().VerifyHeaders(chain, headers)
	defer close(abort)
	for i := range headers {
		if err := <-results; err != nil {
			return i, fmt.Errorf("header %d: %w", headers[i].Number, err)
		}
	}
	return len(headers), nil
}

// usableHeaders verifies like verifyHeaders, but cuts the headers where they get
// ahead of the local clock. The first one that is may still be valid, and it says
// nothing against the peer or the headers below it. As it is not verified, it
// does not count as built on them either, so what is left ends in a seal in
// strict form again. If nothing is left the error is ErrFutureBlock.
func (cs *chainSyncer) usableHeaders(headers []*types.Header) ([]*types.Header, error) {
	valid, err := cs.countValid(headers)
	if errors.Is(err, consensus.ErrFutureBlock) {
		if usable := strictTip(headers[:valid], cs.handler.strictSeal); len(usable) > 0 {
			return usable, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return headers, nil
}

// linkHead pulls from src the headers between header and the local chain,
// at most maxHeadVerifyGap of them. It returns them oldest first, ending with
// header, together with the total difficulty of the local block they extend.
func (cs *chainSyncer) linkHead(src headerSource, header *types.Header) ([]*types.Header, *big.Int, error) {
	chain := cs.handler.chain

	// A head this far above the local frontier cannot link within the limit;
	// do not pull headers to find that out.
	if local := cs.localHead().Number.Uint64(); header.Number.Uint64() > local+maxHeadVerifyGap {
		return nil, nil, errAncestryTooLong
	}
	linked := []*types.Header{header}
	for next := header; len(linked) <= maxHeadVerifyGap; {
		number := next.Number.Uint64()
		if td := chain.GetTd(next.ParentHash, number-1); td != nil {
			slices.Reverse(linked)
			return linked, td, nil
		}
		if number == 1 {
			return nil, nil, errors.New("chain does not link to the local genesis")
		}
		amount := min(downloader.MaxHeaderFetch, maxHeadVerifyGap+1-len(linked), int(number-1))
		batch, err := src.ancestors(next.ParentHash, amount)
		if err != nil {
			return nil, nil, fmt.Errorf("ancestors of %d: %w", number, err)
		}
		if len(batch) == 0 {
			return nil, nil, fmt.Errorf("no ancestors served below %d", number)
		}
		for _, h := range batch {
			if h.Hash() != next.ParentHash || h.Number.Uint64()+1 != next.Number.Uint64() {
				return nil, nil, fmt.Errorf("ancestor %d does not link", next.Number.Uint64()-1)
			}
			linked = append(linked, h)
			next = h
			if chain.GetTd(next.ParentHash, next.Number.Uint64()-1) != nil {
				break
			}
		}
	}
	return nil, nil, errAncestryTooLong
}

// localHead returns the head of the local chain that ourTD weighs.
func (cs *chainSyncer) localHead() *types.Header {
	h := cs.handler
	head := h.chain.CurrentBlock()
	if pivot := rawdb.ReadLastPivotNumber(h.database); pivot != nil && head.Number.Uint64() < *pivot {
		head = h.chain.CurrentSnapBlock()
	}
	return head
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
	peers := cs.handler.peers.peersByTD()
	if len(peers) == 0 {
		return
	}
	cs.order(peers)
	cs.extendSkeleton(peers[0], false) // the first peer in order, a trusted one if any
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
//
// strict is set when the peer has announced a chain heavier than ours. Then a
// peer that serves nothing above the skeleton head, or does not answer, has
// not backed its claim: report false so the caller checks its head afresh and
// drops it if the head does not hold, instead of keeping it as the target of
// every later wakeup.
//
// When the skeleton head is in the local chain, the headers are linked to it
// and verified first, and a peer serving invalid ones is dropped. Ones ahead of
// the local clock are left for a later wakeup. Below that
// (a sync still filling) they cannot be verified yet, so they are taken only
// from a vouched-for peer; block import verifies them.
func (cs *chainSyncer) extendSkeleton(best *eth.Peer, strict bool) bool {
	d := cs.handler.downloader
	head := d.SkeletonHead()
	if head == nil {
		return false
	}
	local := cs.handler.chain.GetHeader(head.Hash(), head.Number.Uint64())
	if local == nil && !cs.vouched(best) {
		return !strict // nothing to verify its headers against
	}
	headers, err := fetchHeaderRange(best, head.Number.Uint64()+1, downloader.MaxHeaderFetch)
	if err != nil {
		log.Debug("Skeleton extend: header fetch failed", "peer", best.ID(), "err", err)
		return !strict // a hiccup while following the tip; a lapse when claiming to be ahead
	}
	headers = strictTip(headers, cs.handler.strictSeal)
	if len(headers) == 0 {
		return !strict
	}
	// When the skeleton head is in the local chain (sync has caught up to it),
	// the headers above it can be verified before they extend the skeleton,
	// and a peer serving invalid ones is no peer to sync from.
	if local != nil {
		linked := 0
		for parent := head; linked < len(headers) && headers[linked].ParentHash == parent.Hash() && headers[linked].Number.Uint64() == parent.Number.Uint64()+1; linked++ {
			parent = headers[linked]
		}
		headers = headers[:linked]
		if len(headers) == 0 {
			return false // not on the local chain: its head is checked afresh
		}
		headers, err = cs.usableHeaders(headers)
		if errors.Is(err, consensus.ErrFutureBlock) {
			log.Debug("Skeleton extend: headers not usable yet", "peer", best.ID(), "err", err)
			cs.tryLast(best.ID())
			return false
		}
		if err != nil {
			log.Debug("Skeleton extend: invalid headers, dropping peer", "peer", best.ID(), "err", err)
			cs.penalize(best.ID())
			return false
		}
	}
	for i, header := range headers {
		if err := d.BeaconExtend(header); err != nil {
			log.Debug("Skeleton extend stopped", "number", header.Number, "err", err)
			return i > 0
		}
	}
	return true
}

// fetchHead pulls the header with the given hash from the peer, used to resolve
// a peer-announced head into the *types.Header that BeaconSync requires as its
// target. In the same request it asks for the headers above it, which a peer has
// if its chain went on since the announcement. Those are not checked to link.
func fetchHead(peer *eth.Peer, hash common.Hash) ([]*types.Header, error) {
	sink := make(chan *eth.Response, 1)
	req, err := peer.RequestHeadersByHash(hash, 1+maxHeadersAboveHead, 0, false, sink)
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
		if len(headers) == 0 || len(headers) > 1+maxHeadersAboveHead || headers[0].Hash() != hash {
			res.Done <- errors.New("head header mismatch")
			return nil, errors.New("head header mismatch")
		}
		res.Done <- nil
		return headers, nil
	case <-timer.C:
		return nil, errors.New("head header request timed out")
	}
}

// fetchAncestors pulls up to amount contiguous headers from the peer, starting
// at the header with the given hash and walking towards genesis.
func fetchAncestors(peer *eth.Peer, hash common.Hash, amount int) ([]*types.Header, error) {
	sink := make(chan *eth.Response, 1)
	req, err := peer.RequestHeadersByHash(hash, amount, 0, true, sink)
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
		return nil, errors.New("ancestor request timed out")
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
