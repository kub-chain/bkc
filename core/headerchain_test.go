// Copyright 2020 The go-ethereum Authors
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
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
)

func verifyUnbrokenCanonchain(hc *HeaderChain) error {
	h := hc.CurrentHeader()
	for {
		canonHash := rawdb.ReadCanonicalHash(hc.chainDb, h.Number.Uint64())
		if exp := h.Hash(); canonHash != exp {
			return fmt.Errorf("Canon hash chain broken, block %d got %x, expected %x",
				h.Number, canonHash[:8], exp[:8])
		}
		if h.Number.Uint64() == 0 {
			break
		}
		h = hc.GetHeader(h.ParentHash, h.Number.Uint64()-1)
	}
	return nil
}

func testInsert(t *testing.T, hc *HeaderChain, chain []*types.Header, wantStatus WriteStatus, wantErr error, forker *ForkChoice) {
	t.Helper()

	status, err := hc.InsertHeaderChain(chain, time.Now(), forker)
	if status != wantStatus {
		t.Errorf("wrong write status from InsertHeaderChain: got %v, want %v", status, wantStatus)
	}
	// Always verify that the header chain is unbroken
	if err := verifyUnbrokenCanonchain(hc); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("unexpected error from InsertHeaderChain: %v", err)
	}
}

// This test checks status reporting of InsertHeaderChain.
func TestHeaderInsertion(t *testing.T) {
	var (
		db    = rawdb.NewMemoryDatabase()
		gspec = &Genesis{BaseFee: big.NewInt(params.InitialBaseFee), Config: params.AllEthashProtocolChanges}
	)
	gspec.Commit(db, triedb.NewDatabase(db, nil), nil)
	hc, err := NewHeaderChain(db, gspec.Config, ethash.NewFaker(), func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	// chain A: G->A1->A2...A128
	genDb, chainA := makeHeaderChainWithGenesis(gspec, 128, ethash.NewFaker(), 10)
	// chain B: G->A1->B1...B128
	chainB := makeHeaderChain(gspec.Config, chainA[0], 128, ethash.NewFaker(), genDb, 10)

	forker := NewForkChoice(hc, nil)
	// Inserting 64 headers on an empty chain, expecting
	// 1 callbacks, 1 canon-status, 0 sidestatus,
	testInsert(t, hc, chainA[:64], CanonStatTy, nil, forker)

	// Inserting 64 identical headers, expecting
	// 0 callbacks, 0 canon-status, 0 sidestatus,
	testInsert(t, hc, chainA[:64], NonStatTy, nil, forker)

	// Inserting the same some old, some new headers
	// 1 callbacks, 1 canon, 0 side
	testInsert(t, hc, chainA[32:96], CanonStatTy, nil, forker)

	// Inserting side blocks, but not overtaking the canon chain
	testInsert(t, hc, chainB[0:32], SideStatTy, nil, forker)

	// Inserting more side blocks, but we don't have the parent
	testInsert(t, hc, chainB[34:36], NonStatTy, consensus.ErrUnknownAncestor, forker)

	// Inserting more sideblocks, overtaking the canon chain
	testInsert(t, hc, chainB[32:97], CanonStatTy, nil, forker)

	// Inserting more A-headers, taking back the canonicality
	testInsert(t, hc, chainA[90:100], CanonStatTy, nil, forker)

	// And B becomes canon again
	testInsert(t, hc, chainB[97:107], CanonStatTy, nil, forker)

	// And B becomes even longer
	testInsert(t, hc, chainB[107:128], CanonStatTy, nil, forker)
}

// TestHeaderInsertionWritesTd checks that the header-only import path persists
// total difficulty. TD is the fork-choice authority on clique/PoSA chains
// (peerWithHighestTD, ourTD, peerMightServe), so a chain segment that only ever
// arrives as headers must not leave a TD hole.
func TestHeaderInsertionWritesTd(t *testing.T) {
	var (
		db    = rawdb.NewMemoryDatabase()
		gspec = &Genesis{BaseFee: big.NewInt(params.InitialBaseFee), Config: params.AllEthashProtocolChanges}
	)
	genesis := gspec.MustCommit(db, triedb.NewDatabase(db, nil))
	hc, err := NewHeaderChain(db, gspec.Config, ethash.NewFaker(), func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	genesisTd := hc.GetTd(genesis.Hash(), 0)
	if genesisTd == nil {
		t.Fatal("genesis has no total difficulty")
	}
	// chain A: G->A1->A2...A64, chain B forks off A1: A1->B2...B65
	genDb, chainA := makeHeaderChainWithGenesis(gspec, 64, ethash.NewFaker(), 10)
	chainB := makeHeaderChain(gspec.Config, chainA[0], 64, ethash.NewFaker(), genDb, 20)

	// checkTd walks a header run and asserts every entry carries the cumulative
	// difficulty of its own line, starting from base (the TD of its parent).
	checkTd := func(name string, headers []*types.Header, base *big.Int) {
		t.Helper()
		want := new(big.Int).Set(base)
		for _, header := range headers {
			want.Add(want, header.Difficulty)
			got := hc.GetTd(header.Hash(), header.Number.Uint64())
			if got == nil {
				t.Fatalf("%s: missing total difficulty for header #%d", name, header.Number)
			}
			if got.Cmp(want) != 0 {
				t.Fatalf("%s: wrong total difficulty for header #%d: got %v, want %v", name, header.Number, got, want)
			}
		}
	}
	forker := NewForkChoice(hc, nil)
	insert := func(headers []*types.Header) {
		t.Helper()
		if _, err := hc.InsertHeaderChain(headers, time.Now(), forker); err != nil {
			t.Fatalf("failed to insert headers #%d-#%d: %v", headers[0].Number, headers[len(headers)-1].Number, err)
		}
	}
	insert(chainA[:32])
	checkTd("chainA", chainA[:32], genesisTd)

	// Re-importing a fully known segment must leave the TDs intact.
	insert(chainA[:32])
	checkTd("chainA reimport", chainA[:32], genesisTd)

	// An overlapping segment: the running TD has to stay aligned with the block
	// number across the already-known prefix, not restart at the first new header.
	insert(chainA[16:])
	checkTd("chainA extended", chainA, genesisTd)

	// A side fork keeps its own TD line, seeded from the shared ancestor A1.
	insert(chainB[:32])
	checkTd("chainB", chainB[:32], new(big.Int).Add(genesisTd, chainA[0].Difficulty))
}
