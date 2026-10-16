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

package miner

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// newSharedConfigMiner returns a clique miner over a fresh chain, and the chain
// config shared by the chain, the engine, the txpool and the miner, holding the
// KIP-1559 parameters verify left there when the head was imported.
func newSharedConfigMiner(t *testing.T) (*Miner, *testWorkerBackend, *params.ChainConfig) {
	config := new(params.ChainConfig)
	*config = *cliqueChainConfig
	db := rawdb.NewMemoryDatabase()
	engine := clique.New(config, db, nil, nil)
	w, b := newTestWorker(t, config, engine, db, 0)

	shared := b.chain.Config()
	shared.BaseFee = new(big.Int).Mul(big.NewInt(50), big.NewInt(params.GWei))
	shared.ElasticityMultiplier = 2
	shared.BaseFeeChangeDenominator = 100
	return w, b, shared
}

func pendingParams(b *testWorkerBackend) *generateParams {
	return &generateParams{
		timestamp:   uint64(time.Now().Unix()),
		parentHash:  b.chain.CurrentBlock().Hash(),
		coinbase:    testBankAddress,
		withdrawals: []*types.Withdrawal{},
	}
}

// TestPrepareWorkChangesSharedConfig checks that building a block leaves the
// chain config alone. The miner reads the KIP-1559 parameters of the block it
// builds from the engine; the config it would write them to is the chain's own,
// which the txpool and RPC price the next block with and verify writes to.
func TestPrepareWorkChangesSharedConfig(t *testing.T) {
	w, b, shared := newSharedConfigMiner(t)
	if w.chainConfig != shared {
		t.Fatal("miner does not share the chain's config")
	}
	before := *shared
	before.BaseFee = new(big.Int).Set(shared.BaseFee)

	if _, err := w.prepareWork(context.Background(), pendingParams(b), false); err != nil {
		t.Fatalf("prepareWork: %v", err)
	}
	if shared.BaseFee.Cmp(before.BaseFee) != 0 {
		t.Errorf("prepareWork changed the shared chain config: BaseFee %v -> %v", before.BaseFee, shared.BaseFee)
	}
	if shared.ElasticityMultiplier != before.ElasticityMultiplier {
		t.Errorf("prepareWork changed the shared chain config: ElasticityMultiplier %d -> %d", before.ElasticityMultiplier, shared.ElasticityMultiplier)
	}
	if shared.BaseFeeChangeDenominator != before.BaseFeeChangeDenominator {
		t.Errorf("prepareWork changed the shared chain config: BaseFeeChangeDenominator %d -> %d", before.BaseFeeChangeDenominator, shared.BaseFeeChangeDenominator)
	}
}

// TestPrepareWorkConfigRace builds blocks while the next base fee is priced off
// the chain config, the way the txpool (legacypool runReorg) and RPC do while
// the miner works. Run it with -race: any write the miner makes to the config
// is an unsynchronised write to state the other goroutines read.
func TestPrepareWorkConfigRace(t *testing.T) {
	w, b, shared := newSharedConfigMiner(t)
	head := b.chain.CurrentBlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			w.prepareWork(context.Background(), pendingParams(b), false)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			eip1559.CalcBaseFee(shared, head)
		}
	}()
	wg.Wait()
}
