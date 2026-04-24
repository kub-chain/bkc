// Copyright 2014 The go-ethereum Authors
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

// Package miner implements Ethereum block creation and mining.
package miner

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

// Backend wraps all methods required for mining. Only full node is capable
// to offer all the functions here.
type Backend interface {
	BlockChain() *core.BlockChain
	TxPool() *txpool.TxPool
}

// Config is the configuration parameters of mining.
type Config struct {
	Etherbase           common.Address `toml:"-"`          // Deprecated
	PendingFeeRecipient common.Address `toml:"-"`          // Address for pending block rewards.
	ExtraData           hexutil.Bytes  `toml:",omitempty"` // Block extra data set by the miner
	GasCeil             uint64         // Target gas ceiling for mined blocks.
	GasPrice            *big.Int       // Minimum gas price for mining a transaction
	Recommit            time.Duration  // The time interval for miner to re-create mining work.
	MaxBlobsPerBlock    int            // Maximum number of blobs per block (0 for unset uses protocol default)
}

// DefaultConfig contains default settings for miner.
var DefaultConfig = Config{
	GasCeil:  60_000_000,
	GasPrice: big.NewInt(params.GWei / 1000),

	// The default recommit time is chosen as two seconds since
	// consensus-layer usually will wait a half slot of time(6s)
	// for payload generation. It should be enough for Geth to
	// run 3 rounds.
	Recommit: 2 * time.Second,
}

// Miner is the main object which takes care of submitting new work to consensus
// engine and gathering the sealing result.
type Miner struct {
	confMu      sync.RWMutex // The lock used to protect the config fields: GasCeil, GasTip and Extradata
	config      *Config
	chainConfig *params.ChainConfig
	engine      consensus.Engine
	txpool      *txpool.TxPool
	prio        []common.Address // A list of senders to prioritize
	chain       *core.BlockChain
	pending     *pending
	pendingMu   sync.Mutex // Lock protects the pending block

	// Clique sealing fields
	coinbase   common.Address
	coinbaseMu sync.RWMutex
	mining     atomic.Bool
	stopFn     context.CancelFunc
	exitCh     chan struct{}
	resultCh   chan *types.Block
}

// New creates a new miner with provided config.
func New(eth Backend, config Config, engine consensus.Engine) *Miner {
	return &Miner{
		config:      &config,
		chainConfig: eth.BlockChain().Config(),
		engine:      engine,
		txpool:      eth.TxPool(),
		chain:       eth.BlockChain(),
		pending:     &pending{},
	}
}

// Pending returns the currently pending block and associated receipts, logs
// and statedb. The returned values can be nil in case the pending block is
// not initialized.
func (miner *Miner) Pending() (*types.Block, types.Receipts, *state.StateDB) {
	pending := miner.getPending()
	if pending == nil {
		return nil, nil, nil
	}
	return pending.block, pending.receipts, pending.stateDB.Copy()
}

// SetExtra sets the content used to initialize the block extra field.
func (miner *Miner) SetExtra(extra []byte) error {
	if uint64(len(extra)) > params.MaximumExtraDataSize {
		return fmt.Errorf("extra exceeds max length. %d > %v", len(extra), params.MaximumExtraDataSize)
	}
	miner.confMu.Lock()
	miner.config.ExtraData = extra
	miner.confMu.Unlock()
	return nil
}

// SetPrioAddresses sets a list of addresses to prioritize for transaction inclusion.
func (miner *Miner) SetPrioAddresses(prio []common.Address) {
	miner.confMu.Lock()
	miner.prio = prio
	miner.confMu.Unlock()
}

// SetGasCeil sets the gaslimit to strive for when mining blocks post 1559.
// For pre-1559 blocks, it sets the ceiling.
func (miner *Miner) SetGasCeil(ceil uint64) {
	miner.confMu.Lock()
	miner.config.GasCeil = ceil
	miner.confMu.Unlock()
}

// SetGasTip sets the minimum gas tip for inclusion.
func (miner *Miner) SetGasTip(tip *big.Int) error {
	miner.confMu.Lock()
	miner.config.GasPrice = tip
	miner.confMu.Unlock()
	return nil
}

// BuildPayload builds the payload according to the provided parameters.
func (miner *Miner) BuildPayload(ctx context.Context, args *BuildPayloadArgs, witness bool) (*Payload, error) {
	return miner.buildPayload(ctx, args, witness)
}

// SetCoinbase sets the address that will be used as the fee recipient when
// building clique-sealed blocks.
func (miner *Miner) SetCoinbase(addr common.Address) {
	miner.coinbaseMu.Lock()
	miner.coinbase = addr
	miner.coinbaseMu.Unlock()
}

// Start begins the clique sealing loop. It is idempotent: calling Start when
// already mining returns nil without side effects. Returning error allows
// *Miner to satisfy node.Lifecycle so it can be registered directly with
// stack.RegisterLifecycle.
func (miner *Miner) Start() error {
	// CompareAndSwap(false→true) atomically sets mining=true only if it was
	// false. If another goroutine already set it to true, the swap fails and
	// we return immediately — making Start safe to call multiple times.
	if !miner.mining.CompareAndSwap(false, true) {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	miner.stopFn = cancel
	miner.exitCh = make(chan struct{})
	miner.resultCh = make(chan *types.Block, 1)

	go miner.resultLoop(ctx)
	go miner.mainLoop(ctx)
	return nil
}

// Stop halts the clique sealing loop and waits for it to finish.
func (miner *Miner) Stop() error {
	if !miner.mining.CompareAndSwap(true, false) {
		return nil
	}
	if miner.stopFn != nil {
		miner.stopFn()
	}
	if miner.exitCh != nil {
		<-miner.exitCh
	}
	return nil
}

// getPending retrieves the pending block based on the current head block.
// The result might be nil if pending generation is failed.
func (miner *Miner) getPending() *newPayloadResult {
	header := miner.chain.CurrentHeader()
	miner.pendingMu.Lock()
	defer miner.pendingMu.Unlock()

	if cached := miner.pending.resolve(header.Hash()); cached != nil {
		return cached
	}
	var (
		timestamp  = uint64(time.Now().Unix())
		withdrawal types.Withdrawals
	)
	if miner.chainConfig.IsShanghai(new(big.Int).Add(header.Number, big.NewInt(1)), timestamp) {
		withdrawal = []*types.Withdrawal{}
	}
	ret := miner.generateWork(context.Background(),
		&generateParams{
			timestamp:   timestamp,
			forceTime:   false,
			parentHash:  header.Hash(),
			coinbase:    miner.config.PendingFeeRecipient,
			random:      common.Hash{},
			withdrawals: withdrawal,
			beaconRoot:  nil,
			noTxs:       false,
		}, false) // we will never make a witness for a pending block
	if ret.err != nil {
		return nil
	}
	miner.pending.update(header.Hash(), ret)
	return ret
}

// The functions below restore the clique block-production loop that upstream
// geth v1.17 removed after The Merge. Post-merge geth assumes an external
// Consensus Layer drives block production via the Engine API; for BKC's
// pre-merge clique chain (TTD = MaxUint64) there is no CL, so we need this loop
// to seal blocks locally. mainLoop, commitWork, and resultLoop replace the
// legacy worker goroutine that was stripped from the upstream codebase.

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
