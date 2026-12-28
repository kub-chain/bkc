// Copyright 2019 The go-ethereum Authors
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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
)

// This test case is a repro of an annoying bug that took us forever to catch.
// In Clique PoA networks, consecutive blocks might have the same state root (no
// block subsidy, empty block). If a node crashes, the chain ends up losing the
// recent state and needs to regenerate it from blocks already in the database.
// The bug was that processing the block *prior* to an empty one **also
// completes** the empty one, ending up in a known-block error.
func TestReimportMirroredState(t *testing.T) {
	t.Helper()

	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()

	mockContractClient := mock.NewMockContractClient(mockCtl)
	mockContractClient.EXPECT().SetSigner(gomock.Any()).Times(1)
	// Initialize a Clique chain with a single signer
	var (
		db     = rawdb.NewMemoryDatabase()
		key, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		addr   = crypto.PubkeyToAddress(key.PublicKey)
		engine = New(params.AllCliqueProtocolChanges, db, nil, nil)
		signer = new(types.HomesteadSigner)
	)
	genspec := &core.Genesis{
		Config:    params.AllCliqueProtocolChanges,
		ExtraData: make([]byte, extraVanity+common.AddressLength+extraSeal),
		Alloc: map[common.Address]types.Account{
			addr: {Balance: big.NewInt(10000000000000000)},
		},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	copy(genspec.ExtraData[extraVanity:], addr[:])

	// Generate a batch of blocks, each properly signed
	chain, _ := core.NewBlockChain(rawdb.NewMemoryDatabase(), genspec, engine, nil)
	defer chain.Stop()

	_, blocks, _ := core.GenerateChainWithGenesis(genspec, engine, 3, func(i int, block *core.BlockGen) {
		// The chain maker doesn't have access to a chain, so the difficulty will be
		// lets unset (nil). Set it here to the correct value.
		block.SetDifficulty(diffInTurn)

		// We want to simulate an empty middle block, having the same state as the
		// first one. The last is needs a state change again to force a reorg.
		if i != 1 {
			tx, err := types.SignTx(types.NewTransaction(block.TxNonce(addr), common.Address{0x00}, new(big.Int), params.TxGas, block.BaseFee(), nil), signer, key)
			if err != nil {
				panic(err)
			}
			block.AddTxWithChain(chain, tx)
		}
	})
	for i, block := range blocks {
		header := block.Header()
		if i > 0 {
			header.ParentHash = blocks[i-1].Hash()
		}
		header.Extra = make([]byte, extraVanity+extraSeal)
		header.Difficulty = diffInTurn

		sig, _ := crypto.Sign(SealHash(header).Bytes(), key)
		copy(header.Extra[len(header.Extra)-extraSeal:], sig)
		blocks[i] = block.WithSeal(header)
	}
	// Insert the first two blocks and make sure the chain is valid
	db = rawdb.NewMemoryDatabase()
	chain, _ = core.NewBlockChain(db, genspec, engine, nil)
	defer chain.Stop()

	if _, err := chain.InsertChain(blocks[:2]); err != nil {
		t.Fatalf("failed to insert initial blocks: %v", err)
	}
	if head := chain.CurrentBlock().Number.Uint64(); head != 2 {
		t.Fatalf("chain head mismatch: have %d, want %d", head, 2)
	}

	// Simulate a crash by creating a new chain on top of the database, without
	// flushing the dirty states out. Insert the last block, triggering a sidechain
	// reimport.
	chain, _ = core.NewBlockChain(db, genspec, engine, nil)
	defer chain.Stop()

	if _, err := chain.InsertChain(blocks[2:]); err != nil {
		t.Fatalf("failed to insert final block: %v", err)
	}
	if head := chain.CurrentBlock().Number.Uint64(); head != 3 {
		t.Fatalf("chain head mismatch: have %d, want %d", head, 3)
	}
}

func TestSealHash(t *testing.T) {
	have := SealHash(&types.Header{
		Difficulty: new(big.Int),
		Number:     new(big.Int),
		Extra:      make([]byte, 32+65),
		BaseFee:    new(big.Int),
	})
	want := common.HexToHash("0xbd3d1fa43fbc4c5bfcc91b179ec92e2861df3654de60468beb908ff805359e8f")
	if have != want {
		t.Errorf("have %x, want %x", have, want)
	}
}

// baseHeader returns a London-era clique header suitable as a starting point
// for the post-merge field tests below.
func baseHeader() *types.Header {
	return &types.Header{
		Difficulty: new(big.Int),
		Number:     new(big.Int),
		Extra:      make([]byte, 32+65),
		BaseFee:    new(big.Int),
	}
}

// TestSealHashIncludesShanghaiFields verifies that WithdrawalsHash is bound
// into the seal hash. Without this binding, a signer's signature would be
// valid for arbitrary WithdrawalsHash values - a silent fork risk.
func TestSealHashIncludesShanghaiFields(t *testing.T) {
	pre := SealHash(baseHeader())

	h := baseHeader()
	wh := types.EmptyWithdrawalsHash
	h.WithdrawalsHash = &wh
	post := SealHash(h)

	if pre == post {
		t.Fatal("SealHash unchanged after setting WithdrawalsHash: field is not bound into seal hash")
	}

	h2 := baseHeader()
	wh2 := types.EmptyWithdrawalsHash
	h2.WithdrawalsHash = &wh2
	if SealHash(h2) != post {
		t.Error("SealHash not deterministic across equivalent inputs")
	}
}

// TestSealHashIncludesCancunFields verifies BlobGasUsed, ExcessBlobGas, and
// ParentBeaconRoot are all bound into the seal hash.
func TestSealHashIncludesCancunFields(t *testing.T) {
	wh := types.EmptyWithdrawalsHash
	base := baseHeader()
	base.WithdrawalsHash = &wh
	preCancun := SealHash(base)

	// BlobGasUsed
	h1 := baseHeader()
	h1.WithdrawalsHash = &wh
	bgu := uint64(0)
	h1.BlobGasUsed = &bgu
	if SealHash(h1) == preCancun {
		t.Error("SealHash unchanged after setting BlobGasUsed")
	}

	// ExcessBlobGas
	h2 := baseHeader()
	h2.WithdrawalsHash = &wh
	ebg := uint64(0)
	h2.ExcessBlobGas = &ebg
	if SealHash(h2) == preCancun {
		t.Error("SealHash unchanged after setting ExcessBlobGas")
	}

	// ParentBeaconRoot
	h3 := baseHeader()
	h3.WithdrawalsHash = &wh
	var zh common.Hash
	h3.ParentBeaconRoot = &zh
	if SealHash(h3) == preCancun {
		t.Error("SealHash unchanged after setting ParentBeaconRoot")
	}
}

// TestSealHashIncludesPragueFields verifies RequestsHash is bound into the seal
// hash. This guards against the silent-fork bug where miner populates RequestsHash
// post-Prague but clique's seal hash doesn't include it - causing signature
// verification to diverge from header.Hash() across the fork boundary.
func TestSealHashIncludesPragueFields(t *testing.T) {
	wh := types.EmptyWithdrawalsHash
	bgu := uint64(0)
	ebg := uint64(0)
	var pbr common.Hash

	base := baseHeader()
	base.WithdrawalsHash = &wh
	base.BlobGasUsed = &bgu
	base.ExcessBlobGas = &ebg
	base.ParentBeaconRoot = &pbr
	prePrague := SealHash(base)

	h := baseHeader()
	h.WithdrawalsHash = &wh
	h.BlobGasUsed = &bgu
	h.ExcessBlobGas = &ebg
	h.ParentBeaconRoot = &pbr
	rh := types.EmptyRequestsHash
	h.RequestsHash = &rh

	if SealHash(h) == prePrague {
		t.Fatal("SealHash unchanged after setting RequestsHash: silent-fork risk on Prague")
	}
}

// TestSealHashDeterministicAtEachFork builds a header carrying the empty/zero
// values that Prepare populates at each fork boundary and checks that SealHash
// is stable across repeated invocations - signatures must not drift.
func TestSealHashDeterministicAtEachFork(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*types.Header)
	}{
		{"london", func(h *types.Header) {}},
		{"shanghai", func(h *types.Header) {
			wh := types.EmptyWithdrawalsHash
			h.WithdrawalsHash = &wh
		}},
		{"cancun", func(h *types.Header) {
			wh := types.EmptyWithdrawalsHash
			h.WithdrawalsHash = &wh
			h.BlobGasUsed = new(uint64)
			h.ExcessBlobGas = new(uint64)
			h.ParentBeaconRoot = &common.Hash{}
		}},
		{"prague", func(h *types.Header) {
			wh := types.EmptyWithdrawalsHash
			h.WithdrawalsHash = &wh
			h.BlobGasUsed = new(uint64)
			h.ExcessBlobGas = new(uint64)
			h.ParentBeaconRoot = &common.Hash{}
			rh := types.EmptyRequestsHash
			h.RequestsHash = &rh
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h1 := baseHeader()
			h2 := baseHeader()
			c.setup(h1)
			c.setup(h2)
			if SealHash(h1) != SealHash(h2) {
				t.Errorf("%s: SealHash not deterministic for equivalent inputs", c.name)
			}
		})
	}
}

// stubChain is the smallest ChainHeaderReader carrying a chain config, enough to
// walk verifyHeader past its future-timestamp check.
type stubChain struct {
	config *params.ChainConfig
}

func (s *stubChain) Config() *params.ChainConfig                 { return s.config }
func (s *stubChain) CurrentHeader() *types.Header                { return nil }
func (s *stubChain) GetHeader(common.Hash, uint64) *types.Header { return nil }
func (s *stubChain) GetHeaderByNumber(uint64) *types.Header      { return nil }
func (s *stubChain) GetHeaderByHash(common.Hash) *types.Header   { return nil }
func (s *stubChain) GetTd(common.Hash, uint64) *big.Int          { return nil }

// zurichConfig returns a Clique config whose Zurich fork installs period at forkBlock.
func zurichConfig(period uint64, forkBlock int64) *params.ChainConfig {
	return &params.ChainConfig{
		ChainID:     big.NewInt(25925),
		Clique:      &params.CliqueConfig{Period: 3, Epoch: 200, Span: 200},
		ZurichBlock: &params.ZurichConfig{Block: big.NewInt(forkBlock), Period: period},
	}
}

// TestVerifyHeaderFutureDrift pins the tolerated clock drift: a header up to a
// second ahead of the local clock gets past the future check, two seconds ahead
// is still rejected.
func TestVerifyHeaderFutureDrift(t *testing.T) {
	config := zurichConfig(1, 0)
	engine := New(config, rawdb.NewMemoryDatabase(), nil, nil)
	chain := &stubChain{config: config}

	for _, tt := range []struct {
		offset int64
		want   bool // whether ErrFutureBlock is expected
	}{
		{offset: -1, want: false},
		{offset: 0, want: false},
		{offset: 1, want: false},
		{offset: 2, want: true},
		{offset: 3600, want: true},
	} {
		header := &types.Header{
			Number:     big.NewInt(10),
			Difficulty: new(big.Int),
			Extra:      make([]byte, extraVanity+extraSeal),
			Time:       uint64(time.Now().Unix() + tt.offset),
		}
		err := engine.verifyHeader(chain, header, nil)
		if have := errors.Is(err, consensus.ErrFutureBlock); have != tt.want {
			t.Errorf("drift %+ds: future block %v, want %v (err %v)", tt.offset, have, tt.want, err)
		}
	}
}

// TestHasStrictSeal checks the form of the seal: the one the signer produces is
// strict, the one with s in the upper half of the curve order is not.
func TestHasStrictSeal(t *testing.T) {
	key, _ := crypto.GenerateKey()
	for i := int64(1); i <= 20; i++ {
		header := &types.Header{Number: big.NewInt(i), Difficulty: big.NewInt(2), Extra: make([]byte, extraVanity+extraSeal)}
		sig, err := crypto.Sign(SealHash(header).Bytes(), key)
		if err != nil {
			t.Fatal(err)
		}
		copy(header.Extra[extraVanity:], sig)
		if !HasStrictSeal(header) {
			t.Fatalf("block %d: seal of the signer not strict", i)
		}
		s := header.Extra[extraVanity+32 : extraVanity+64]
		new(big.Int).Sub(crypto.S256().Params().N, new(big.Int).SetBytes(s)).FillBytes(s)
		if HasStrictSeal(header) {
			t.Fatalf("block %d: seal with s in the upper half strict", i)
		}
	}
	// The boundary, and a header without room for a seal.
	header := &types.Header{Extra: make([]byte, extraVanity+extraSeal)}
	s := header.Extra[extraVanity+32 : extraVanity+64]
	secp256k1HalfN.FillBytes(s)
	if !HasStrictSeal(header) {
		t.Error("s of half the curve order not strict")
	}
	new(big.Int).Add(secp256k1HalfN, big.NewInt(1)).FillBytes(s)
	if HasStrictSeal(header) {
		t.Error("s just above half the curve order strict")
	}
	if !HasStrictSeal(&types.Header{Extra: make([]byte, extraSeal-1)}) {
		t.Error("header without a seal not left to header verification")
	}
}
