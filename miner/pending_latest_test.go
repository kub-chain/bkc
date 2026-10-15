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
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// TestPendingIsLatestOnClique checks that on clique "pending" is answered with
// the latest block and its state, whether or not the node is a sealer.
func TestPendingIsLatestOnClique(t *testing.T) {
	for _, sealer := range []bool{false, true} {
		miner := createMiner(t)
		if sealer {
			key, _ := crypto.GenerateKey()
			miner.engine.(*clique.Clique).Authorize(crypto.PubkeyToAddress(key.PublicKey),
				func(accounts.Account, string, []byte) ([]byte, error) { return nil, nil },
				func(_ accounts.Account, tx *types.Transaction, _ *big.Int) (*types.Transaction, error) {
					return tx, nil
				})
		}
		block, receipts, statedb := miner.Pending()
		if block == nil || statedb == nil {
			t.Fatalf("sealer=%v: pending block or state not available", sealer)
		}
		head := miner.chain.CurrentBlock()
		if block.Hash() != head.Hash() {
			t.Errorf("sealer=%v: pending block %d (%x), want head %d (%x)", sealer, block.NumberU64(), block.Hash(), head.Number, head.Hash())
		}
		if len(receipts) != len(block.Transactions()) {
			t.Errorf("sealer=%v: receipts %d, want %d", sealer, len(receipts), len(block.Transactions()))
		}
		if root := statedb.IntermediateRoot(true); root != head.Root {
			t.Errorf("sealer=%v: pending state root %x, want head root %x", sealer, root, head.Root)
		}
	}
}
