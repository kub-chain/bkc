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
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
)

// TestEIP1559ConfigReadsParentState checks that the miner reads the on-chain
// EIP-1559 parameters for block N at the state of block N-1, so a value whose
// activation block is N-1 already prices block N. The contract getters read the
// state at the given header's parent; the stand-in header for N must point at
// the parent block, not at the grandparent.
func TestEIP1559ConfigReadsParentState(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var (
		stakeManager = common.HexToAddress("0x5000000000000000000000000000000000000005")
		grandparent  = &types.Header{Number: big.NewInt(98)}
		parent       = &types.Header{Number: big.NewInt(99), ParentHash: grandparent.Hash()}
		client       = mock.NewMockContractClient(ctrl)
		engine       = New(params.AllCliqueProtocolChanges, rawdb.NewMemoryDatabase(), nil, client)
	)
	engine.recents.Add(parent.Hash(), &Snapshot{Number: 99, Hash: parent.Hash(), SystemContracts: ctypes.SystemContracts{StakeManager: stakeManager}})

	// Values at the state of N-1 (the parent) and of N-2 (the grandparent).
	stateOf := func(h *types.Header) string {
		switch h.ParentHash {
		case parent.Hash():
			return "N-1"
		case grandparent.Hash():
			return "N-2"
		}
		t.Fatalf("parameters read at an unexpected block (parent hash %x)", h.ParentHash)
		return ""
	}
	values := map[string][3]int64{ // elasticity, base fee, denominator
		"N-1": {4, 40 * params.GWei, 16},
		"N-2": {2, 25 * params.GWei, 8},
	}
	client.EXPECT().GetActiveElasticityMultiplier(gomock.Any(), gomock.Any(), stakeManager).AnyTimes().
		DoAndReturn(func(_ context.Context, h *types.Header, _ common.Address) (*big.Int, error) {
			return big.NewInt(values[stateOf(h)][0]), nil
		})
	client.EXPECT().GetActiveBaseFee(gomock.Any(), gomock.Any(), stakeManager).
		DoAndReturn(func(_ context.Context, h *types.Header, _ common.Address) (*big.Int, error) {
			return big.NewInt(values[stateOf(h)][1]), nil
		})
	client.EXPECT().GetActiveBaseFeeChangeDenominator(gomock.Any(), gomock.Any(), stakeManager).
		DoAndReturn(func(_ context.Context, h *types.Header, _ common.Address) (*big.Int, error) {
			return big.NewInt(values[stateOf(h)][2]), nil
		})

	p, err := engine.EIP1559Config(&stubChain{config: params.AllCliqueProtocolChanges}, parent)
	if err != nil {
		t.Fatal(err)
	}
	if want := big.NewInt(40 * params.GWei); p.BaseFee.Cmp(want) != 0 {
		t.Errorf("base fee: have %v, want %v (state of N-1)", p.BaseFee, want)
	}
	if p.ElasticityMultiplier != 4 {
		t.Errorf("elasticity: have %d, want 4 (state of N-1)", p.ElasticityMultiplier)
	}
	if p.BaseFeeChangeDenominator != 16 {
		t.Errorf("denominator: have %d, want 16 (state of N-1)", p.BaseFeeChangeDenominator)
	}
	// The previous elasticity is the one the parent itself was built with.
	if p.PreviousElasticityMultiplier != 2 {
		t.Errorf("previous elasticity: have %d, want 2 (state of N-2)", p.PreviousElasticityMultiplier)
	}
}
