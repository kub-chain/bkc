// Copyright 2024 The go-ethereum Authors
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
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// mainLoop is the clique sealing goroutine. It subscribes to chain head events
// and triggers a new commitWork on each new head (reorgs included). It exits
// when ctx is cancelled.
func (miner *Miner) mainLoop(ctx context.Context) {
	defer close(miner.exitCh)

	chainHeadCh := make(chan core.ChainHeadEvent, 2)
	sub := miner.chain.SubscribeChainHeadEvent(chainHeadCh)
	defer sub.Unsubscribe()

	// Track how to cancel the currently-pending Seal goroutine.
	var cancelSeal func()
	stopPending := func() {
		if cancelSeal != nil {
			cancelSeal()
			cancelSeal = nil
		}
	}

	// Kick off the first sealing attempt right away.
	cancelSeal = miner.commitWork(ctx)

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
			cancelSeal = miner.commitWork(ctx)
		}
	}
}

// commitWork builds one clique block on top of the current head and hands it
// to engine.Seal. It returns a cancel func that aborts the in-flight Seal
// goroutine (safe to call multiple times).
func (miner *Miner) commitWork(ctx context.Context) (cancel func()) {
	miner.coinbaseMu.RLock()
	coinbase := miner.coinbase
	miner.coinbaseMu.RUnlock()

	if coinbase == (common.Address{}) {
		log.Warn("Clique mining: coinbase not set, skipping")
		return func() {}
	}

	head := miner.chain.CurrentHeader()
	timestamp := uint64(time.Now().Unix())
	if head.Time >= timestamp {
		timestamp = head.Time + 1
	}

	result := miner.generateWork(ctx, &generateParams{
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

	if err := miner.engine.Seal(miner.chain, result.block, miner.resultCh, stopCh); err != nil {
		log.Error("Clique: engine.Seal failed", "err", err)
		safeStop()
		return func() {}
	}
	return safeStop
}

// resultLoop receives sealed blocks from the sealing engine and inserts them
// into the canonical chain. It exits when ctx is cancelled.
func (miner *Miner) resultLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return

		case block, ok := <-miner.resultCh:
			if !ok || block == nil {
				continue
			}
			if _, err := miner.chain.InsertChain(types.Blocks{block}); err != nil {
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
