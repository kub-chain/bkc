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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
)

// spanExtraFixture is a span-boundary header (the block before a span-first
// block) and the validator set the contract reports at its parent.
type spanExtraFixture struct {
	config     *params.ChainConfig
	header     *types.Header
	validators []*ctypes.Validator
	contracts  *ctypes.SystemContracts
	payload    []byte // validators || 3 contract addresses, as Prepare writes them
}

func newSpanExtraFixture(basel bool) spanExtraFixture {
	config := &params.ChainConfig{
		ChainID:         big.NewInt(25925),
		ChaophrayaBlock: big.NewInt(0),
		Clique: &params.CliqueConfig{
			Period: 3, Epoch: 200, Span: 200,
			ValidatorContract: common.HexToAddress("0xAAC091f2F916ba0e6a0CAFcD36206147823Bc71E"),
		},
	}
	superNode := common.HexToAddress("0x7000000000000000000000000000000000000007")
	if basel {
		config.BaselBlock = &params.BaselConfig{Block: big.NewInt(0), Period: 2, SuperNode: superNode}
	}
	validators := []*ctypes.Validator{
		{Address: common.HexToAddress("0x1000000000000000000000000000000000000001"), VotingPower: 100},
		{Address: common.HexToAddress("0x2000000000000000000000000000000000000002"), VotingPower: 0x0102},
	}
	contracts := &ctypes.SystemContracts{
		StakeManager: common.HexToAddress("0x5000000000000000000000000000000000000005"),
		SlashManager: common.HexToAddress("0x6000000000000000000000000000000000000006"),
		OfficialNode: common.HexToAddress("0x8000000000000000000000000000000000000008"),
		SuperNode:    superNode,
	}
	// Pin the wire layout independently of the engine's own encoder: 20-byte
	// address, 20-byte big-endian power, then stake manager, slash manager and
	// the official node (super node from Basel).
	var payload []byte
	for _, v := range validators {
		payload = append(payload, v.Address.Bytes()...)
		power := make([]byte, 20)
		new(big.Int).SetUint64(v.VotingPower).FillBytes(power)
		payload = append(payload, power...)
	}
	payload = append(payload, contracts.StakeManager.Bytes()...)
	payload = append(payload, contracts.SlashManager.Bytes()...)
	if basel {
		payload = append(payload, contracts.SuperNode.Bytes()...)
	} else {
		payload = append(payload, contracts.OfficialNode.Bytes()...)
	}
	parent := &types.Header{Number: big.NewInt(198)}
	header := &types.Header{Number: big.NewInt(199), ParentHash: parent.Hash()}
	header.Extra = append(append(make([]byte, extraVanity), payload...), make([]byte, extraSeal)...)
	return spanExtraFixture{config: config, header: header, validators: validators, contracts: contracts, payload: payload}
}

// expectRead makes the contract client answer the validator-set read for the
// fixture's header at its parent, through the getter the fork selects.
func (f spanExtraFixture) expectRead(client *mock.MockContractClient, vals []*ctypes.Validator, sc *ctypes.SystemContracts, err error) *gomock.Call {
	next := new(big.Int).Add(f.header.Number, common.Big1)
	client.EXPECT().SetBKCValidatorAddress(f.config.Clique.ValidatorContract)
	if f.config.BaselBlock != nil {
		return client.EXPECT().GetCurrentValidatorsWithSuperNode(f.header.ParentHash, next).Return(vals, sc, err)
	}
	return client.EXPECT().GetCurrentValidators(f.header.ParentHash, next).Return(vals, sc, err)
}

// TestVerifySpanExtra checks that a span-boundary header is accepted only when
// the validator set and contract addresses it carries are the ones the
// validator-set contract holds at its parent, before and after Basel.
func TestVerifySpanExtra(t *testing.T) {
	for _, basel := range []bool{false, true} {
		ctrl := gomock.NewController(t)
		f := newSpanExtraFixture(basel)
		client := mock.NewMockContractClient(ctrl)
		engine := New(f.config, rawdb.NewMemoryDatabase(), nil, client)
		chain := &stubChain{config: f.config}

		f.expectRead(client, f.validators, f.contracts, nil)
		if err := engine.verifySpanExtra(chain, f.header); err != nil {
			t.Fatalf("basel=%v: honest span header rejected: %v", basel, err)
		}

		// A validator's power, a validator's address and a contract address
		// each have to match; so does the list length.
		tampered := map[string]func(extra []byte) []byte{
			"power": func(extra []byte) []byte {
				extra[extraVanity+validatorBytesLength-1] ^= 0x01
				return extra
			},
			"validator address": func(extra []byte) []byte {
				extra[extraVanity+validatorBytesLength] ^= 0x01
				return extra
			},
			"slash manager": func(extra []byte) []byte {
				extra[len(extra)-extraSeal-common.AddressLength-1] ^= 0x01
				return extra
			},
			"last slot": func(extra []byte) []byte {
				extra[len(extra)-extraSeal-1] ^= 0x01
				return extra
			},
			"one validator dropped": func(extra []byte) []byte {
				return append(extra[:extraVanity], extra[extraVanity+validatorBytesLength:]...)
			},
		}
		for name, mutate := range tampered {
			h := types.CopyHeader(f.header)
			h.Extra = mutate(append([]byte(nil), f.header.Extra...))
			f.expectRead(client, f.validators, f.contracts, nil)
			if err := engine.verifySpanExtra(chain, h); !errors.Is(err, errMismatchingSpanValidators) {
				t.Errorf("basel=%v: %s tampered: have %v, want %v", basel, name, err, errMismatchingSpanValidators)
			}
		}

		// A set the contract reports differently from the header is rejected too
		// (the header is an honest encoding of a stale or forged set).
		other := []*ctypes.Validator{{Address: f.validators[0].Address, VotingPower: f.validators[0].VotingPower}}
		f.expectRead(client, other, f.contracts, nil)
		if err := engine.verifySpanExtra(chain, f.header); !errors.Is(err, errMismatchingSpanValidators) {
			t.Errorf("basel=%v: contract set differs: have %v, want %v", basel, err, errMismatchingSpanValidators)
		}

		// A read that fails is an error, never a pass.
		f.expectRead(client, nil, nil, errors.New("missing trie node"))
		if err := engine.verifySpanExtra(chain, f.header); err == nil || errors.Is(err, errMismatchingSpanValidators) {
			t.Errorf("basel=%v: unreadable contract: have %v, want a read error", basel, err)
		}

		// Too short to hold a vanity and a seal.
		short := types.CopyHeader(f.header)
		short.Extra = short.Extra[:extraVanity+extraSeal-1]
		if err := engine.verifySpanExtra(chain, short); !errors.Is(err, errMissingSignature) {
			t.Errorf("basel=%v: short extra: have %v, want %v", basel, err, errMissingSignature)
		}
		ctrl.Finish()
	}
}

// TestVerifySpanExtraOffBoundary checks that headers that do not carry a
// validator set are passed without touching the contract: a mid-span block and
// the span-first block itself.
func TestVerifySpanExtraOffBoundary(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	f := newSpanExtraFixture(false)
	client := mock.NewMockContractClient(ctrl) // no expectations: any read fails the test
	engine := New(f.config, rawdb.NewMemoryDatabase(), nil, client)
	chain := &stubChain{config: f.config}

	for _, number := range []int64{100, 200, 201} {
		h := &types.Header{Number: big.NewInt(number), Extra: make([]byte, extraVanity+extraSeal)}
		if err := engine.verifySpanExtra(chain, h); err != nil {
			t.Errorf("block %d: have %v, want nil", number, err)
		}
	}
}

// TestPrepareSpanExtraRoundTrip checks that the bytes Prepare writes into a
// span-boundary header are the ones verifySpanExtra accepts, so a block the
// engine builds is a block the engine imports.
func TestPrepareSpanExtraRoundTrip(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	f := newSpanExtraFixture(true)
	client := mock.NewMockContractClient(ctrl)
	engine := New(f.config, rawdb.NewMemoryDatabase(), nil, client)

	f.expectRead(client, f.validators, f.contracts, nil)
	got, err := engine.spanExtra(f.header)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(f.payload) {
		t.Fatalf("span extra: have %x, want %x", got, f.payload)
	}
}

// TestVerifyHeaderShortSpanExtra checks that a span-boundary header whose body
// is shorter than the contract addresses is rejected at header verification.
// Before the fix a 20-byte body passed, because the negative length satisfied
// the modulo check: -40 % 40 == 0 in Go.
func TestVerifyHeaderShortSpanExtra(t *testing.T) {
	f := newSpanExtraFixture(false)
	engine := New(f.config, rawdb.NewMemoryDatabase(), nil, nil)
	chain := &stubChain{config: f.config}

	header := func(body int) *types.Header {
		return &types.Header{
			Number:     new(big.Int).Set(f.header.Number),
			Difficulty: new(big.Int),
			Extra:      make([]byte, extraVanity+body+extraSeal),
			Time:       uint64(time.Now().Unix()),
		}
	}
	for _, body := range []int{0, 20, 40} {
		if err := engine.verifyHeader(chain, header(body), nil); !errors.Is(err, errInvalidCheckpointSigners) {
			t.Errorf("body %d bytes: have %v, want %v", body, err, errInvalidCheckpointSigners)
		}
	}
	// A body of just the contract addresses passes the length check.
	if err := engine.verifyHeader(chain, header(contractBytesLength), nil); errors.Is(err, errInvalidCheckpointSigners) {
		t.Errorf("contracts-only body rejected by length check: %v", err)
	}
}
