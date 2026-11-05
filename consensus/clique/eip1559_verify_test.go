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
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
)

// encodeVanity pins the vanity layout independently of the engine's encoder.
func encodeVanity(floor *big.Int, elasticity, denominator uint64) []byte {
	vanity := make([]byte, extraVanity)
	floor.FillBytes(vanity[0:16])
	binary.BigEndian.PutUint64(vanity[16:24], elasticity)
	binary.BigEndian.PutUint64(vanity[24:32], denominator)
	return vanity
}

// childOf matches a header whose parent is the given hash: the getters read the
// state at their header's parent.
type childOf struct{ parent common.Hash }

func (m childOf) Matches(x any) bool {
	h, ok := x.(*types.Header)
	return ok && h.ParentHash == m.parent
}

func (m childOf) String() string { return "is a child of " + m.parent.Hex() }

// TestVerifyEIP1559Params checks that a London header is accepted only when the
// KIP-1559 parameters in its vanity are the ones StakeManager has at its parent,
// and that a parameter the contract does not provide is expected at its default,
// as Prepare writes it.
func TestVerifyEIP1559Params(t *testing.T) {
	var (
		stakeManager = common.HexToAddress("0x5000000000000000000000000000000000000005")
		config       = &params.ChainConfig{
			ChainID:         big.NewInt(25925),
			ChaophrayaBlock: big.NewInt(0),
			LondonBlock:     big.NewInt(0),
			Clique:          &params.CliqueConfig{Period: 3, Epoch: 200, Span: 200},
		}
		parent = &types.Header{Number: big.NewInt(99)}
		chain  = &parentChain{stubChain: stubChain{config: config}, parent: parent}

		floor       = big.NewInt(25_000_000_000)
		elasticity  = uint64(1250)
		denominator = uint64(16)
	)
	// newEngine returns an engine whose contract client reports the given
	// parameters at parent, or fails the reads when they are nil (a StakeManager
	// without the KIP-1559 getters).
	newEngine := func(t *testing.T, floor *big.Int, elasticity, denominator *big.Int) *Clique {
		client := mock.NewMockContractClient(gomock.NewController(t))
		get := func(v *big.Int) (*big.Int, error) {
			if v == nil {
				return nil, errors.New("execution reverted")
			}
			return v, nil
		}
		matchNext := childOf{parent.Hash()}
		f, ferr := get(floor)
		e, eerr := get(elasticity)
		d, derr := get(denominator)
		client.EXPECT().GetActiveBaseFee(gomock.Any(), matchNext, stakeManager).Return(f, ferr).AnyTimes()
		client.EXPECT().GetActiveElasticityMultiplier(gomock.Any(), matchNext, stakeManager).Return(e, eerr).AnyTimes()
		client.EXPECT().GetActiveBaseFeeChangeDenominator(gomock.Any(), matchNext, stakeManager).Return(d, derr).AnyTimes()
		engine := New(config, rawdb.NewMemoryDatabase(), nil, client)
		engine.recents.Add(parent.Hash(), &Snapshot{Number: 99, Hash: parent.Hash(), SystemContracts: ctypes.SystemContracts{StakeManager: stakeManager}})
		return engine
	}
	header := func(vanity []byte) *types.Header {
		return &types.Header{
			Number:     big.NewInt(100),
			ParentHash: parent.Hash(),
			Extra:      append(append([]byte(nil), vanity...), make([]byte, extraSeal)...),
		}
	}
	honest := encodeVanity(floor, elasticity, denominator)

	engine := newEngine(t, floor, new(big.Int).SetUint64(elasticity), new(big.Int).SetUint64(denominator))
	if err := engine.verifyEIP1559Vanity(chain, header(honest)); err != nil {
		t.Fatalf("honest header rejected: %v", err)
	}
	// What Prepare writes is what the check accepts.
	if got, err := engine.eip1559Vanity(chain, parent); err != nil || string(got) != string(honest) {
		t.Fatalf("prepare vanity: have %x (%v), want %x", got, err, honest)
	}
	tampered := map[string][]byte{
		"floor":       encodeVanity(new(big.Int).Mul(floor, big.NewInt(100)), elasticity, denominator),
		"elasticity":  encodeVanity(floor, 2000, denominator),
		"denominator": encodeVanity(floor, elasticity, 1),
		// Zeros read as the defaults in header verification.
		"zero": make([]byte, extraVanity),
	}
	for name, vanity := range tampered {
		if err := engine.verifyEIP1559Vanity(chain, header(vanity)); !errors.Is(err, errMismatchingEIP1559Params) {
			t.Errorf("%s tampered: have %v, want %v", name, err, errMismatchingEIP1559Params)
		}
	}

	// A StakeManager without the getters: the defaults are expected.
	engine = newEngine(t, nil, nil, nil)
	def := eip1559.DefaultEIP1559Config()
	if err := engine.verifyEIP1559Vanity(chain, header(encodeVanity(def.BaseFee, def.ElasticityMultiplier, def.BaseFeeChangeDenominator))); err != nil {
		t.Errorf("defaults rejected without getters: %v", err)
	}
	if err := engine.verifyEIP1559Vanity(chain, header(honest)); !errors.Is(err, errMismatchingEIP1559Params) {
		t.Errorf("non-defaults accepted without getters: have %v, want %v", err, errMismatchingEIP1559Params)
	}
}

// TestVerifyEIP1559ParamsPreLondon checks that a header before London is passed
// without reading the contract.
func TestVerifyEIP1559ParamsPreLondon(t *testing.T) {
	config := &params.ChainConfig{
		ChainID:         big.NewInt(25925),
		ChaophrayaBlock: big.NewInt(0),
		LondonBlock:     big.NewInt(1000),
		Clique:          &params.CliqueConfig{Period: 3, Epoch: 200, Span: 200},
	}
	client := mock.NewMockContractClient(gomock.NewController(t)) // no expectations
	engine := New(config, rawdb.NewMemoryDatabase(), nil, client)
	parent := &types.Header{Number: big.NewInt(99)}
	chain := &parentChain{stubChain: stubChain{config: config}, parent: parent}
	h := &types.Header{Number: big.NewInt(100), ParentHash: parent.Hash(), Extra: make([]byte, extraVanity+extraSeal)}
	if err := engine.verifyEIP1559Vanity(chain, h); err != nil {
		t.Fatalf("pre-London header: have %v, want nil", err)
	}
}

// TestVerifyHeaderState checks that both state-derived parts of a span-boundary
// London header are checked: the KIP-1559 vanity and the span body. A header
// with an honest span body and a forged base fee floor is rejected.
func TestVerifyHeaderState(t *testing.T) {
	f := newSpanExtraFixture(true)
	f.config.LondonBlock = big.NewInt(0)
	parent := &types.Header{Number: big.NewInt(198)} // the fixture header's parent
	chain := &parentChain{stubChain: stubChain{config: f.config}, parent: parent}

	var (
		floor       = big.NewInt(25_000_000_000)
		elasticity  = uint64(1250)
		denominator = uint64(16)
	)
	client := mock.NewMockContractClient(gomock.NewController(t))
	next := childOf{parent.Hash()}
	client.EXPECT().GetActiveBaseFee(gomock.Any(), next, f.contracts.StakeManager).Return(floor, nil).AnyTimes()
	client.EXPECT().GetActiveElasticityMultiplier(gomock.Any(), next, f.contracts.StakeManager).Return(new(big.Int).SetUint64(elasticity), nil).AnyTimes()
	client.EXPECT().GetActiveBaseFeeChangeDenominator(gomock.Any(), next, f.contracts.StakeManager).Return(new(big.Int).SetUint64(denominator), nil).AnyTimes()
	engine := New(f.config, rawdb.NewMemoryDatabase(), nil, client)
	engine.recents.Add(parent.Hash(), &Snapshot{Number: 198, Hash: parent.Hash(), SystemContracts: *f.contracts})

	withVanity := func(vanity []byte) *types.Header {
		h := types.CopyHeader(f.header)
		h.Extra = append(append([]byte(nil), vanity...), f.header.Extra[extraVanity:]...)
		return h
	}
	f.expectRead(client, f.validators, f.contracts, nil)
	if err := engine.VerifyHeaderState(chain, withVanity(encodeVanity(floor, elasticity, denominator))); err != nil {
		t.Fatalf("honest header rejected: %v", err)
	}
	// The vanity is checked first; the span body is honest, so no span read.
	forged := encodeVanity(big.NewInt(1), elasticity, denominator)
	if err := engine.VerifyHeaderState(chain, withVanity(forged)); !errors.Is(err, errMismatchingEIP1559Params) {
		t.Errorf("forged floor on span boundary: have %v, want %v", err, errMismatchingEIP1559Params)
	}
	// An honest vanity does not cover a forged span body.
	h := withVanity(encodeVanity(floor, elasticity, denominator))
	h.Extra[extraVanity] ^= 0x01
	f.expectRead(client, f.validators, f.contracts, nil)
	if err := engine.VerifyHeaderState(chain, h); !errors.Is(err, errMismatchingSpanValidators) {
		t.Errorf("forged span body: have %v, want %v", err, errMismatchingSpanValidators)
	}
}
