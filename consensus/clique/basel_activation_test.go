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
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// baselFixture is a chain whose Basel block is 160, and the snapshot at it.
func baselFixture() (*params.ChainConfig, *Snapshot) {
	superNode := common.HexToAddress("0x7000000000000000000000000000000000000007")
	config := &params.ChainConfig{
		ChainID:         big.NewInt(25925),
		ChaophrayaBlock: big.NewInt(0),
		BaselBlock:      &params.BaselConfig{Block: big.NewInt(160), Period: 3, SuperNode: superNode},
		Clique:          &params.CliqueConfig{Period: 3, Epoch: 200, Span: 50},
	}
	snap := &Snapshot{
		config:     config,
		Number:     160,
		Validators: []common.Address{common.HexToAddress("0x1000000000000000000000000000000000000001")},
		Signers:    map[common.Address]struct{}{common.HexToAddress("0x1000000000000000000000000000000000000001"): {}},
		SystemContracts: ctypes.SystemContracts{
			StakeManager: common.HexToAddress("0x5000000000000000000000000000000000000005"),
			SlashManager: common.HexToAddress("0x6000000000000000000000000000000000000006"),
			OfficialNode: common.HexToAddress("0x8000000000000000000000000000000000000008"),
		},
	}
	return config, snap
}

// TestVerifyBaselActivationExtra checks that the block after Basel is rejected
// unless it carries exactly the contract addresses of its parent's snapshot with
// the super node Basel registered: a short body used to panic in snapshot apply,
// and the super node it named became the snapshot's, unchecked.
func TestVerifyBaselActivationExtra(t *testing.T) {
	config, snap := baselFixture()
	key, _ := crypto.GenerateKey()
	config.BaselBlock.SuperNode = crypto.PubkeyToAddress(key.PublicKey)
	engine := New(config, rawdb.NewMemoryDatabase(), nil, nil)
	parent := &types.Header{Number: big.NewInt(160), Time: uint64(time.Now().Unix()) - 10, Difficulty: new(big.Int).Set(diffInTurn), GasLimit: 8_000_000}
	snap.Hash = parent.Hash()
	engine.recents.Add(parent.Hash(), snap)
	chain := &parentChain{stubChain: stubChain{config: config}, parent: parent}

	// The super node signs the block after Basel out of turn, as it may from
	// then on.
	header := func(body []byte) *types.Header {
		extra := append(append(make([]byte, extraVanity), body...), make([]byte, extraSeal)...)
		h := &types.Header{
			Number:     big.NewInt(161),
			ParentHash: parent.Hash(),
			Time:       parent.Time + 3,
			Difficulty: new(big.Int).Set(diffNoTurn),
			Coinbase:   config.BaselBlock.SuperNode,
			GasLimit:   8_000_000,
			Extra:      extra,
		}
		sig, err := crypto.Sign(SealHash(h).Bytes(), key)
		if err != nil {
			t.Fatal(err)
		}
		copy(h.Extra[len(h.Extra)-extraSeal:], sig)
		return h
	}
	// What mainnet carries at 31237947: stake manager, slash manager, super node.
	honest := append(append(snap.SystemContracts.StakeManager.Bytes(), snap.SystemContracts.SlashManager.Bytes()...), config.BaselBlock.SuperNode.Bytes()...)

	// Length: header verification, no snapshot needed.
	for _, body := range [][]byte{nil, honest[:40], append(append([]byte(nil), honest...), honest[:20]...)} {
		if err := engine.verifyHeader(chain, header(body), nil); !errors.Is(err, errInvalidCheckpointSigners) {
			t.Errorf("body %d bytes: have %v, want %v", len(body), err, errInvalidCheckpointSigners)
		}
	}
	// Content: against the parent's snapshot and the configured super node.
	if err := engine.verifyCascadingFields(chain, header(honest), nil); err != nil {
		t.Fatalf("honest block from the super node rejected: %v", err)
	}
	forged := map[string][]byte{
		"super node":    append(append([]byte(nil), honest[:40]...), common.HexToAddress("0xbad").Bytes()...),
		"stake manager": append(common.HexToAddress("0xbad").Bytes(), honest[20:]...),
		"slash manager": append(append(append([]byte(nil), honest[:20]...), common.HexToAddress("0xbad").Bytes()...), honest[40:]...),
	}
	for name, body := range forged {
		if err := engine.verifyCascadingFields(chain, header(body), nil); !errors.Is(err, errInvalidCheckpointSigners) {
			t.Errorf("forged %s: have %v, want %v", name, err, errInvalidCheckpointSigners)
		}
	}
	if snap.SystemContracts.SuperNode != (common.Address{}) {
		t.Errorf("verification changed the cached parent snapshot: super node %v", snap.SystemContracts.SuperNode)
	}
}
