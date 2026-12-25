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
	"bytes"
	"fmt"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

// Tests that a block stored without its empty withdrawals list is read back with
// it, from both the key-value store and the ancient store, that it passes the
// body validation again, and that blocks without a withdrawals hash are unchanged.
func TestReadBlockWithoutWithdrawals(t *testing.T) {
	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)

	preLondon := *params.TestChainConfig
	preLondon.BerlinBlock, preLondon.LondonBlock, preLondon.ArrowGlacierBlock, preLondon.GrayGlacierBlock = nil, nil, nil, nil

	tests := []struct {
		name     string
		config   *params.ChainConfig
		complete bool // whether the header commits to an empty list
	}{
		{"withdrawals hash", params.MergedTestChainConfig, true},
		{"no withdrawals hash", params.TestChainConfig, false},
		{"before London", &preLondon, false},
	}
	for _, ancient := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s/ancient=%v", tt.name, ancient), func(t *testing.T) {
				var (
					engine = beacon.New(ethash.NewFaker())
					gspec  = &Genesis{Config: tt.config, Alloc: types.GenesisAlloc{addr: {Balance: big.NewInt(params.Ether)}}}
				)
				if tt.config.IsLondon(new(big.Int)) {
					gspec.BaseFee = big.NewInt(params.InitialBaseFee)
				}
				// The second block has no transactions.
				_, blocks, receipts := GenerateChainWithGenesis(gspec, engine, 2, func(i int, b *BlockGen) {
					if i == 0 {
						b.AddTx(types.MustSignNewTx(key, types.HomesteadSigner{}, &types.LegacyTx{To: &common.Address{1}, Gas: params.TxGas, GasPrice: big.NewInt(params.InitialBaseFee)}))
					}
				})
				stored := make([]*types.Block, len(blocks))
				for i, block := range blocks {
					if have := block.Withdrawals() != nil; have != tt.complete {
						t.Fatalf("block %d: have withdrawals %v, want %v", i, have, tt.complete)
					}
					stored[i] = types.NewBlockWithHeader(block.Header()).WithBody(types.Body{Transactions: block.Transactions()})
				}
				db, err := rawdb.Open(rawdb.NewMemoryDatabase(), rawdb.OpenOptions{Ancient: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()

				chain, err := NewBlockChain(db, gspec, engine, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer chain.Stop()

				ancientLimit := uint64(0)
				if ancient {
					ancientLimit = math.MaxUint64
				}
				if _, err := chain.InsertReceiptChain(stored, types.EncodeBlockReceiptLists(receipts), ancientLimit); err != nil {
					t.Fatal(err)
				}
				for i, block := range blocks {
					want, err := rlp.EncodeToBytes(block.Body())
					if err != nil {
						t.Fatal(err)
					}
					if have := rawdb.ReadBodyRLP(db, block.Hash(), block.NumberU64()); bytes.Equal(have, want) == tt.complete {
						t.Fatalf("block %d: unexpected stored body %x", block.NumberU64(), have)
					}
					if have := chain.GetBodyRLP(block.Hash()); !bytes.Equal(have, want) {
						t.Errorf("block %d: body mismatch: have %x, want %x", block.NumberU64(), have, want)
					}
					read := chain.GetBlock(block.Hash(), block.NumberU64())
					if have := read.Withdrawals() != nil; have != tt.complete {
						t.Errorf("block %d: have withdrawals %v, want %v", block.NumberU64(), have, tt.complete)
					}
					// Only the parent of the first block has its state.
					if i == 0 {
						if err := chain.validator.ValidateBody(read); err != nil {
							t.Errorf("stored block does not validate: %v", err)
						}
					}
				}
			})
		}
	}
}
