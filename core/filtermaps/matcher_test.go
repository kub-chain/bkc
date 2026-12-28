// Copyright 2024 The go-ethereum Authors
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

package filtermaps

import (
	"context"
	crand "crypto/rand"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestMatcher(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(100, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	for i := 0; i < 2000; i++ {
		bhash := ts.chain.canonical[rand.Intn(len(ts.chain.canonical))]
		receipts := ts.chain.receipts[bhash]
		if len(receipts) == 0 {
			continue
		}
		receipt := receipts[rand.Intn(len(receipts))]
		if len(receipt.Logs) == 0 {
			continue
		}
		log := receipt.Logs[rand.Intn(len(receipt.Logs))]
		var ok bool
		addresses := make([]common.Address, rand.Intn(3))
		for i := range addresses {
			crand.Read(addresses[i][:])
		}
		if len(addresses) > 0 {
			addresses[rand.Intn(len(addresses))] = log.Address
			ok = true
		}
		topics := make([][]common.Hash, rand.Intn(len(log.Topics)+1))
		for j := range topics {
			topics[j] = make([]common.Hash, rand.Intn(3))
			for i := range topics[j] {
				crand.Read(topics[j][i][:])
			}
			if len(topics[j]) > 0 {
				topics[j][rand.Intn(len(topics[j]))] = log.Topics[j]
				ok = true
			}
		}
		if !ok {
			continue // cannot search for match-all pattern
		}
		mb := ts.fm.NewMatcherBackend()
		logs, err := GetPotentialMatches(context.Background(), mb, 0, 1000, addresses, topics)
		mb.Close()
		if err != nil {
			t.Fatalf("Log search error: %v", err)
		}
		var found bool
		for _, l := range logs {
			if l == log {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Log search did not return expected log (addresses: %v, topics: %v, expected log: %v)", addresses, topics, *log)
		}
	}
}

// cancelLogBackend cancels the search when the first log is read.
type cancelLogBackend struct {
	MatcherBackend
	cancel context.CancelFunc
	reads  atomic.Int32
}

func (b *cancelLogBackend) GetLogByLvIndex(ctx context.Context, lvIndex uint64) (*types.Log, error) {
	b.cancel()
	b.reads.Add(1)
	return b.MatcherBackend.GetLogByLvIndex(ctx, lvIndex)
}

// cancelRowBackend cancels the search when the first row is read. It reports
// every base row as full, so that the search needs a second mapping layer.
type cancelRowBackend struct {
	MatcherBackend
	cancel   context.CancelFunc
	extReads atomic.Int32
}

func (b *cancelRowBackend) GetFilterMapRows(ctx context.Context, mapIndices []uint32, rowIndex uint32, baseLayerOnly bool) ([]FilterRow, error) {
	b.cancel()
	rows := make([]FilterRow, len(mapIndices))
	if !baseLayerOnly {
		b.extReads.Add(1)
		return rows, nil
	}
	for i := range rows {
		rows[i] = make(FilterRow, b.GetParams().maxRowLength(0))
	}
	return rows, nil
}

// This test checks that a log index search stops when its context is cancelled,
// both while reading logs and between mapping layers.
func TestMatcherCancel(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(100, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	// Search for the addresses of all logs in a few blocks, so that every worker
	// has many logs to read.
	var addresses []common.Address
	for _, bhash := range ts.chain.canonical[:20] {
		for _, receipt := range ts.chain.receipts[bhash] {
			for _, log := range receipt.Logs {
				addresses = append(addresses, log.Address)
			}
		}
	}
	search := func(ctx context.Context, mb MatcherBackend) ([]*types.Log, error) {
		return GetPotentialMatches(ctx, mb, 0, 1000, addresses, nil)
	}
	checkErr := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Errorf("wrong error: got %v, want %v", err, context.Canceled)
		}
	}
	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	logs, err := search(context.Background(), mb)
	if err != nil {
		t.Fatalf("Log search error: %v", err)
	}
	if len(logs) < 20 {
		t.Fatalf("only %d logs match, too few for this test", len(logs))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lb := &cancelLogBackend{MatcherBackend: mb, cancel: cancel}
	_, err = search(ctx, lb)
	checkErr(err)
	// Each of the four workers can be reading one log when the context is cancelled.
	if n := lb.reads.Load(); n > 4 {
		t.Errorf("read %d logs after cancellation, want at most 4", n)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	rb := &cancelRowBackend{MatcherBackend: mb, cancel: cancel}
	_, err = search(ctx, rb)
	checkErr(err)
	if n := rb.extReads.Load(); n != 0 {
		t.Errorf("read rows of the next layer %d times after cancellation", n)
	}
}
