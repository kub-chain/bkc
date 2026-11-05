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
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
	"github.com/holiman/uint256"
)

// parentChain is a stubChain that knows one header, the parent of the block
// being finalized.
type parentChain struct {
	stubChain
	parent *types.Header
}

func (c *parentChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	if hash == c.parent.Hash() && number == c.parent.Number.Uint64() {
		return c.parent
	}
	return nil
}

// TestFinalizeSystemTxs checks that a block is rejected when its body does not
// carry exactly the system transactions finalization runs: a missing one, as
// when a proposer leaves out the reward distribution after the fee pot has
// gone to the coinbase, and an extra one, which would sit in the body with no
// receipt.
func TestFinalizeSystemTxs(t *testing.T) {
	key, _ := crypto.GenerateKey()
	var (
		coinbase     = crypto.PubkeyToAddress(key.PublicKey)
		stakeManager = common.HexToAddress("0x5000000000000000000000000000000000000005")
		config       = &params.ChainConfig{
			ChainID:         big.NewInt(25925),
			ChaophrayaBlock: big.NewInt(0),
			Clique:          &params.CliqueConfig{Period: 3, Epoch: 200, Span: 200},
		}
		parent = &types.Header{Number: big.NewInt(149), Time: 1000}
		// Mid-span (not the span commitment block) and in turn: the only
		// system call is the reward distribution.
		header = &types.Header{
			Number:     big.NewInt(150),
			ParentHash: parent.Hash(),
			Time:       1003,
			Difficulty: new(big.Int).Set(diffInTurn),
			Coinbase:   coinbase,
		}
	)
	newEngine := func(t *testing.T) (*Clique, *mock.MockContractClient) {
		client := mock.NewMockContractClient(gomock.NewController(t))
		client.EXPECT().SetBKCValidatorAddress(gomock.Any()).AnyTimes()
		engine := New(config, rawdb.NewMemoryDatabase(), nil, client)
		engine.recents.Add(parent.Hash(), &Snapshot{Number: 149, Hash: parent.Hash(), SystemContracts: ctypes.SystemContracts{StakeManager: stakeManager}})
		return engine, client
	}
	newState := func(fees uint64) *state.StateDB {
		statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		statedb.AddBalance(consensus.SystemAddress, uint256.NewInt(fees), tracing.BalanceChangeUnspecified)
		return statedb
	}
	systemTx := func(engine *Clique) *types.Transaction {
		tx, err := types.SignTx(types.NewTransaction(0, stakeManager, new(big.Int), 1_000_000, new(big.Int), nil), engine.signer, key)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	// consume stands in for the contract client applying the system tx: it
	// takes the next one from the body, or fails if there is none.
	consume := func(_ common.Address, _ *big.Int, _ common.Address, _ *state.StateDB, _ *types.Header, _ ctypes.ChainContext,
		_ *[]*types.Transaction, _ *[]*types.Receipt, received *[]*types.Transaction, _ *uint64, _ bool) error {
		if len(*received) == 0 {
			return errors.New("supposed to get a actual transaction, but get none")
		}
		*received = (*received)[1:]
		return nil
	}
	chain := &parentChain{stubChain: stubChain{config: config}, parent: parent}

	t.Run("owed and carried", func(t *testing.T) {
		engine, client := newEngine(t)
		client.EXPECT().DistributeToValidator(stakeManager, gomock.Any(), coinbase, gomock.Any(), gomock.Any(), gomock.Any(),
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).DoAndReturn(consume)
		body := &types.Body{Transactions: types.Transactions{systemTx(engine)}}
		if err := engine.Finalize(chain, header, newState(100), body, new(types.Receipts), new(uint64)); err != nil {
			t.Fatalf("honest block rejected: %v", err)
		}
	})
	t.Run("owed and missing", func(t *testing.T) {
		engine, client := newEngine(t)
		client.EXPECT().DistributeToValidator(stakeManager, gomock.Any(), coinbase, gomock.Any(), gomock.Any(), gomock.Any(),
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).DoAndReturn(consume)
		if err := engine.Finalize(chain, header, newState(100), &types.Body{}, new(types.Receipts), new(uint64)); err == nil {
			t.Fatal("block without its reward distribution accepted")
		}
	})
	t.Run("carried and not owed", func(t *testing.T) {
		// No fees, so no distribution is owed and the contract is never called.
		engine, _ := newEngine(t)
		body := &types.Body{Transactions: types.Transactions{systemTx(engine)}}
		err := engine.Finalize(chain, header, newState(0), body, new(types.Receipts), new(uint64))
		if !errors.Is(err, errUnexpectedSystemTx) {
			t.Fatalf("have %v, want %v", err, errUnexpectedSystemTx)
		}
	})
	t.Run("carried twice", func(t *testing.T) {
		engine, client := newEngine(t)
		client.EXPECT().DistributeToValidator(stakeManager, gomock.Any(), coinbase, gomock.Any(), gomock.Any(), gomock.Any(),
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).DoAndReturn(consume)
		tx := systemTx(engine)
		body := &types.Body{Transactions: types.Transactions{tx, tx}}
		err := engine.Finalize(chain, header, newState(100), body, new(types.Receipts), new(uint64))
		if !errors.Is(err, errUnexpectedSystemTx) {
			t.Fatalf("have %v, want %v", err, errUnexpectedSystemTx)
		}
	})
}
