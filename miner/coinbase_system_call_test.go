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
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// TestCommitTransactionSkipsCoinbaseSystemCall checks that the miner leaves out
// a transaction the engine reports, here one carrying an authorization signed
// by the coinbase.
func TestCommitTransactionSkipsCoinbaseSystemCall(t *testing.T) {
	config := new(params.ChainConfig)
	*config = *cliqueChainConfig
	config.ZurichBlock = &params.ZurichConfig{Block: big.NewInt(0), Period: 1}
	db := rawdb.NewMemoryDatabase()
	w, _ := newTestWorker(t, config, clique.New(config, db, nil, nil), db, 0)

	chainID := uint256.MustFromBig(config.ChainID)
	auth, err := types.SignSetCode(testBankKey, types.SetCodeAuthorization{ChainID: *chainID, Address: testUserAddress})
	if err != nil {
		t.Fatal(err)
	}
	tx := types.MustSignNewTx(testUserKey, types.NewPragueSigner(config.ChainID), &types.SetCodeTx{
		ChainID: chainID, To: testUserAddress, Gas: 100_000, GasFeeCap: uint256.NewInt(params.GWei), AuthList: []types.SetCodeAuthorization{auth},
	})

	at := &environment{header: &types.Header{Number: big.NewInt(1), Coinbase: testBankAddress}}
	if err := w.commitTransaction(context.Background(), at, tx); !errors.Is(err, errCoinbaseSystemCall) {
		t.Fatalf("Zurich block: got %v, want %v", err, errCoinbaseSystemCall)
	}
}
