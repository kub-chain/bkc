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
	"errors"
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

	// Only the state of N-1 (the parent) may be read.
	stateOf := func(h *types.Header) string {
		if h.ParentHash == parent.Hash() {
			return "N-1"
		}
		t.Fatalf("parameters read at an unexpected block (parent hash %x)", h.ParentHash)
		return ""
	}
	values := map[string][3]int64{ // elasticity, base fee, denominator
		"N-1": {4, 40 * params.GWei, 16},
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
}

// TestKIP1559ParamsCache checks that a complete read of the KIP-1559 parameters
// is cached by the parent's hash, so block building, the transaction pool and
// RPC share one set of contract calls per block, and that a failed read is not:
// it takes the default for EIP1559Config, is reported as unknown by
// NextBaseFeeFloor, and is retried on the next call.
func TestKIP1559ParamsCache(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var (
		stakeManager = common.HexToAddress("0x5000000000000000000000000000000000000005")
		parent       = &types.Header{Number: big.NewInt(99)}
		failing      = &types.Header{Number: big.NewInt(100)}
		client       = mock.NewMockContractClient(ctrl)
		engine       = New(params.AllCliqueProtocolChanges, rawdb.NewMemoryDatabase(), nil, client)
		chain        = &stubChain{config: params.AllCliqueProtocolChanges}
	)
	for _, h := range []*types.Header{parent, failing} {
		engine.recents.Add(h.Hash(), &Snapshot{Number: h.Number.Uint64(), Hash: h.Hash(), SystemContracts: ctypes.SystemContracts{StakeManager: stakeManager}})
	}
	// parent: every getter succeeds. failing: the base fee read fails every time.
	calls := map[common.Hash]int{}
	read := func(value int64, failBelowParent bool) func(context.Context, *types.Header, common.Address) (*big.Int, error) {
		return func(_ context.Context, h *types.Header, _ common.Address) (*big.Int, error) {
			calls[h.ParentHash]++
			if failBelowParent && h.ParentHash == failing.Hash() {
				return nil, errors.New("state not available")
			}
			return big.NewInt(value), nil
		}
	}
	client.EXPECT().GetActiveElasticityMultiplier(gomock.Any(), gomock.Any(), stakeManager).AnyTimes().DoAndReturn(read(2, false))
	client.EXPECT().GetActiveBaseFee(gomock.Any(), gomock.Any(), stakeManager).AnyTimes().DoAndReturn(read(50*params.GWei, true))
	client.EXPECT().GetActiveBaseFeeChangeDenominator(gomock.Any(), gomock.Any(), stakeManager).AnyTimes().DoAndReturn(read(8, false))

	for i := 0; i < 3; i++ {
		p, err := engine.EIP1559Config(chain, parent)
		if err != nil {
			t.Fatal(err)
		}
		if p.BaseFee.Cmp(big.NewInt(50*params.GWei)) != 0 || p.ElasticityMultiplier != 2 || p.BaseFeeChangeDenominator != 8 {
			t.Fatalf("call %d: have %v/%d/%d, want 50 gwei/2/8", i, p.BaseFee, p.ElasticityMultiplier, p.BaseFeeChangeDenominator)
		}
		p.BaseFee.SetUint64(1) // a caller changing its copy must not change the cache
	}
	if floor, ok := engine.NextBaseFeeFloor(chain, parent); !ok || floor.Cmp(big.NewInt(50*params.GWei)) != 0 {
		t.Fatalf("floor: have %v (ok %v), want 50 gwei", floor, ok)
	}
	if n := calls[parent.Hash()]; n != 3 {
		t.Fatalf("complete read: %d contract calls, want 3 (one per getter, then cached)", n)
	}

	if floor, ok := engine.NextBaseFeeFloor(chain, failing); ok {
		t.Fatalf("floor of a failed read reported as known: %v", floor)
	}
	p, err := engine.EIP1559Config(chain, failing)
	if err != nil {
		t.Fatal(err)
	}
	if p.BaseFee.Uint64() != params.InitialBaseFee {
		t.Fatalf("failed base fee read: have %v, want the default %d", p.BaseFee, params.InitialBaseFee)
	}
	if n := calls[failing.Hash()]; n != 6 {
		t.Fatalf("failed read: %d contract calls, want 6 (not cached, so read again)", n)
	}
}
