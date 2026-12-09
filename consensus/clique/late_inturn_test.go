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
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/mock"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/golang/mock/gomock"
)

// canonicalStub is a stubChain whose GetHeaderByNumber answers from a map, so the
// late in-turn wait can be driven without a database.
type canonicalStub struct {
	stubChain
	mu      sync.Mutex
	headers map[uint64]*types.Header
}

func (s *canonicalStub) GetHeaderByNumber(number uint64) *types.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[number]
}

func (s *canonicalStub) insert(h *types.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headers[h.Number.Uint64()] = h
}

func TestWaitForCompetingBlock(t *testing.T) {
	block := &types.Header{Number: big.NewInt(7)}
	newChain := func() *canonicalStub { return &canonicalStub{headers: make(map[uint64]*types.Header)} }

	// A block already at the height is reported without waiting.
	chain := newChain()
	chain.insert(block)
	start := time.Now()
	if found, stopped := waitForCompetingBlock(chain, 7, start.Add(time.Second), time.Millisecond, nil); !found || stopped {
		t.Fatalf("existing block: found %v stopped %v", found, stopped)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("existing block took %v to report", time.Since(start))
	}
	// A block that lands during the wait ends it early.
	chain = newChain()
	go func() { time.Sleep(50 * time.Millisecond); chain.insert(block) }()
	start = time.Now()
	if found, stopped := waitForCompetingBlock(chain, 7, start.Add(2*time.Second), time.Millisecond, nil); !found || stopped {
		t.Fatalf("arriving block: found %v stopped %v", found, stopped)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("arriving block took %v, should return shortly after it lands", elapsed)
	}
	// Nothing arrives: the wait runs to the deadline and reports no block.
	chain = newChain()
	start = time.Now()
	if found, stopped := waitForCompetingBlock(chain, 7, start.Add(100*time.Millisecond), time.Millisecond, nil); found || stopped {
		t.Fatalf("no block: found %v stopped %v", found, stopped)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("no block: returned after %v, before the deadline", elapsed)
	}
	// Closing stop aborts the wait.
	chain = newChain()
	stop := make(chan struct{})
	go func() { time.Sleep(20 * time.Millisecond); close(stop) }()
	if found, stopped := waitForCompetingBlock(chain, 7, time.Now().Add(2*time.Second), time.Millisecond, stop); found || !stopped {
		t.Fatalf("stop: found %v stopped %v", found, stopped)
	}
}

// TestPreviousBlockSlashedSpanFirst pins the span-boundary rule: before Zurich the
// first block of a span never carries the penalty, from Zurich it does, and the
// in-turn signer of the super-node block at the span end is read from the
// snapshot before it (the snapshot at the parent already holds the next set).
func TestPreviousBlockSlashedSpanFirst(t *testing.T) {
	var (
		superNode    = common.HexToAddress("0x6018C95D016174aE3b721a2DFbd6065802716B53")
		slashManager = common.HexToAddress("0x11801b12411ffaa13bcd8ba69a4ea2e0f97439e4")
		oldSet       = []common.Address{{0xa1}, {0xa2}, {0xa3}}
		newSet       = []common.Address{{0xb1}, {0xb2}}
		grandHash    = common.HexToHash("0x01")
		span         = uint64(50)
	)
	for _, tt := range []struct {
		name        string
		zurichBlock int64
		number      uint64 // block being prepared
		wantSigner  common.Address
		wantPenalty bool
	}{
		{"span-first before Zurich", 1_000_000, 100, common.Address{}, false},
		{"span-first from Zurich", 0, 100, oldSet[99%3], true},
		{"mid-span from Zurich", 0, 101, newSet[100%2], true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := &params.ChainConfig{
				ChainID:         big.NewInt(12123),
				ChaophrayaBlock: big.NewInt(0),
				BaselBlock:      &params.BaselConfig{Block: big.NewInt(0), Period: 2, SuperNode: superNode},
				ZurichBlock:     &params.ZurichConfig{Block: big.NewInt(tt.zurichBlock), Period: 1},
				Clique:          &params.CliqueConfig{Period: 3, Epoch: 300, Span: span},
			}
			ctrl := gomock.NewController(t)
			client := mock.NewMockContractClient(ctrl)
			engine := New(config, rawdb.NewMemoryDatabase(), nil, client)
			chain := &stubChain{config: config}

			parentNumber := tt.number - 1
			parent := &types.Header{
				Number:     new(big.Int).SetUint64(parentNumber),
				ParentHash: grandHash,
				Coinbase:   superNode,
				Difficulty: new(big.Int).Set(diffNoTurn),
				Time:       1_000_000,
			}
			header := &types.Header{Number: new(big.Int).SetUint64(tt.number), ParentHash: parent.Hash()}

			// Snapshot at the parent: at a span end it already carries the next set.
			snap := newSnapshot(config, engine.signatures, parentNumber, parent.Hash(), nil)
			snap.Validators = newSet
			snap.SystemContracts = ctypes.SystemContracts{SuperNode: superNode, SlashManager: slashManager}
			// Snapshot before the parent, with the set the parent's span was sealed by.
			grand := newSnapshot(config, engine.signatures, parentNumber-1, grandHash, nil)
			grand.Validators = oldSet
			grand.SystemContracts = snap.SystemContracts
			engine.recents.Add(grandHash, grand)

			if tt.wantPenalty {
				spanNumber := big.NewInt(2)
				client.EXPECT().GetCurrentSpan(gomock.Any(), header, config.Clique.ValidatorContract).Return(spanNumber, nil)
				client.EXPECT().IsSlashed(slashManager, chain, tt.wantSigner, spanNumber, parent).Return(false, nil)
			}
			penalty, err := engine.isPreviousBlockSlashed(chain, snap, parent, header)
			if err != nil {
				t.Fatalf("isPreviousBlockSlashed: %v", err)
			}
			if penalty != tt.wantPenalty {
				t.Fatalf("penalty %v, want %v", penalty, tt.wantPenalty)
			}
		})
	}
}
