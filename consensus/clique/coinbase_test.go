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
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// TestVerifySealPoSCoinbase pins the Zurich rule that a PoSA header's coinbase
// is its signer: the fee pot is paid out from the coinbase, so a sealer must not
// be able to collect it under another account. Before Zurich only out-of-turn
// blocks have their coinbase checked, and only against the official/super node.
func TestVerifySealPoSCoinbase(t *testing.T) {
	newKey := func() (*ecdsa.PrivateKey, common.Address) {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		return key, crypto.PubkeyToAddress(key.PublicKey)
	}
	valKey, val := newKey()
	_, other := newKey()
	superKey, superNode := newKey()
	validators := []common.Address{val, other}

	const number = 10 // val is in turn: 10 % 2 == 0
	seal := func(key *ecdsa.PrivateKey, coinbase common.Address, difficulty *big.Int) *types.Header {
		header := &types.Header{
			Number:     new(big.Int).SetUint64(number),
			Coinbase:   coinbase,
			Difficulty: new(big.Int).Set(difficulty),
			Extra:      make([]byte, extraVanity+extraSeal),
		}
		sig, err := crypto.Sign(SealHash(header).Bytes(), key)
		if err != nil {
			t.Fatal(err)
		}
		copy(header.Extra[len(header.Extra)-extraSeal:], sig)
		return header
	}

	for _, tt := range []struct {
		name       string
		zurich     int64
		key        *ecdsa.PrivateKey
		coinbase   common.Address
		difficulty *big.Int
		want       error
	}{
		{"in-turn, coinbase is signer", 0, valKey, val, diffInTurn, nil},
		{"in-turn, coinbase is another validator", 0, valKey, other, diffInTurn, errCoinbaseNotSigner},
		{"in-turn, coinbase is the super node", 0, valKey, superNode, diffInTurn, errCoinbaseNotSigner},
		{"out-of-turn super node, coinbase is signer", 0, superKey, superNode, diffNoTurn, nil},
		{"out-of-turn super node, coinbase is a validator", 0, superKey, val, diffNoTurn, errCoinbaseNotSigner},
		{"before Zurich, in-turn coinbase is not checked", number + 1, valKey, other, diffInTurn, nil},
		{"before Zurich, out-of-turn coinbase must be official/super node", number + 1, superKey, val, diffNoTurn, errUnauthorizedSigner},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := &params.ChainConfig{
				ChainID:         big.NewInt(12123),
				ChaophrayaBlock: big.NewInt(0),
				ZurichBlock:     &params.ZurichConfig{Block: big.NewInt(tt.zurich), Period: 1},
				Clique:          &params.CliqueConfig{Period: 3, Epoch: 300, Span: 50},
			}
			engine := New(config, rawdb.NewMemoryDatabase(), nil, nil)
			snap := newSnapshot(config, engine.signatures, number-1, common.HexToHash("0x01"), validators)
			snap.Validators = validators
			snap.SystemContracts = ctypes.SystemContracts{SuperNode: superNode}

			err := engine.verifySealPoS(snap, seal(tt.key, tt.coinbase, tt.difficulty), nil)
			if !errors.Is(err, tt.want) {
				t.Fatalf("verifySealPoS: got %v, want %v", err, tt.want)
			}
		})
	}
}
