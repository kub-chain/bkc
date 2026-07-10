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

// BBT: phase-metrics — tests for the per-block InfluxDB profiler. They lock two
// contracts: (1) the InfluxDB line-protocol shape the "by block" dashboard
// depends on (measurement + field names), and (2) that record() never blocks
// the sealing loop and drops on a full buffer.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBlockProfilerWritesPoint stands up a fake InfluxDB HTTP endpoint and
// asserts that a recorded sample is written as a block_production point with the
// exact field names and tag the Grafana dashboard queries.
func TestBlockProfilerWritesPoint(t *testing.T) {
	var (
		mu     sync.Mutex
		writes []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/write") {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			writes = append(writes, string(b))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// /query (CREATE DATABASE) and anything else: return an empty OK result.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"results":[{"statement_id":0}]}`))
	}))
	defer srv.Close()

	bp, err := newBlockProfiler(&BlockProfileConfig{
		Endpoint: srv.URL,
		Database: "test",
		Tags:     map[string]string{"node": "t1"},
	})
	if err != nil {
		t.Fatalf("newBlockProfiler: %v", err)
	}

	bp.record(phaseSample{
		number:    42,
		blockTime: 1_700_000_000,
		prepare:   5 * time.Millisecond,
		fill:      800 * time.Millisecond,
		finalize:  3 * time.Millisecond,
		hold:      180 * time.Millisecond,
		signRel:   2 * time.Millisecond,
		insert:    4 * time.Millisecond,
		slack:     8 * time.Millisecond,
		txs:       12,
		gas:       1_000_000,
		deadline:  true,
	})
	// close() drains the buffer and flushes synchronously before returning.
	bp.close()

	mu.Lock()
	body := strings.Join(writes, "\n")
	mu.Unlock()

	if body == "" {
		t.Fatal("no write received by fake InfluxDB")
	}
	// Measurement + tag, integer fields (line protocol suffixes int with 'i'),
	// bool field, and each phase field key the dashboard reads.
	for _, want := range []string{
		"block_production",
		"node=t1",
		"number=42i",
		"txs=12i",
		"gas=1000000i",
		"deadline_fired=true",
		"prepare_ms=", "fill_ms=", "finalize_ms=", "hold_ms=", "signrel_ms=", "insert_ms=", "slack_ms=", "total_ms=",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("write body missing %q\ngot: %s", want, body)
		}
	}
}

// TestBlockProfilerRecordNonBlocking asserts record() never blocks and counts
// drops once the buffer is full (no writer goroutine draining here). This is the
// guarantee that InfluxDB latency can never back-pressure block sealing.
func TestBlockProfilerRecordNonBlocking(t *testing.T) {
	bp := &blockProfiler{
		ch:   make(chan phaseSample, 2),
		quit: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			bp.record(phaseSample{number: uint64(i)})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("record() blocked with a full buffer")
	}
	if bp.dropped.Load() == 0 {
		t.Fatal("expected dropped samples once the buffer filled")
	}
}
