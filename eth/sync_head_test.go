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

package eth

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// TestCheckHead checks the total difficulty a peer announces against the head
// it serves before the syncer targets it: exactly, when the head's parent is
// known, and against the most a chain of that length can weigh otherwise.
func TestCheckHead(t *testing.T) {
	// The fake ethash accepts any seal.
	gspec := &core.Genesis{Config: params.TestChainConfig, Difficulty: big.NewInt(1)}
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), gspec, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), 4, nil)
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	cs := &chainSyncer{handler: &handler{chain: chain}}

	// The block after the local head: its parent is known.
	head := chain.CurrentBlock()
	next := &types.Header{
		ParentHash: head.Hash(),
		Number:     new(big.Int).Add(head.Number, common.Big1),
		GasLimit:   head.GasLimit,
		Time:       head.Time + 10,
		BaseFee:    head.BaseFee,
	}
	next.Difficulty = chain.Engine().CalcDifficulty(chain, next.Time, head)
	exact := new(big.Int).Add(chain.GetTd(head.Hash(), head.Number.Uint64()), next.Difficulty)
	if err := cs.checkHead(next, exact); err != nil {
		t.Errorf("exact td rejected: %v", err)
	}
	if err := cs.checkHead(next, new(big.Int).Add(exact, common.Big1)); err == nil {
		t.Error("td above the parent's plus the head's difficulty accepted")
	}
	// The weight adds up, but the header itself is invalid.
	bad := types.CopyHeader(next)
	bad.Difficulty = new(big.Int).Add(next.Difficulty, common.Big1)
	if err := cs.checkHead(bad, new(big.Int).Add(exact, common.Big1)); err == nil {
		t.Error("invalid head accepted")
	}

	// A head whose parent is unknown: at most 2 per block over genesis.
	far := &types.Header{ParentHash: common.Hash{0x01}, Number: big.NewInt(1000), Difficulty: big.NewInt(2)}
	limit := big.NewInt(1 + 2*1000)
	if err := cs.checkHead(far, limit); err != nil {
		t.Errorf("td at the limit rejected: %v", err)
	}
	if err := cs.checkHead(far, new(big.Int).Add(limit, common.Big1)); err == nil {
		t.Error("td above what 1000 blocks can weigh accepted")
	}
}
