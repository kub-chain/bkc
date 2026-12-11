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
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/golang/mock/gomock"
)

func commitSpanTestConfig() *params.ChainConfig {
	return &params.ChainConfig{
		ChainID:         big.NewInt(25925),
		ChaophrayaBlock: big.NewInt(0),
		Clique:          &params.CliqueConfig{Period: 5, Epoch: 30000, Span: 50},
	}
}

func eligibleValidators(powers ...uint64) []*ctypes.Validator {
	vals := make([]*ctypes.Validator, len(powers))
	for i, p := range powers {
		vals[i] = &ctypes.Validator{Address: common.BigToAddress(big.NewInt(int64(0x1000 + i))), VotingPower: p}
	}
	return vals
}

// TestSelectNextValidatorSet checks that a validator-set contract with nothing
// to choose from fails the selection with an error rather than a panic, and
// that the selection itself is unchanged.
func TestSelectNextValidatorSet(t *testing.T) {
	var (
		parent = &types.Header{Number: big.NewInt(175)}
		seed   = &types.Header{Number: big.NewInt(170), Extra: []byte("seed")}
		// The validator-set contract the selection reads from.
		validatorSet = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	)
	newEngine := func(t *testing.T, vals []*ctypes.Validator, err error) *Clique {
		client := mock.NewMockContractClient(gomock.NewController(t))
		client.EXPECT().GetEligibleValidators(validatorSet, parent.Hash(), uint64(175)).Return(vals, err)
		return New(commitSpanTestConfig(), rawdb.NewMemoryDatabase(), nil, client)
	}

	t.Run("unchanged selection", func(t *testing.T) {
		got, err := newEngine(t, eligibleValidators(100, 200, 300, 400, 500), nil).selectNextValidatorSet(validatorSet, parent, seed)
		if err != nil {
			t.Fatal(err)
		}
		var minimal []ctypes.MinimalVal
		for _, v := range got {
			minimal = append(minimal, v.MinimalVal())
		}
		enc, _ := rlp.EncodeToBytes(minimal)
		// Recorded from v2.5.0 before this change: the same seed and list
		// must still give the same span.
		want := common.HexToHash("0x465acd78166b4cf100147ccf1a91c38591d90ed60bb47321c8a2acae158b7042")
		if have := crypto.Keccak256Hash(enc); have != want {
			t.Fatalf("selection changed: have %x, want %x", have, want)
		}
	})
	t.Run("all zero voting power", func(t *testing.T) {
		got, err := newEngine(t, eligibleValidators(0, 0, 0), nil).selectNextValidatorSet(validatorSet, parent, seed)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 50 {
			t.Fatalf("have %d validators, want 50", len(got))
		}
	})
	t.Run("empty list", func(t *testing.T) {
		_, err := newEngine(t, nil, nil).selectNextValidatorSet(validatorSet, parent, seed)
		if !errors.Is(err, errNoEligibleValidators) {
			t.Fatalf("have %v, want %v", err, errNoEligibleValidators)
		}
	})
	t.Run("contract call fails", func(t *testing.T) {
		callErr := errors.New("execution reverted")
		_, err := newEngine(t, nil, callErr).selectNextValidatorSet(validatorSet, parent, seed)
		if !errors.Is(err, callErr) {
			t.Fatalf("have %v, want %v", err, callErr)
		}
	})
}

// TestFinalizeCommitSpanFailure checks that a span commitment block whose
// validator set cannot be chosen is rejected with errInvalidSpan, not a panic.
func TestFinalizeCommitSpanFailure(t *testing.T) {
	var (
		config = commitSpanTestConfig()
		// Blocks 170..175: the seed block (170) and its descendants up to the parent.
		ancestors = buildBranch(&types.Header{Number: big.NewInt(169)}, 6, 0)
		parent    = ancestors[len(ancestors)-1]
		// 176 % 50 == 26: the span commitment block.
		header = &types.Header{
			Number:     big.NewInt(176),
			ParentHash: parent.Hash(),
			Time:       1880,
			Difficulty: new(big.Int).Set(diffInTurn),
		}
		callErr = errors.New("execution reverted")
	)
	tests := []struct {
		name    string
		chain   []*types.Header
		vals    []*ctypes.Validator
		callErr error
		want    error
	}{
		{name: "no eligible validators", chain: ancestors, want: errNoEligibleValidators},
		{name: "eligible validators call fails", chain: ancestors, callErr: callErr, want: callErr},
		{name: "seed ancestor missing", chain: ancestors[1:], want: consensus.ErrUnknownAncestor},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mock.NewMockContractClient(ctrl)
			client.EXPECT().GetEligibleValidators(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.vals, tt.callErr).AnyTimes()

			// No eth API: the seed is found by walking the chain, not by an RPC lookup.
			engine := New(config, rawdb.NewMemoryDatabase(), nil, client)
			engine.recents.Add(parent.Hash(), &Snapshot{Number: 175, Hash: parent.Hash()})

			statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			chain := newHeaderChain(config, tt.chain...)
			err := engine.Finalize(chain, header, statedb, &types.Body{}, new(types.Receipts), new(uint64))
			if !errors.Is(err, errInvalidSpan) {
				t.Fatalf("have %v, want %v", err, errInvalidSpan)
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("have %v, want %v", err, tt.want)
			}
		})
	}
}
