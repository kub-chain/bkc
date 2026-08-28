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

package downloader

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
)

// assignTestPeer is an idle peer for assignTasks routing tests. It announces a
// block range and refuses every request, so executeTask takes its error path and
// unwinds immediately — the test only cares which peer a task was handed to,
// recorded in skeleton.scratchOwners.
type assignTestPeer struct {
	id     string
	latest uint64 // announced head; 0 means announce no range at all
}

func (p *assignTestPeer) BlockRange() *eth.BlockRangeUpdatePacket {
	if p.latest == 0 {
		return nil
	}
	return &eth.BlockRangeUpdatePacket{
		EarliestBlock:   0,
		LatestBlock:     p.latest,
		LatestBlockHash: common.Hash{0x02},
		TD:              new(big.Int).SetUint64(p.latest * 2),
	}
}

// AnnouncedTD mirrors a clique chain at ~2 difficulty per block, which is what
// made total difficulty useless as a capability signal: it exceeds any height
// once the peer passes roughly half of it.
func (p *assignTestPeer) AnnouncedTD() *big.Int {
	return new(big.Int).SetUint64(p.latest * 2)
}

var errAssignTestNoServe = errors.New("assign test peer serves nothing")

func (p *assignTestPeer) RequestHeadersByHash(common.Hash, int, int, bool, chan *eth.Response) (*eth.Request, error) {
	return nil, errAssignTestNoServe
}

func (p *assignTestPeer) RequestHeadersByNumber(uint64, int, int, bool, chan *eth.Response) (*eth.Request, error) {
	return nil, errAssignTestNoServe
}

func (p *assignTestPeer) RequestBodies([]common.Hash, chan *eth.Response) (*eth.Request, error) {
	return nil, errAssignTestNoServe
}

func (p *assignTestPeer) RequestReceipts([]common.Hash, []uint64, []uint64, chan *eth.Response) (*eth.Request, error) {
	return nil, errAssignTestNoServe
}

// newAssignTestSkeleton builds the minimum skeleton state assignTasks reads:
// an idle peer set, an all-unowned scratch space and a head to work back from.
func newAssignTestSkeleton(t *testing.T, head uint64, peers ...*assignTestPeer) *skeleton {
	t.Helper()

	set := newPeerSet()
	idles := make(map[string]*peerConnection, len(peers))
	for _, p := range peers {
		conn := newPeerConnection(p.id, eth.ETH69, p, log.New("id", p.id))
		if err := set.Register(conn); err != nil {
			t.Fatalf("registering peer %s: %v", p.id, err)
		}
		idles[p.id] = set.peers[p.id]
	}
	return &skeleton{
		peers:         set,
		idles:         idles,
		requests:      make(map[uint64]*headerRequest),
		scratchOwners: make([]string, scratchHeaders/requestHeaders),
		scratchHead:   head,
	}
}

// TestAssignTasksSkipsPeersThatCannotServe covers the routing rule that keeps a
// far-behind peer out of tip requests.
//
// The scratch space is 256 task slots wide, and tasks are handed out one per
// idle peer per round. So a second peer is only ever asked for headers when two
// or more slots are unowned in the same round — which is why this fault stayed
// invisible for twelve hours on a live node before firing, and why observing a
// running node is a poor way to test it. Driving assignTasks directly makes it
// deterministic.
//
// With the capability check, a peer whose announced head is below the requested
// height is skipped and the slot is left unassigned for a later, lower region.
// Without it (the pre-fix shape, which took idlers.peers[0] unconditionally) the
// behind peer receives a request it can only answer with an empty batch — and an
// empty batch was treated as a protocol fault, so it got evicted for answering
// honestly, reconnected, and repeated.
func TestAssignTasksSkipsPeersThatCannotServe(t *testing.T) {
	t.Parallel()

	const head = 5_000_000

	// "atTip" can serve the head; "behind" is 4.99M blocks short of it, but its
	// clique-shaped TD (2x height) still exceeds the requested height, so a
	// TD-based check would wrongly call it capable.
	atTip := &assignTestPeer{id: "atTip", latest: head}
	behind := &assignTestPeer{id: "behind", latest: 10_000}

	s := newAssignTestSkeleton(t, head, atTip, behind)

	// Buffered so executeTask's revert path never blocks on an absent reader.
	success := make(chan *headerResponse, len(s.scratchOwners))
	fail := make(chan *headerRequest, len(s.scratchOwners))
	cancel := make(chan struct{})
	defer close(cancel)

	s.assignTasks(success, fail, cancel)

	// Slot 0 is the highest region (head itself) and must go to the peer that
	// can actually serve it.
	if got := s.scratchOwners[0]; got != atTip.id {
		t.Errorf("scratchOwners[0] = %q, want %q", got, atTip.id)
	}

	// The behind peer must not own any slot: every region in this scratch space
	// sits above its announced head.
	for task, owner := range s.scratchOwners {
		if owner == behind.id {
			region := head - uint64(task*requestHeaders)
			t.Errorf("behind peer was assigned task %d (region head %d) despite announcing only %d",
				task, region, behind.latest)
		}
	}
}

// TestAssignTasksUsesEveryCapablePeer guards against over-correcting: peers that
// can serve the requested regions must still be used, one task each per round.
func TestAssignTasksUsesEveryCapablePeer(t *testing.T) {
	t.Parallel()

	const head = 5_000_000

	first := &assignTestPeer{id: "first", latest: head}
	second := &assignTestPeer{id: "second", latest: head}

	s := newAssignTestSkeleton(t, head, first, second)

	success := make(chan *headerResponse, len(s.scratchOwners))
	fail := make(chan *headerRequest, len(s.scratchOwners))
	cancel := make(chan struct{})
	defer close(cancel)

	s.assignTasks(success, fail, cancel)

	assigned := make(map[string]int)
	for _, owner := range s.scratchOwners {
		if owner != "" {
			assigned[owner]++
		}
	}
	if len(assigned) != 2 {
		t.Fatalf("expected both capable peers to receive work, got %v", assigned)
	}
	for id, n := range assigned {
		if n != 1 {
			t.Errorf("peer %s got %d tasks, want exactly 1 per round", id, n)
		}
	}
}

// TestAssignTasksNoCapablePeerLeavesTasksUnassigned pins the behaviour when no
// idle peer can serve any region: nothing is assigned and, critically, no peer
// is handed a request it cannot answer.
func TestAssignTasksNoCapablePeerLeavesTasksUnassigned(t *testing.T) {
	t.Parallel()

	const head = 5_000_000

	behindA := &assignTestPeer{id: "behindA", latest: 1_000}
	behindB := &assignTestPeer{id: "behindB", latest: 2_000}

	s := newAssignTestSkeleton(t, head, behindA, behindB)

	success := make(chan *headerResponse, len(s.scratchOwners))
	fail := make(chan *headerRequest, len(s.scratchOwners))
	cancel := make(chan struct{})
	defer close(cancel)

	s.assignTasks(success, fail, cancel)

	for task, owner := range s.scratchOwners {
		if owner != "" {
			t.Fatalf("task %d assigned to %q, but no idle peer can serve this scratch space", task, owner)
		}
	}
	if len(s.requests) != 0 {
		t.Errorf("in-flight requests = %d, want 0", len(s.requests))
	}
}
