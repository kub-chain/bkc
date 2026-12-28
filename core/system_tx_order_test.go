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

package core

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

// fakePoSA treats every tx sent to sys as a system transaction.
type fakePoSA struct {
	consensus.Engine
	sys common.Address
}

// Process applies the PoSA rules only to an engine with the whole interface.
var _ consensus.PoSA = (*fakePoSA)(nil)

func (f *fakePoSA) IsSystemTransaction(tx *types.Transaction, _ *types.Header, _ consensus.ChainHeaderReader) (bool, error) {
	return tx.To() != nil && *tx.To() == f.sys, nil
}

func (f *fakePoSA) IsCoinbaseSystemCall(*types.Transaction, *types.Header, consensus.ChainHeaderReader) bool {
	return false
}

func (f *fakePoSA) IsInturn(consensus.ChainHeaderReader, *types.Header, common.Address) bool {
	return true
}

// posaChain is a BlockChain seen through a PoSA engine and a config with
// Chaophraya active.
type posaChain struct {
	*BlockChain
	engine consensus.Engine
	config *params.ChainConfig
}

func (c *posaChain) Engine() consensus.Engine    { return c.engine }
func (c *posaChain) Config() *params.ChainConfig { return c.config }

// TestProcessSystemTxOrder checks that, from Zurich, Process rejects a PoSA block
// with a user tx after a system tx, and still accepts one before Zurich. Such a
// block executes the user tx first, so receipts matched back by position would
// land on the wrong tx.
func TestProcessSystemTxOrder(t *testing.T) {
	var (
		key, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		addr   = crypto.PubkeyToAddress(key.PublicKey)
		sys    = common.HexToAddress("0x0000000000000000000000000000000000001000")
		config = &params.ChainConfig{
			ChainID:             big.NewInt(1),
			HomesteadBlock:      big.NewInt(0),
			EIP150Block:         big.NewInt(0),
			EIP155Block:         big.NewInt(0),
			EIP158Block:         big.NewInt(0),
			ByzantiumBlock:      big.NewInt(0),
			ConstantinopleBlock: big.NewInt(0),
			PetersburgBlock:     big.NewInt(0),
			IstanbulBlock:       big.NewInt(0),
		}
		gspec = &Genesis{
			Config:   config,
			GasLimit: 30_000_000,
			Alloc:    types.GenesisAlloc{addr: {Balance: big.NewInt(1e18)}},
		}
		signer = types.LatestSigner(config)
	)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), gspec, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()

	// The test block is number 1.
	newProcessor := func(zurich int64) *StateProcessor {
		posaConfig := *config
		posaConfig.ChaophrayaBlock = big.NewInt(0)
		posaConfig.ZurichBlock = &params.ZurichConfig{Block: big.NewInt(zurich), Period: 1}
		return NewStateProcessor(&posaChain{
			BlockChain: chain,
			engine:     &fakePoSA{Engine: ethash.NewFaker(), sys: sys},
			config:     &posaConfig,
		})
	}

	user := types.MustSignNewTx(key, signer, &types.LegacyTx{Nonce: 0, To: &common.Address{0xaa}, Gas: params.TxGas, GasPrice: big.NewInt(1), Value: big.NewInt(1)})
	system := types.MustSignNewTx(key, signer, &types.LegacyTx{Nonce: 1, To: &sys, Gas: 100_000, GasPrice: big.NewInt(0)})

	genesis := chain.Genesis()
	for _, tt := range []struct {
		name   string
		zurich int64
		txs    []*types.Transaction
		want   error
	}{
		{"zurich, system tx last", 1, []*types.Transaction{user, system}, nil},
		{"zurich, system tx first", 1, []*types.Transaction{system, user}, ErrSystemTxNotLast},
		{"before zurich, system tx last", 2, []*types.Transaction{user, system}, nil},
		{"before zurich, system tx first", 2, []*types.Transaction{system, user}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			header := &types.Header{
				ParentHash: genesis.Hash(),
				Number:     big.NewInt(1),
				GasLimit:   genesis.GasLimit(),
				Time:       genesis.Time() + 5,
				Difficulty: big.NewInt(2),
				Coinbase:   addr,
			}
			block := types.NewBlock(header, &types.Body{Transactions: tt.txs}, nil, trie.NewStackTrie(nil))
			statedb, err := chain.StateAt(genesis.Header())
			if err != nil {
				t.Fatal(err)
			}
			_, err = newProcessor(tt.zurich).Process(context.Background(), block, statedb, vm.Config{})
			if !errors.Is(err, tt.want) {
				t.Fatalf("Process: err = %v, want %v", err, tt.want)
			}
		})
	}
}
