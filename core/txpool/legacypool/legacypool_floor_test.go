// Copyright 2026 The go-ethereum Authors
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

package legacypool

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

// floorEngine is a consensus engine that only knows the base fee floor of the
// next block. floor nil means it cannot read it.
type floorEngine struct {
	consensus.Engine
	floor atomic.Pointer[big.Int]
}

func (e *floorEngine) NextBaseFeeFloor(consensus.ChainHeaderReader, *types.Header) (*big.Int, bool) {
	floor := e.floor.Load()
	return floor, floor != nil
}

// floorChain is a test chain that also exposes the engine, as core.BlockChain does.
type floorChain struct {
	*testBlockChain
	engine *floorEngine
}

func (c *floorChain) Engine() consensus.Engine                       { return c.engine }
func (c *floorChain) CurrentHeader() *types.Header                   { return c.CurrentBlock() }
func (c *floorChain) GetHeader(common.Hash, uint64) *types.Header    { return nil }
func (c *floorChain) GetHeaderByNumber(uint64) *types.Header         { return nil }
func (c *floorChain) GetHeaderByHash(common.Hash) *types.Header      { return nil }
func (c *floorChain) GetTd(hash common.Hash, number uint64) *big.Int { return nil }

func cliqueLondonConfig() *params.ChainConfig {
	cpy := *eip1559Config
	cpy.Clique = &params.CliqueConfig{Period: 1, Epoch: 30000}
	return &cpy
}

func setupFloorPool(t *testing.T, floor *big.Int) (*LegacyPool, *floorEngine) {
	t.Helper()
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	engine := new(floorEngine)
	engine.floor.Store(floor)
	chain := &floorChain{newTestBlockChain(cliqueLondonConfig(), 10000000, statedb, new(event.Feed)), engine}

	pool := New(testTxPoolConfig, chain)
	if err := pool.Init(testTxPoolConfig.PriceLimit, chain.CurrentBlock(), newReserver()); err != nil {
		t.Fatal(err)
	}
	<-pool.initDoneCh
	t.Cleanup(func() { pool.Close() })
	return pool, engine
}

// TestBaseFeeFloorRefusesNewTransactions checks that a transaction whose fee cap
// is below the base fee floor of the next block is refused with an error that
// reaches the sender (not a temporary one the local tracker would swallow), and
// that one at the floor is accepted.
func TestBaseFeeFloorRefusesNewTransactions(t *testing.T) {
	t.Parallel()

	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	pool, _ := setupFloorPool(t, gwei(30))
	key, _ := crypto.GenerateKey()
	testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), gwei(1_000_000_000))

	err := pool.addRemoteSync(dynamicFeeTx(0, 21000, gwei(29), gwei(1), key))
	if !errors.Is(err, txpool.ErrTxGasPriceTooLow) {
		t.Fatalf("fee cap below the floor: have %v, want %v", err, txpool.ErrTxGasPriceTooLow)
	}
	// Legacy transactions are held to the same bound: their fee cap is the gas price.
	if err := pool.addRemoteSync(pricedTransaction(0, 21000, gwei(29), key)); !errors.Is(err, txpool.ErrTxGasPriceTooLow) {
		t.Fatalf("legacy gas price below the floor: have %v, want %v", err, txpool.ErrTxGasPriceTooLow)
	}
	if err := pool.addRemoteSync(dynamicFeeTx(0, 21000, gwei(30), gwei(1), key)); err != nil {
		t.Fatalf("fee cap at the floor refused: %v", err)
	}
}

// TestBaseFeeFloorRaiseDropsStuckTransactions checks that once governance raises
// the floor above a pooled transaction's fee cap, the next reset drops it instead
// of leaving it to hold up its sender forever, moves the sender's later
// transactions to the queue, and leaves the transactions that can still pay.
func TestBaseFeeFloorRaiseDropsStuckTransactions(t *testing.T) {
	t.Parallel()

	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	pool, engine := setupFloorPool(t, gwei(30))

	stuck, _ := crypto.GenerateKey()
	other, _ := crypto.GenerateKey()
	for _, key := range []*ecdsa.PrivateKey{stuck, other} {
		testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), gwei(1_000_000_000))
	}
	var (
		low   = dynamicFeeTx(0, 21000, gwei(60), gwei(2), stuck)  // below the new floor
		later = dynamicFeeTx(1, 21000, gwei(200), gwei(2), stuck) // pays, but waits on nonce 0
		fine  = dynamicFeeTx(0, 21000, gwei(150), gwei(2), other)
	)
	for _, tx := range []*types.Transaction{low, later, fine} {
		if err := pool.addRemoteSync(tx); err != nil {
			t.Fatal(err)
		}
	}
	if pending, queued := pool.Stats(); pending != 3 || queued != 0 {
		t.Fatalf("before the raise: pending %d queued %d, want 3/0", pending, queued)
	}

	engine.floor.Store(gwei(100)) // setBaseFee(100 gwei) took effect
	<-pool.requestReset(nil, nil)

	if pool.Get(low.Hash()) != nil {
		t.Error("transaction below the new floor still pooled")
	}
	if pending, queued := pool.Stats(); pending != 1 || queued != 1 {
		t.Errorf("after the raise: pending %d queued %d, want 1/1 (other's tx pending, the stuck sender's nonce 1 queued)", pending, queued)
	}
	if pool.Get(fine.Hash()) == nil || pool.Get(later.Hash()) == nil {
		t.Error("transaction above the new floor dropped")
	}
	if err := validatePoolInternals(pool); err != nil {
		t.Fatal(err)
	}
	// The sender replaces the dropped nonce at the new price: both run again.
	if err := pool.addRemoteSync(dynamicFeeTx(0, 21000, gwei(120), gwei(2), stuck)); err != nil {
		t.Fatal(err)
	}
	if pending, queued := pool.Stats(); pending != 3 || queued != 0 {
		t.Errorf("after the replacement: pending %d queued %d, want 3/0", pending, queued)
	}
}

// TestNextBaseFeeFloorFallback checks where the pool takes the floor from: the
// engine's reading of the next block's floor when it has one, else the floor
// the head carries in its vanity, and none outside clique or before London.
func TestNextBaseFeeFloorFallback(t *testing.T) {
	t.Parallel()

	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	pool, engine := setupFloorPool(t, nil)

	vanity := make([]byte, 32+65)
	gwei(40).FillBytes(vanity[:16])
	head := &types.Header{Number: big.NewInt(10), Extra: vanity}

	if floor := pool.nextBaseFeeFloor(head); floor == nil || floor.Cmp(gwei(40)) != 0 {
		t.Errorf("engine cannot read: have %v, want the head's vanity floor 40 gwei", floor)
	}
	engine.floor.Store(gwei(50))
	if floor := pool.nextBaseFeeFloor(head); floor == nil || floor.Cmp(gwei(50)) != 0 {
		t.Errorf("engine reads: have %v, want the next block's floor 50 gwei", floor)
	}
	engine.floor.Store(nil)
	if floor := pool.nextBaseFeeFloor(&types.Header{Number: big.NewInt(10), Extra: make([]byte, 32+65)}); floor != nil {
		t.Errorf("no floor anywhere: have %v, want none", floor)
	}

	// Not clique: no floor, whatever the vanity says.
	pool.chainconfig = eip1559Config
	if floor := pool.nextBaseFeeFloor(head); floor != nil {
		t.Errorf("not clique: have %v, want none", floor)
	}
	// Before London.
	pre := cliqueLondonConfig()
	pre.LondonBlock = big.NewInt(100)
	pool.chainconfig = pre
	if floor := pool.nextBaseFeeFloor(head); floor != nil {
		t.Errorf("before London: have %v, want none", floor)
	}
}
