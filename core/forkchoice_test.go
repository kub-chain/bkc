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
	"crypto/ecdsa"
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

type forkChoiceChain struct {
	config *params.ChainConfig
	engine consensus.Engine
	tds    map[common.Hash]*big.Int
}

func (c *forkChoiceChain) Config() *params.ChainConfig               { return c.config }
func (c *forkChoiceChain) Engine() consensus.Engine                  { return c.engine }
func (c *forkChoiceChain) GetTd(hash common.Hash, _ uint64) *big.Int { return c.tds[hash] }

func newCliqueForkChoiceChain() *forkChoiceChain {
	config := params.AllCliqueProtocolChanges
	return &forkChoiceChain{
		config: config,
		engine: beacon.New(clique.New(config, rawdb.NewMemoryDatabase(), nil, nil)),
		tds:    make(map[common.Hash]*big.Int),
	}
}

// sealed returns a header signed by key and records its total difficulty. The
// salt goes into the mix digest, which gives every header its own seal hash.
func (c *forkChoiceChain) sealed(t *testing.T, key *ecdsa.PrivateKey, coinbase common.Address, number, td int64, salt byte) *types.Header {
	t.Helper()
	header := &types.Header{
		Number:     big.NewInt(number),
		Difficulty: big.NewInt(2),
		Coinbase:   coinbase,
		MixDigest:  common.Hash{salt},
		Extra:      make([]byte, 32+crypto.SignatureLength),
	}
	sig, err := crypto.Sign(c.engine.SealHash(header).Bytes(), key)
	if err != nil {
		t.Fatal(err)
	}
	copy(header.Extra[32:], sig)
	c.tds[header.Hash()] = big.NewInt(td)
	return header
}

// importAll feeds the headers one by one and returns the one left as head.
func importAll(t *testing.T, forker *ForkChoice, headers []*types.Header) *types.Header {
	t.Helper()
	head := headers[0]
	for _, header := range headers[1:] {
		reorg, err := forker.ReorgNeeded(head, header)
		if err != nil {
			t.Fatal(err)
		}
		if reorg {
			head = header
		}
	}
	return head
}

// countReorgs asks the fork choice the same question many times over.
func countReorgs(t *testing.T, forker *ForkChoice, current, extern *types.Header) (reorgs, total int) {
	t.Helper()
	total = 200
	for i := 0; i < total; i++ {
		reorg, err := forker.ReorgNeeded(current, extern)
		if err != nil {
			t.Fatal(err)
		}
		if reorg {
			reorgs++
		}
	}
	return reorgs, total
}

// Tests that blocks of one signer at one height lead to the same head in every
// arrival order. The coinbases differ on purpose, only the seal counts.
func TestForkChoiceSameSignerLowestHash(t *testing.T) {
	var (
		chain   = newCliqueForkChoiceChain()
		key, _  = crypto.GenerateKey()
		headers []*types.Header
		lowest  *types.Header
	)
	for i := byte(0); i < 6; i++ {
		header := chain.sealed(t, key, common.Address{i}, 10, 20, i)
		if lowest == nil || header.Hash().Cmp(lowest.Hash()) < 0 {
			lowest = header
		}
		headers = append(headers, header)
	}
	for i := 0; i < 100; i++ {
		rand.Shuffle(len(headers), func(i, j int) { headers[i], headers[j] = headers[j], headers[i] })
		if head := importAll(t, NewForkChoice(chain, nil), headers); head.Hash() != lowest.Hash() {
			t.Fatalf("order %d: head %x, want the lowest hash %x", i, head.Hash(), lowest.Hash())
		}
	}
	// The head itself is never a reason to reorg.
	if n, _ := countReorgs(t, NewForkChoice(chain, nil), lowest, lowest); n != 0 {
		t.Fatalf("reorged %d times to the current head", n)
	}
}

// Tests that the choice between blocks of two signers stays random, also when
// both name the same coinbase.
func TestForkChoiceDifferentSignersRandom(t *testing.T) {
	var (
		chain   = newCliqueForkChoiceChain()
		keyA, _ = crypto.GenerateKey()
		keyB, _ = crypto.GenerateKey()
		a       = chain.sealed(t, keyA, common.Address{1}, 10, 20, 0)
		b       = chain.sealed(t, keyB, common.Address{1}, 10, 20, 0)
		forker  = NewForkChoice(chain, nil)
	)
	for _, pair := range [][2]*types.Header{{a, b}, {b, a}} {
		if n, total := countReorgs(t, forker, pair[0], pair[1]); n == 0 || n == total {
			t.Fatalf("choice is not random: %d of %d", n, total)
		}
	}
}

// Tests that total difficulty and number still come before the hash.
func TestForkChoiceSameSignerPrecedence(t *testing.T) {
	var (
		chain  = newCliqueForkChoiceChain()
		key, _ = crypto.GenerateKey()
		forker = NewForkChoice(chain, nil)
	)
	for salt := byte(0); salt < 16; salt++ {
		current := chain.sealed(t, key, common.Address{}, 10, 20, salt)
		for _, tt := range []struct {
			name       string
			number, td int64
			want       bool
		}{
			{"higher td", 10, 21, true},
			{"lower td", 10, 19, false},
			{"equal td, lower number", 9, 20, true},
			{"equal td, higher number", 11, 20, false},
		} {
			extern := chain.sealed(t, key, common.Address{}, tt.number, tt.td, salt+100)
			if n, total := countReorgs(t, forker, current, extern); (n == total) != tt.want || (n != 0 && n != total) {
				t.Fatalf("%s: reorged %d of %d, want %v", tt.name, n, total, tt.want)
			}
		}
	}
}

// Tests that headers without a seal, and chains without clique, keep the random
// choice.
func TestForkChoiceNoSignerRandom(t *testing.T) {
	unsealed := newCliqueForkChoiceChain()
	pow := &forkChoiceChain{config: params.TestChainConfig, engine: ethash.NewFaker(), tds: make(map[common.Hash]*big.Int)}
	for name, chain := range map[string]*forkChoiceChain{"unsealed": unsealed, "ethash": pow} {
		a := &types.Header{Number: big.NewInt(10), Difficulty: big.NewInt(2)}
		b := &types.Header{Number: big.NewInt(10), Difficulty: big.NewInt(2), GasLimit: 1}
		chain.tds[a.Hash()], chain.tds[b.Hash()] = big.NewInt(20), big.NewInt(20)
		for _, pair := range [][2]*types.Header{{a, b}, {b, a}} {
			if n, total := countReorgs(t, NewForkChoice(chain, nil), pair[0], pair[1]); n == 0 || n == total {
				t.Fatalf("%s: choice is not random: %d of %d", name, n, total)
			}
		}
	}
}
