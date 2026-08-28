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
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
)

// capabilityPeer is a Peer that serves nothing; peerMightServe only inspects the
// optional BlockRange/AnnouncedTD methods, never the request methods.
type capabilityPeer struct {
	blockRange *eth.BlockRangeUpdatePacket // returned by BlockRange when hasRange
	hasRange   bool                        // whether to expose BlockRange at all
	td         *big.Int                    // returned by AnnouncedTD when hasTD
	hasTD      bool                        // whether to expose AnnouncedTD at all
}

func (p *capabilityPeer) RequestHeadersByHash(common.Hash, int, int, bool, chan *eth.Response) (*eth.Request, error) {
	panic("peerMightServe must not issue requests")
}

func (p *capabilityPeer) RequestHeadersByNumber(uint64, int, int, bool, chan *eth.Response) (*eth.Request, error) {
	panic("peerMightServe must not issue requests")
}

func (p *capabilityPeer) RequestBodies([]common.Hash, chan *eth.Response) (*eth.Request, error) {
	panic("peerMightServe must not issue requests")
}

func (p *capabilityPeer) RequestReceipts([]common.Hash, []uint64, []uint64, chan *eth.Response) (*eth.Request, error) {
	panic("peerMightServe must not issue requests")
}

// rangeAndTDPeer exposes both optional methods, so a test can assert which one
// takes precedence.
type rangeAndTDPeer struct{ capabilityPeer }

func (p *rangeAndTDPeer) BlockRange() *eth.BlockRangeUpdatePacket { return p.blockRange }
func (p *rangeAndTDPeer) AnnouncedTD() *big.Int                   { return p.td }

// rangeOnlyPeer exposes only the announced range (eth/69+ shape).
type rangeOnlyPeer struct{ capabilityPeer }

func (p *rangeOnlyPeer) BlockRange() *eth.BlockRangeUpdatePacket { return p.blockRange }

// tdOnlyPeer exposes only total difficulty (eth/66 shape: no range on the wire).
type tdOnlyPeer struct{ capabilityPeer }

func (p *tdOnlyPeer) AnnouncedTD() *big.Int { return p.td }

// barePeer exposes neither, standing in for a peer implementation that predates
// both mechanisms.
type barePeer struct{ capabilityPeer }

func rangeOf(latest uint64) *eth.BlockRangeUpdatePacket {
	return &eth.BlockRangeUpdatePacket{
		EarliestBlock:   0,
		LatestBlock:     latest,
		LatestBlockHash: common.Hash{0x01},
		TD:              big.NewInt(int64(latest) * 2),
	}
}

// TestPeerMightServe pins the capability filter that decides whether a peer is
// asked for headers at a given height.
//
// The rule that matters: the announced block range is exact and must win over
// total difficulty. On clique/PoSA difficulty is 1 or 2 per block, so a peer's
// TD exceeds any height once it passes roughly half of it — at which point a
// TD-only check calls every peer capable, hands a peer a request it cannot
// answer, and gets it evicted for replying honestly with an empty batch.
func TestPeerMightServe(t *testing.T) {
	t.Parallel()

	s := &skeleton{} // peerMightServe reads no skeleton state

	tests := []struct {
		name string
		peer Peer
		head uint64
		want bool
	}{
		{
			name: "range well above request",
			peer: &rangeOnlyPeer{capabilityPeer{blockRange: rangeOf(1000)}},
			head: 500,
			want: true,
		},
		{
			name: "range exactly at request is capable",
			peer: &rangeOnlyPeer{capabilityPeer{blockRange: rangeOf(1000)}},
			head: 1000,
			want: true,
		},
		{
			name: "range one below request is not capable",
			peer: &rangeOnlyPeer{capabilityPeer{blockRange: rangeOf(1000)}},
			head: 1001,
			want: false,
		},
		{
			// The regression this filter exists for: TD (2x height) says yes,
			// the range says no. The range must win, or the peer gets a request
			// it cannot serve and is evicted for the empty reply.
			name: "range overrides a TD that would wrongly allow",
			peer: &rangeAndTDPeer{capabilityPeer{
				blockRange: rangeOf(1000),
				td:         big.NewInt(2000),
			}},
			head: 1500,
			want: false,
		},
		{
			// eth/66 shape: no range on the wire, so lastRange stays nil and TD
			// is the only signal available.
			name: "nil range falls back to TD, below request",
			peer: &rangeAndTDPeer{capabilityPeer{
				blockRange: nil,
				td:         big.NewInt(400),
			}},
			head: 500,
			want: false,
		},
		{
			name: "nil range falls back to TD, above request",
			peer: &rangeAndTDPeer{capabilityPeer{
				blockRange: nil,
				td:         big.NewInt(2000),
			}},
			head: 500,
			want: true,
		},
		{
			name: "td only peer, above request",
			peer: &tdOnlyPeer{capabilityPeer{td: big.NewInt(2000)}},
			head: 500,
			want: true,
		},
		{
			// Zero and nil TD both mean "no information". Assume capable so a
			// peer is never excluded on missing data, matching upstream.
			name: "zero TD assumes capable",
			peer: &tdOnlyPeer{capabilityPeer{td: big.NewInt(0)}},
			head: 500,
			want: true,
		},
		{
			name: "nil TD assumes capable",
			peer: &tdOnlyPeer{capabilityPeer{td: nil}},
			head: 500,
			want: true,
		},
		{
			name: "peer exposing neither assumes capable",
			peer: &barePeer{},
			head: 500,
			want: true,
		},
		{
			// A genesis-only node announces a real range with LatestBlock 0. That
			// is data, not absence, and must exclude it from tip requests.
			name: "genesis-only peer announcing zero is not capable",
			peer: &rangeOnlyPeer{capabilityPeer{blockRange: rangeOf(0)}},
			head: 500,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newPeerConnection("test", eth.ETH69, tt.peer, log.New())
			if got := s.peerMightServe(conn, tt.head); got != tt.want {
				t.Fatalf("peerMightServe(head=%d) = %v, want %v", tt.head, got, tt.want)
			}
		})
	}
}
