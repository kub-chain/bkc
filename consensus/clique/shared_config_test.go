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

package clique

import (
	"encoding/binary"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// headerChain is a ChainHeaderReader serving a fixed set of headers.
type headerChain struct {
	config  *params.ChainConfig
	headers map[common.Hash]*types.Header
}

func newHeaderChain(config *params.ChainConfig, headers ...*types.Header) *headerChain {
	c := &headerChain{config: config, headers: make(map[common.Hash]*types.Header)}
	for _, h := range headers {
		c.headers[h.Hash()] = h
	}
	return c
}

func (c *headerChain) Config() *params.ChainConfig                     { return c.config }
func (c *headerChain) CurrentHeader() *types.Header                    { return nil }
func (c *headerChain) GetHeader(h common.Hash, _ uint64) *types.Header { return c.headers[h] }
func (c *headerChain) GetHeaderByNumber(uint64) *types.Header          { return nil }
func (c *headerChain) GetHeaderByHash(h common.Hash) *types.Header     { return c.headers[h] }
func (c *headerChain) GetTd(common.Hash, uint64) *big.Int              { return nil }

func gwei(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }

// kip1559Header returns an unsigned London clique header carrying floor in its
// vanity, with elasticity 2000 (2) and denominator 100, using exactly its gas target,
// so its child keeps its base fee.
func kip1559Header(number uint64, parent common.Hash, floor *big.Int) *types.Header {
	extra := make([]byte, extraVanity+extraSeal)
	floor.FillBytes(extra[0:16])
	binary.BigEndian.PutUint64(extra[16:24], 2000)
	binary.BigEndian.PutUint64(extra[24:32], 100)
	return &types.Header{
		ParentHash: parent,
		UncleHash:  uncleHash,
		Number:     new(big.Int).SetUint64(number),
		Time:       1_000_000 + 3*number,
		Difficulty: new(big.Int).Set(diffNoTurn),
		GasLimit:   20_000_000,
		GasUsed:    10_000_000,
		BaseFee:    new(big.Int).Set(floor),
		Extra:      extra,
	}
}

// sharedConfigRig is a clique engine over a chain whose head is priced with a
// 50 gwei floor, and an unsigned side header at a lower height carrying a
// 1 gwei floor, the kind of header any peer can send.
type sharedConfigRig struct {
	config *params.ChainConfig // shared by verify, the miner, the txpool and RPC
	engine *Clique
	chain  *headerChain
	head   *types.Header
	side   *types.Header
}

func newSharedConfigRig(t *testing.T) *sharedConfigRig {
	config := *params.AllCliqueProtocolChanges
	config.Clique = &params.CliqueConfig{Period: 3, Epoch: 30000}

	headParent := kip1559Header(98, common.Hash{0x01}, gwei(50))
	head := kip1559Header(99, headParent.Hash(), gwei(50))
	sideParent := kip1559Header(50, common.Hash{0x02}, gwei(1))
	side := kip1559Header(51, sideParent.Hash(), gwei(1))

	engine := New(&config, rawdb.NewMemoryDatabase(), nil, nil)
	for _, h := range []*types.Header{headParent, sideParent} {
		engine.recents.Add(h.Hash(), &Snapshot{config: &config, Number: h.Number.Uint64(), Hash: h.Hash(), Signers: map[common.Address]struct{}{}})
	}
	rig := &sharedConfigRig{
		config: &config,
		engine: engine,
		chain:  newHeaderChain(&config, headParent, head, sideParent, side),
		head:   head,
		side:   side,
	}
	// Import the head: from here on the node prices block 100 off it.
	rig.engine.VerifyHeader(rig.chain, head)
	return rig
}

// TestRejectedHeaderChangesSharedConfig checks that verifying a header leaves
// the chain config alone. Clique verifies the KIP-1559 fields before the seal,
// so a header that is then rejected for having no valid signature still gets
// its vanity parameters as far as the config. That config is the one the
// txpool (legacypool runReorg) and RPC (eth_feeHistory, eth_gasPrice) price the
// next block with, and the one the miner falls back on.
func TestRejectedHeaderChangesSharedConfig(t *testing.T) {
	rig := newSharedConfigRig(t)

	// Block 100 follows the head: its parent used its target exactly, so it
	// keeps the head's 50 gwei.
	want := gwei(50)
	if have := eip1559.CalcBaseFee(rig.config, rig.head); have.Cmp(want) != 0 {
		t.Fatalf("next base fee before the side header: have %v, want %v", have, want)
	}

	// A peer sends an unsigned side header carrying a 1 gwei floor.
	if err := rig.engine.VerifyHeader(rig.chain, rig.side); err == nil {
		t.Fatal("unsigned side header was accepted")
	} else {
		t.Logf("side header rejected: %v", err)
	}

	if rig.config.BaseFee != nil && rig.config.BaseFee.Cmp(want) != 0 {
		t.Errorf("rejected header changed the shared chain config: BaseFee is %v gwei", new(big.Int).Div(rig.config.BaseFee, big.NewInt(params.GWei)))
	}
	if have := eip1559.CalcBaseFee(rig.config, rig.head); have.Cmp(want) != 0 {
		t.Errorf("next base fee after the head (txpool, RPC): have %v gwei, want %v gwei", new(big.Int).Div(have, big.NewInt(params.GWei)), new(big.Int).Div(want, big.NewInt(params.GWei)))
	}
}

// TestVerifyHeaderConfigRace verifies headers while the next base fee is priced
// off the same chain config, the way the import path runs alongside the txpool,
// the miner and RPC. Run it with -race: any write verify makes to the config is
// an unsynchronised write to state the other goroutines read.
func TestVerifyHeaderConfigRace(t *testing.T) {
	rig := newSharedConfigRig(t)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			rig.engine.VerifyHeader(rig.chain, rig.side)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			eip1559.CalcBaseFee(rig.config, rig.head)
		}
	}()
	wg.Wait()
}
