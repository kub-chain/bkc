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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

// Backend wraps all methods required for mining. Only full node is capable
// to offer all the functions here.
// Backend wraps all methods required for mining. Only full node is capable
// to offer all the functions here.
type Backend interface {
	BlockChain() *core.BlockChain
	TxPool() *txpool.TxPool
}

// Config is the configuration parameters of mining.
type Config struct {
	Etherbase           common.Address `toml:"-"`          // Deprecated
	SealerAddress       common.Address `toml:"-"`          // Clique signer address; falls back to first wallet account when unset
	PendingFeeRecipient common.Address `toml:"-"`          // Address for pending block rewards.
	ExtraData           hexutil.Bytes  `toml:",omitempty"` // Block extra data set by the miner
	GasFloor            uint64         // Target gas floor for mined blocks.
	GasCeil             uint64         // Target gas ceiling for mined blocks.
	GasPrice            *big.Int       // Minimum gas price for mining a transaction
	Recommit            time.Duration  // The time interval for miner to re-create mining work.
	MaxBlobsPerBlock    int            // Maximum number of blobs per block (0 for unset uses protocol default)
	NewPayloadTimeout   time.Duration  // The maximum time allowance for creating a new payload

	// BBT: deadline-interrupt — DelayLeftOver is the extra time reserved at the
	// end of the block's time slot for finalizing and committing the block
	// (Finalize + Seal + broadcast). Writing the block to disk happens after
	// seal in resultLoop and is excluded — it does not compress this slack.
	//
	// Pointer + omitempty so the field can be left absent in TOML/JSON configs
	// (nil = feature off, experimental opt-in). A non-nil value causes the
	// clique mining loop to interrupt transaction packing at
	// header.Time - *DelayLeftOver, shipping whatever has been applied so far so
	// the block seals on schedule. When non-nil it is guaranteed positive,
	// validated at flag-parse time in cmd/utils.setMiner.
	//
	// Matches bnb-chain/bsc/miner/minerconfig.Config.DelayLeftOver.
	DelayLeftOver *time.Duration `toml:",omitempty"`

	// BBT: phase-metrics — BlockProfile, when non-nil, enables per-block
	// phase-timing emission to a dedicated InfluxDB (v1) for the "by block"
	// stacked-bar dashboard. nil = off (default, opt-in). This is separate from
	// the global --metrics.influxdb push reporter; it writes one point per
	// sealed block, off the sealing hot path. Enabled by setting
	// --miner.blockprofile.influxdb.endpoint.
	BlockProfile *BlockProfileConfig `toml:",omitempty"`
}

// BlockProfileConfig configures the per-block phase-timing InfluxDB writer.
//
// BBT: phase-metrics
type BlockProfileConfig struct {
	Endpoint string            // InfluxDB v1 HTTP endpoint, e.g. http://localhost:8086 (required; presence enables the feature)
	Database string            // target database (default "geth_blockprofile")
	Username string            // optional basic-auth user
	Password string            // optional basic-auth password
	Tags     map[string]string // static tags attached to every point, e.g. {"node":"val-1"}
}

// DefaultDelayLeftOver is the recommended starter value for 1s clique blocks on
// this fork. Used only as the displayed default for the --miner.delayleftover
// CLI flag; it is NOT applied automatically when the field is nil — the feature
// is experimental and opt-in.
//
// BBT: deadline-interrupt — tune per node after measuring p99 of
// FinalizeAndAssemble under load.
const DefaultDelayLeftOver = 200 * time.Millisecond

// DefaultConfig contains default settings for miner.
var DefaultConfig = Config{
	GasCeil:  60_000_000,
	GasPrice: big.NewInt(params.GWei / 1000),

	// The default recommit time is chosen as two seconds since
	// consensus-layer usually will wait a half slot of time(6s)
	// for payload generation. It should be enough for Geth to
	// run 3 rounds.
	Recommit:          2 * time.Second,
	NewPayloadTimeout: 2 * time.Second,
}

// Miner creates blocks and submits them to the consensus engine for sealing.
// It follows the go-ethereum-13 lifecycle pattern: a persistent update()
// goroutine serialises Start/Stop signals, while the worker owns four
// long-lived goroutines (mainLoop, newWorkLoop, taskLoop, resultLoop).
type Miner struct {
	confMu      sync.RWMutex // protects config fields: GasCeil, GasPrice, ExtraData, Recommit, prio
	config      *Config
	chainConfig *params.ChainConfig
	engine      consensus.Engine
	txpool      *txpool.TxPool
	prio        []common.Address
	chain       *core.BlockChain
	pending     *pending
	pendingMu   sync.Mutex

	worker *worker

	// Lifecycle channels
	exitCh  chan struct{}
	startCh chan struct{}
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// New creates a new miner with provided config.
func New(eth Backend, config Config, engine consensus.Engine) *Miner {
	m := &Miner{
		config:      &config,
		chainConfig: eth.BlockChain().Config(),
		engine:      engine,
		txpool:      eth.TxPool(),
		chain:       eth.BlockChain(),
		pending:     &pending{},
		startCh:     make(chan struct{}, 1),
		stopCh:      make(chan struct{}, 1),
		exitCh:      make(chan struct{}),
	}
	m.worker = newWorker(m)
	m.wg.Add(1)
	go m.update()
	return m
}

// update is a one-shot goroutine that serialises Start/Stop/Close signals
// and forwards them to the worker.
func (miner *Miner) update() {
	defer miner.wg.Done()
	for {
		select {
		case <-miner.startCh:
			miner.worker.start()
		case <-miner.stopCh:
			miner.worker.stop()
		case <-miner.exitCh:
			miner.worker.close()
			return
		}
	}
}

// Pending returns the currently pending block and associated receipts, logs
// and statedb. The returned values can be nil in case the pending block is
// not initialized.
//
// BKC: on clique, "pending" is answered with the latest block. Building the
// next block needs the clique system transactions (distributeReward, slash,
// commitSpan), which only a sealer can sign, so a node that is not a sealer
// cannot build it whenever it carries fees. Sealers answer the same way so
// every node returns the same block.
func (miner *Miner) Pending() (*types.Block, types.Receipts, *state.StateDB) {
	if _, ok := miner.engine.(*clique.Clique); ok {
		return miner.latest()
	}
	pending := miner.getPending()
	if pending == nil {
		return nil, nil, nil
	}
	return pending.block, pending.receipts, pending.stateDB.Copy()
}

// latest returns the head block, its receipts and a copy of its state, or nils
// if the head state is not available.
func (miner *Miner) latest() (*types.Block, types.Receipts, *state.StateDB) {
	header := miner.chain.CurrentBlock()
	block := miner.chain.GetBlock(header.Hash(), header.Number.Uint64())
	if block == nil {
		return nil, nil, nil
	}
	statedb, err := miner.chain.StateAt(header)
	if err != nil {
		return nil, nil, nil
	}
	return block, miner.chain.GetReceiptsByHash(header.Hash()), statedb
}

// PendingBlock returns the currently pending block. The returned block can be
// nil in case the pending block is not initialized.
//
// Note, to access both the pending block and the pending state simultaneously,
// please use Pending(), as the pending state can change between multiple method calls.
func (miner *Miner) PendingBlock() *types.Block {
	return miner.worker.pendingBlock()
}

// PendingBlockAndReceipts returns the currently pending block and corresponding receipts.
// The returned values can be nil in case the pending block is not initialized.
func (miner *Miner) PendingBlockAndReceipts() (*types.Block, types.Receipts) {
	return miner.worker.pendingBlockAndReceipts()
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

// SetRecommitInterval sets the interval for sealing work resubmitting.
func (miner *Miner) SetRecommitInterval(interval time.Duration) {
	miner.worker.setRecommitInterval(interval)
}

// SetCoinbase sets the address that will be used as the fee recipient when
// building clique-sealed blocks.
func (miner *Miner) SetCoinbase(addr common.Address) {
	miner.worker.setCoinbase(addr)
}

// SetEtherbase is an alias for SetCoinbase.
func (miner *Miner) SetEtherbase(addr common.Address) {
	miner.SetCoinbase(addr)
}

// SetGasCeil sets the gaslimit to strive for when mining blocks post 1559.
// For pre-1559 blocks, it sets the ceiling.


func (miner *Miner) GetCoinbase() common.Address {
	return miner.worker.getCoinbase()
}

// Hashrate returns the current mining hashrate. Always 0 for Clique PoA.
func (miner *Miner) Hashrate() uint64 { return 0 }

// SubscribePendingLogs starts delivering logs from pending transactions
// to the given channel.
func (miner *Miner) SubscribePendingLogs(ch chan<- []*types.Log) event.Subscription {
	return miner.worker.pendingLogsFeed.Subscribe(ch)
}

// BuildPayload builds the payload according to the provided parameters.
func (miner *Miner) BuildPayload(ctx context.Context, args *BuildPayloadArgs, witness bool) (*Payload, error) {
	return miner.buildPayload(ctx, args, witness)
}

// Start signals the miner to begin sealing. Non-blocking; the actual goroutines
// are driven by the internal worker which was started in New().
func (miner *Miner) Start() error {
	miner.startCh <- struct{}{}
	return nil
}

// Mining reports whether the sealing loop is currently active.
func (miner *Miner) Mining() bool {
	return miner.worker.isRunning()
}

// Stop halts autonomous block production.
func (miner *Miner) Stop() error {
	miner.stopCh <- struct{}{}
	return nil
}

// Close terminates all background goroutines.
func (miner *Miner) Close() {
	close(miner.exitCh)
	miner.wg.Wait()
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
