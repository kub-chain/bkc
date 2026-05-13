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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
)

const (
	// chainSyncTickInterval is how often the PoSA chain syncer re-evaluates
	// peer heads. BeaconSync is idempotent against repeated targets so a
	// fixed cadence is safe even while a sync is in flight.
	chainSyncTickInterval = 5 * time.Second

	// chainSyncMinGap is the minimum block lead a peer must have over our
	// local head before we hand the gap to the downloader. Below this the
	// legacy block-gossip fetcher handles propagation more cheaply.
	chainSyncMinGap = 16

	// chainSyncHeaderTimeout bounds how long we wait for the head header
	// that seeds a BeaconSync target.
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

// chainSyncer drives downloader.BeaconSync on PoSA chains where there is no
// consensus layer to push forkchoice updates. It periodically inspects the
// peer set, picks the peer with the highest reported head, and feeds that
// head to the downloader as a sync target.
//
// Live block propagation (small gaps, fresh blocks) is handled separately by
// the BlockFetcher subscribed to NewBlock / NewBlockHashes; this loop only
// fires when a peer is at least chainSyncMinGap blocks ahead of us, which is
// the case after a reconnect, fresh node start, or extended downtime.
func (h *handler) chainSyncer() {
	defer h.wg.Done()

	ticker := time.NewTicker(chainSyncTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			h.tryBeaconSync()
		case <-h.quitSync:
			return
		}
	}
}

// tryBeaconSync selects the best peer and, if it is far enough ahead of the
// local chain, fetches its head header and hands it to downloader.BeaconSync.
//
// "Best" is the peer with the highest LatestBlock in its BlockRange. For
// eth/66 peers the BlockRange is synthesised in handleBlockBroadcast from
// the TD field of incoming NewBlock messages; for eth/69+ peers it is
// pushed directly via BlockRangeUpdateMsg.
func (h *handler) tryBeaconSync() {
	// Skip if a sync cycle is already in flight: BeaconSync would otherwise
	// retarget the skeleton every tick as peer heads advance, thrashing the
	// in-progress state download. Snap sync in particular needs a stable
	// pivot to complete the heal phase.
	if h.downloader.Synchronising() {
		return
	}
	var (
		best     *eth.Peer
		bestNum  uint64
		bestHash common.Hash
	)
	for _, p := range h.peers.all() {
		r := p.BlockRange()
		if r == nil {
			continue
		}
		if r.LatestBlock > bestNum {
			best = p.Peer
			bestNum = r.LatestBlock
			bestHash = r.LatestBlockHash
		}
	}
	if best == nil {
		return
	}
	local := h.chain.CurrentBlock().Number.Uint64()
	if bestNum < local+chainSyncMinGap {
		// We're effectively caught up with the network. Flip the synced flag
		// so the node accepts inbound transaction broadcasts and announcements.
		// (The downloader.success callback fires only at the end of a real
		// BeaconSync cycle; nodes that boot already in sync would otherwise
		// never reach that path.)
		h.enableSyncedFeatures()
		return
	}

	header, err := fetchHeadHeader(best, bestHash)
	if err != nil {
		log.Debug("Chain syncer: head header fetch failed", "peer", best.ID(), "err", err)
		return
	}
	log.Info("Initiating chain sync", "peer", best.ID(), "from", local, "to", bestNum)
	if err := h.downloader.BeaconSync(header, nil); err != nil {
		log.Debug("Chain syncer: BeaconSync trigger failed", "err", err)
	}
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
