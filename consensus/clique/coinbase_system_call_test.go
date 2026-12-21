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
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
	"github.com/holiman/uint256"
)

// TestCoinbaseSystemCall checks that, from Zurich, a user transaction of the
// coinbase calling a StakeManager function kept for system transactions is
// recognised, and that Finalize rejects the block carrying it.
func TestCoinbaseSystemCall(t *testing.T) {
	key, _ := crypto.GenerateKey()
	other, _ := crypto.GenerateKey()
	var (
		coinbase     = crypto.PubkeyToAddress(key.PublicKey)
		stakeManager = common.HexToAddress("0x5000000000000000000000000000000000000005")
		elsewhere    = common.HexToAddress("0x6000000000000000000000000000000000000006")
		config       = &params.ChainConfig{
			ChainID:         big.NewInt(25925),
			ChaophrayaBlock: big.NewInt(0),
			BerlinBlock:     big.NewInt(0),
			LondonBlock:     big.NewInt(0),
			ShanghaiTime:    new(uint64),
			CancunTime:      new(uint64),
			PragueTime:      new(uint64),
			ZurichBlock:     &params.ZurichConfig{Block: big.NewInt(100), Period: 1},
			Clique:          &params.CliqueConfig{Period: 3, Epoch: 200, Span: 200},
		}
		parent = &types.Header{Number: big.NewInt(149), Time: 1000}
		header = &types.Header{Number: big.NewInt(150), ParentHash: parent.Hash(), Time: 1001, Difficulty: new(big.Int).Set(diffInTurn), Coinbase: coinbase}
		chain  = &parentChain{stubChain: stubChain{config: config}, parent: parent}
		gwei   = big.NewInt(params.GWei)
		signer = types.LatestSigner(config)
	)
	client := mock.NewMockContractClient(gomock.NewController(t))
	engine := New(config, rawdb.NewMemoryDatabase(), nil, client)
	snapshot := &Snapshot{Number: 149, Hash: parent.Hash(), SystemContracts: ctypes.SystemContracts{StakeManager: stakeManager}}
	engine.recents.Add(parent.Hash(), snapshot)

	legacy := func(k *ecdsa.PrivateKey, to common.Address, price *big.Int, data []byte) *types.Transaction {
		return types.MustSignNewTx(k, signer, &types.LegacyTx{To: &to, Gas: 100_000, GasPrice: price, Data: data})
	}
	dynamic := types.MustSignNewTx(key, signer, &types.DynamicFeeTx{ChainID: config.ChainID, To: &stakeManager, Gas: 100_000, GasFeeCap: gwei, GasTipCap: gwei, Data: selDistributeReward[:]})

	auth := func(k *ecdsa.PrivateKey) *types.Transaction {
		a, err := types.SignSetCode(k, types.SetCodeAuthorization{ChainID: *uint256.MustFromBig(config.ChainID), Address: elsewhere})
		if err != nil {
			t.Fatal(err)
		}
		return types.MustSignNewTx(other, signer, &types.SetCodeTx{ChainID: uint256.MustFromBig(config.ChainID), To: elsewhere, Gas: 100_000, GasFeeCap: uint256.NewInt(params.GWei), AuthList: []types.SetCodeAuthorization{a}})
	}

	tests := []struct {
		name string
		tx   *types.Transaction
		want bool
	}{
		{"distributeReward", legacy(key, stakeManager, gwei, selDistributeReward[:]), true},
		{"distributeReward dynamic fee", dynamic, true},
		{"initialSuperNode", legacy(key, stakeManager, gwei, append(selInitialSuperNode[:], make([]byte, 64)...)), true},
		{"initKIP1559", legacy(key, stakeManager, gwei, append(selInitKIP1559[:], make([]byte, 192)...)), true},
		{"other sender", legacy(other, stakeManager, gwei, selDistributeReward[:]), false},
		{"other contract", legacy(key, elsewhere, gwei, selDistributeReward[:]), false},
		{"other function", legacy(key, stakeManager, gwei, []byte{0x09, 0x62, 0xef, 0x79}), false},
		{"plain transfer", legacy(key, stakeManager, gwei, nil), false},
		{"delegation signed by the coinbase", auth(key), true},
		{"delegation signed by another account", auth(other), false},
	}
	for _, tt := range tests {
		if got := engine.IsCoinbaseSystemCall(tt.tx, header, chain); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}

	// The rule starts at the Zurich block: one block earlier the same
	// transactions are ordinary ones.
	for _, tx := range []*types.Transaction{tests[0].tx, auth(key)} {
		before := &types.Header{Number: big.NewInt(99), ParentHash: parent.Hash(), Coinbase: coinbase}
		if engine.IsCoinbaseSystemCall(tx, before, chain) {
			t.Error("block before Zurich: got true, want false")
		}
		at := &types.Header{Number: big.NewInt(100), ParentHash: parent.Hash(), Coinbase: coinbase}
		if !engine.IsCoinbaseSystemCall(tx, at, chain) {
			t.Error("Zurich block: got false, want true")
		}
	}

	// Without the parent snapshot the destination cannot be compared, and the
	// transaction is reported. Other senders are not affected.
	orphan := &types.Header{Number: big.NewInt(150), ParentHash: common.Hash{1}, Coinbase: coinbase}
	if !engine.IsCoinbaseSystemCall(tests[0].tx, orphan, chain) {
		t.Error("no snapshot: got false, want true")
	}
	if engine.IsCoinbaseSystemCall(tests[4].tx, orphan, chain) {
		t.Error("no snapshot, other sender: got true, want false")
	}

	// Finalize turns the block down before it runs any system transaction.
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	err := engine.Finalize(chain, header, statedb, &types.Body{Transactions: types.Transactions{tests[0].tx}}, nil, nil)
	if !errors.Is(err, errCoinbaseSystemCall) {
		t.Fatalf("finalize: got %v, want %v", err, errCoinbaseSystemCall)
	}

	// A coinbase that was delegated before the block cannot have one either.
	statedb.SetCode(coinbase, types.AddressToDelegation(elsewhere), tracing.CodeChangeUnspecified)
	err = engine.Finalize(chain, header, statedb, &types.Body{}, nil, nil)
	if !errors.Is(err, errCoinbaseDelegated) {
		t.Fatalf("finalize: got %v, want %v", err, errCoinbaseDelegated)
	}

	// The sealer does not build a block on it.
	_, _, err = engine.FinalizeAndAssemble(context.Background(), chain, header, statedb, &types.Body{}, nil)
	if !errors.Is(err, errCoinbaseDelegated) {
		t.Fatalf("finalize and assemble: got %v, want %v", err, errCoinbaseDelegated)
	}
}
