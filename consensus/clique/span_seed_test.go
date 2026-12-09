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
	"github.com/ethereum/go-ethereum/core/types"
)

// canonicalChain is a headerChain whose number lookups follow one chosen branch,
// the way a node's canonical index does.
type canonicalChain struct {
	*headerChain
	canonical map[uint64]*types.Header
}

func (c *canonicalChain) GetHeaderByNumber(n uint64) *types.Header { return c.canonical[n] }

// buildBranch extends parent by n headers; tag keeps sibling branches distinct.
func buildBranch(parent *types.Header, n int, tag byte) []*types.Header {
	out := make([]*types.Header, 0, n)
	for range n {
		h := &types.Header{
			ParentHash: parent.Hash(),
			Number:     new(big.Int).Add(parent.Number, common.Big1),
			Extra:      []byte{tag},
		}
		out = append(out, h)
		parent = h
	}
	return out
}

// TestSpanSeedHeaderFollowsBranch checks that the span seed comes from the
// parent's own ancestry and not from the canonical chain: with the node still on
// branch A, a parent on a competing branch B that forked more than
// 5 blocks back must get its seed from B.
func TestSpanSeedHeaderFollowsBranch(t *testing.T) {
	genesis := &types.Header{Number: big.NewInt(0)}
	common_ := buildBranch(genesis, 10, 0) // blocks 1..10, shared
	fork := common_[len(common_)-1]
	branchA := buildBranch(fork, 8, 'a') // 11..18, canonical
	branchB := buildBranch(fork, 8, 'b') // 11..18, being imported

	all := append(append(append([]*types.Header{genesis}, common_...), branchA...), branchB...)
	chain := &canonicalChain{headerChain: newHeaderChain(nil, all...), canonical: make(map[uint64]*types.Header)}
	for _, h := range append(append([]*types.Header{genesis}, common_...), branchA...) {
		chain.canonical[h.Number.Uint64()] = h
	}

	parentB := branchB[len(branchB)-1] // block 18 on B
	seed, err := spanSeedHeader(chain, parentB)
	if err != nil {
		t.Fatalf("spanSeedHeader: %v", err)
	}
	want := branchB[len(branchB)-1-5] // block 13 on B
	if seed.Hash() != want.Hash() {
		t.Fatalf("seed = block %d %x, want B's block %d %x", seed.Number, seed.Hash(), want.Number, want.Hash())
	}
	if canon := chain.GetHeaderByNumber(want.Number.Uint64()); canon.Hash() == want.Hash() {
		t.Fatal("test setup: canonical block at seed height must differ from branch B")
	}

	// On the canonical branch the walk agrees with the number lookup, so blocks
	// already in the chain keep their validator sets.
	parentA := branchA[len(branchA)-1]
	seedA, err := spanSeedHeader(chain, parentA)
	if err != nil {
		t.Fatalf("spanSeedHeader on canonical branch: %v", err)
	}
	if canon := chain.GetHeaderByNumber(parentA.Number.Uint64() - 5); seedA.Hash() != canon.Hash() {
		t.Fatalf("canonical seed = %x, number lookup gives %x", seedA.Hash(), canon.Hash())
	}
}

func TestSpanSeedHeaderErrors(t *testing.T) {
	genesis := &types.Header{Number: big.NewInt(0)}
	headers := buildBranch(genesis, 8, 0)
	chain := newHeaderChain(nil, append([]*types.Header{genesis}, headers...)...)

	if _, err := spanSeedHeader(chain, headers[2]); err == nil { // block 3 < depth
		t.Fatal("expected an error for a parent below the seed depth")
	}
	delete(chain.headers, headers[3].Hash()) // drop block 4 from block 8's ancestry
	if _, err := spanSeedHeader(chain, headers[7]); !errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Fatalf("missing ancestor: err = %v, want %v", err, consensus.ErrUnknownAncestor)
	}
}
