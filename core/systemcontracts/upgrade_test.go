// Copyright 2024 The go-ethereum Authors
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

package systemcontracts

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
)

// TestApplyUpgradeNonce checks which accounts applyUpgrade is allowed to write a
// nonce to.
//
// A contract the fork creates has to end up with the genesis nonce of 1, because
// a chain that starts with the fork already active installs it that way and the
// two must agree on the state root. A contract upgraded in place must keep the
// nonce it has already reached: rewinding it would let a later CREATE from that
// account recompute an address that already holds code, which reverts with
// ErrContractAddressCollision from then on.
func TestApplyUpgradeNonce(t *testing.T) {
	var (
		fresh     = common.HexToAddress("0x1000000000000000000000000000000000000001")
		inPlace   = common.HexToAddress("0x1000000000000000000000000000000000000002")
		untouched = common.HexToAddress("0x1000000000000000000000000000000000000003")
		newCode   = []byte{0x60, 0x04, 0x60, 0x00}
	)
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatalf("failed to create state: %v", err)
	}
	// An account that has already deployed contracts of its own, the shape a live
	// StakeManager has.
	statedb.SetCode(inPlace, []byte{0x01, 0x02}, tracing.CodeChangeUnspecified)
	statedb.SetNonce(inPlace, 7, tracing.NonceChangeUnspecified)

	upgrade := &Upgrade{
		UpgradeName: "test",
		Configs: []UpgradeConfig{
			{Reason: "created by the fork", ContractAddr: fresh, Code: newCode},
			{Reason: "upgraded in place", ContractAddr: inPlace, Code: newCode},
		},
	}
	applyUpgrade(upgrade, big.NewInt(1), 0, statedb, UpgradeContext{})

	for _, tt := range []struct {
		name string
		addr common.Address
		want uint64
	}{
		{"contract created by the fork gets the genesis nonce", fresh, 1},
		{"contract upgraded in place keeps its nonce", inPlace, 7},
		{"untouched account is left alone", untouched, 0},
	} {
		if have := statedb.GetNonce(tt.addr); have != tt.want {
			t.Errorf("%s: nonce have %d want %d", tt.name, have, tt.want)
		}
	}
	// Both configured contracts must carry the new code regardless of the nonce.
	for _, addr := range []common.Address{fresh, inPlace} {
		if have := statedb.GetCode(addr); string(have) != string(newCode) {
			t.Errorf("%x: code have %x want %x", addr, have, newCode)
		}
	}
}

// TestApplyUpgradeSkipsZeroAddress checks that a config whose address could not
// be resolved installs nothing, rather than writing the bytecode to the zero
// address.
func TestApplyUpgradeSkipsZeroAddress(t *testing.T) {
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatalf("failed to create state: %v", err)
	}
	upgrade := &Upgrade{
		UpgradeName: "test",
		Configs: []UpgradeConfig{{
			Reason: "address could not be resolved",
			AddrFn: func(UpgradeContext) common.Address { return common.Address{} },
			Code:   []byte{0x60, 0x04},
		}},
	}
	applyUpgrade(upgrade, big.NewInt(1), 0, statedb, UpgradeContext{})

	if code := statedb.GetCode(common.Address{}); len(code) != 0 {
		t.Errorf("wrote %x to the zero address", code)
	}
	if nonce := statedb.GetNonce(common.Address{}); nonce != 0 {
		t.Errorf("zero address nonce have %d want 0", nonce)
	}
}
