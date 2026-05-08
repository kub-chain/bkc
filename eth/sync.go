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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
)

const (
	// catchUpBatchSize is the number of headers fetched per round-trip during
	// PoSA catch-up. Matches the conservative batch size used by the downloader.
	catchUpBatchSize = 192

	// catchUpRequestTimeout bounds how long a single header or body request
	// will wait for a response before the catch-up loop bails.
	catchUpRequestTimeout = 15 * time.Second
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

// syncWithPeer drives a forward catch-up sync against a freshly-connected peer
// on PoSA / clique chains. It is a deliberately simple linear pull: request a
// batch of headers, fetch their bodies, assemble blocks, insert via the chain.
//
// We avoid the post-merge `downloader.BeaconSync` skeleton path because PoSA
// chains never have a Consensus Layer and never initialize a skeleton. clique
// is linear (no deep reorgs, no fork-choice) so a straight forward pull is
// both sufficient and safer.
//
// Runs as a fire-and-forget goroutine. Errors abort the loop and are logged;
// peer registration is never blocked.
func (h *handler) syncWithPeer(peer *eth.Peer) {
	if !h.usesLegacyBlockGossip() {
		return
	}
	br := peer.BlockRange()
	if br == nil {
		return
	}
	localHead := h.chain.CurrentBlock().Number.Uint64()
	if br.LatestBlock <= localHead {
		return
	}
	log.Info("PoSA catch-up starting", "peer", peer.ID(), "local", localHead, "peer-head", br.LatestBlock)
	go h.catchUpLoop(peer)
}

// catchUpLoop pulls blocks forward in fixed-size batches until the local chain
// reaches the peer's reported head or an error occurs.
func (h *handler) catchUpLoop(peer *eth.Peer) {
	for {
		local := h.chain.CurrentBlock().Number.Uint64()
		br := peer.BlockRange()
		if br == nil {
			return
		}
		if br.LatestBlock <= local {
			log.Info("PoSA catch-up complete", "peer", peer.ID(), "head", local)
			return
		}
		count := br.LatestBlock - local
		if count > catchUpBatchSize {
			count = catchUpBatchSize
		}
		from := local + 1

		headers, err := requestHeadersBatch(peer, from, count)
		if err != nil {
			log.Warn("PoSA catch-up: header request failed", "peer", peer.ID(), "from", from, "err", err)
			return
		}
		if len(headers) == 0 {
			log.Warn("PoSA catch-up: peer returned no headers", "peer", peer.ID(), "from", from)
			return
		}

		blocks, err := assembleBlocks(peer, headers)
		if err != nil {
			log.Warn("PoSA catch-up: assemble failed", "peer", peer.ID(), "err", err)
			return
		}
		if _, err := h.chain.InsertChain(blocks); err != nil {
			log.Warn("PoSA catch-up: insert failed", "peer", peer.ID(), "err", err)
			return
		}
		log.Debug("PoSA catch-up: inserted batch", "peer", peer.ID(), "count", len(blocks), "head", h.chain.CurrentBlock().Number.Uint64())
	}
}

// requestHeadersBatch fetches a contiguous range of headers from the peer.
// The returned slice may be shorter than count if the peer doesn't have all
// of them; the caller's loop will pick up where it left off.
func requestHeadersBatch(peer *eth.Peer, from, count uint64) ([]*types.Header, error) {
	resCh := make(chan *eth.Response)
	req, err := peer.RequestHeadersByNumber(from, int(count), 0, false, resCh)
	if err != nil {
		return nil, fmt.Errorf("RequestHeadersByNumber: %w", err)
	}
	defer req.Close()

	timer := time.NewTimer(catchUpRequestTimeout)
	defer timer.Stop()
	select {
	case res := <-resCh:
		headers := *res.Res.(*eth.BlockHeadersRequest)
		res.Done <- nil
		return headers, nil
	case <-timer.C:
		return nil, errors.New("header request timeout")
	}
}

// assembleBlocks pairs each header with its body. Empty-body headers (no txs,
// no uncles) are constructed directly without a body request to save a
// round-trip; the rest are bulk-fetched via RequestBodies. Withdrawals are
// threaded through but always nil on clique (no Shanghai support).
func assembleBlocks(peer *eth.Peer, headers []*types.Header) ([]*types.Block, error) {
	blocks := make([]*types.Block, len(headers))

	// Collect headers that need body fetching, remembering their slot.
	var (
		needBody []common.Hash
		bodySlot = make(map[common.Hash]int, len(headers))
	)
	for i, hdr := range headers {
		if hdr.TxHash == types.EmptyTxsHash && hdr.UncleHash == types.EmptyUncleHash {
			blocks[i] = types.NewBlockWithHeader(hdr)
			continue
		}
		hash := hdr.Hash()
		needBody = append(needBody, hash)
		bodySlot[hash] = i
	}

	if len(needBody) == 0 {
		return blocks, nil
	}

	resCh := make(chan *eth.Response)
	req, err := peer.RequestBodies(needBody, resCh)
	if err != nil {
		return nil, fmt.Errorf("RequestBodies: %w", err)
	}
	defer req.Close()

	timer := time.NewTimer(catchUpRequestTimeout)
	defer timer.Stop()

	select {
	case res := <-resCh:
		bodies := *res.Res.(*eth.BlockBodiesResponse)
		res.Done <- nil

		if len(bodies) != len(needBody) {
			return nil, fmt.Errorf("body count mismatch: requested %d, got %d", len(needBody), len(bodies))
		}
		for i, hash := range needBody {
			slot := bodySlot[hash]
			body, err := decodeBlockBody(bodies[i])
			if err != nil {
				return nil, fmt.Errorf("decode body for %x: %w", hash[:8], err)
			}
			blocks[slot] = types.NewBlockWithHeader(headers[slot]).WithBody(body)
		}
		return blocks, nil
	case <-timer.C:
		return nil, errors.New("body request timeout")
	}
}

// decodeBlockBody materializes the lazily-decoded RawList fields of an
// eth.BlockBody into a concrete types.Body suitable for Block.WithBody.
func decodeBlockBody(b eth.BlockBody) (types.Body, error) {
	txs, err := b.Transactions.Items()
	if err != nil {
		return types.Body{}, fmt.Errorf("decode txs: %w", err)
	}
	uncles, err := b.Uncles.Items()
	if err != nil {
		return types.Body{}, fmt.Errorf("decode uncles: %w", err)
	}
	body := types.Body{Transactions: txs, Uncles: uncles}
	if b.Withdrawals != nil {
		ws, err := b.Withdrawals.Items()
		if err != nil {
			return types.Body{}, fmt.Errorf("decode withdrawals: %w", err)
		}
		body.Withdrawals = ws
	}
	return body, nil
}
