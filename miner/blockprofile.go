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

import (
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/log"
	client "github.com/influxdata/influxdb1-client/v2"
)

// BBT: phase-metrics — per-block phase-timing writer to a dedicated InfluxDB
// (v1), feeding the "by block" stacked-bar dashboard. This is deliberately
// decoupled from the global --metrics.influxdb push reporter: it emits exactly
// one point per sealed block (not interval aggregates), timestamped with the
// block time so bars line up one-per-slot in Grafana.
//
// The design rule that matters: recording a sample MUST NOT block the sealing
// result loop. record() does a non-blocking send onto a buffered channel and
// drops (counting the drop) when full, so an InfluxDB stall or outage can never
// back-pressure block production. A dedicated goroutine batches and writes.
const (
	blockProfileMeasurement  = "block_production"
	blockProfileChanCap      = 512 // buffered samples; ~8.5 min of 1s blocks of head-room before drop
	blockProfileFlushEvery   = 500 * time.Millisecond
	blockProfileBatchSize    = 64
	blockProfileDefaultDB    = "geth_blockprofile"
	blockProfileWriteTimeout = 5 * time.Second
)

// phaseSample is one sealed block's phase breakdown, queued for async write.
type phaseSample struct {
	number    uint64
	blockTime uint64 // header.Time (unix seconds) — used as the InfluxDB point timestamp
	prepare   time.Duration
	fill      time.Duration
	finalize  time.Duration
	hold      time.Duration // deliberate wait until header.Time (leftover slot headroom, not work)
	signRel   time.Duration // sign + release overshoot past header.Time
	insert    time.Duration
	slack     time.Duration // header.Time - landing time; +ve early, -ve late
	txs       int
	gas       uint64
	deadline  bool // slot-deadline (MECO) cut tx packing short → partial block

	// BBT: cross-node handoff — raw timings that expose slot time lost to the peer
	// handoff (invisible in the phase view because clique clamps header.Time up to
	// wall-clock and zeroes hold when the node is behind schedule).
	parentArrival time.Duration // parent.ReceivedAt - parent.Time: gossip + propagation latency of the peer's parent block
	parentImport  time.Duration // validate+insert time we spent on the peer's parent block (0 = self-sealed parent, no handoff)
}

// blockProfiler writes one InfluxDB point per sealed block on its own goroutine.
type blockProfiler struct {
	ch       chan phaseSample
	client   client.Client
	database string
	tags     map[string]string
	dropped  atomic.Uint64
	wg       sync.WaitGroup
	quit     chan struct{}
}

// newBlockProfiler dials InfluxDB, best-effort creates the target database, and
// starts the writer goroutine. Returns an error only for unrecoverable setup
// problems (bad endpoint, client construction) — transient write failures at
// runtime are logged, not fatal, so a flaky InfluxDB never takes down the node.
func newBlockProfiler(cfg *BlockProfileConfig) (*blockProfiler, error) {
	if cfg == nil || cfg.Endpoint == "" {
		return nil, fmt.Errorf("blockprofile: empty InfluxDB endpoint")
	}
	if _, err := url.ParseRequestURI(cfg.Endpoint); err != nil {
		return nil, fmt.Errorf("blockprofile: invalid InfluxDB endpoint %q: %w", cfg.Endpoint, err)
	}
	c, err := client.NewHTTPClient(client.HTTPConfig{
		Addr:     cfg.Endpoint,
		Username: cfg.Username,
		Password: cfg.Password,
		Timeout:  blockProfileWriteTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("blockprofile: create InfluxDB client: %w", err)
	}
	db := cfg.Database
	if db == "" {
		db = blockProfileDefaultDB
	}
	bp := &blockProfiler{
		ch:       make(chan phaseSample, blockProfileChanCap),
		client:   c,
		database: db,
		tags:     cfg.Tags,
		quit:     make(chan struct{}),
	}
	// Best-effort database creation. Harmless if it already exists or if the
	// user lacks CREATE rights (in which case the DB is assumed pre-created).
	if _, err := c.Query(client.NewQuery(fmt.Sprintf("CREATE DATABASE %q", db), "", "")); err != nil {
		log.Warn("miner/blockprofile: could not create InfluxDB database (assuming it exists)", "db", db, "err", err)
	}
	bp.wg.Add(1)
	go bp.loop()
	log.Info("miner/blockprofile: per-block phase profiling enabled", "endpoint", cfg.Endpoint, "db", db)
	return bp, nil
}

// record queues a sample without blocking. On a full buffer the sample is
// dropped and counted; the count is surfaced periodically in loop().
func (bp *blockProfiler) record(s phaseSample) {
	select {
	case bp.ch <- s:
	default:
		bp.dropped.Add(1)
	}
}

func (bp *blockProfiler) loop() {
	defer bp.wg.Done()
	ticker := time.NewTicker(blockProfileFlushEvery)
	defer ticker.Stop()

	batch := make([]phaseSample, 0, blockProfileBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		bp.write(batch)
		batch = batch[:0]
	}
	for {
		select {
		case s := <-bp.ch:
			batch = append(batch, s)
			if len(batch) >= blockProfileBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
			if d := bp.dropped.Swap(0); d > 0 {
				log.Warn("miner/blockprofile: dropped samples (InfluxDB slow or unreachable?)", "dropped", d)
			}
		case <-bp.quit:
			// Drain whatever is buffered, then flush and exit.
			for {
				select {
				case s := <-bp.ch:
					batch = append(batch, s)
				default:
					flush()
					return
				}
			}
		}
	}
}

func (bp *blockProfiler) write(batch []phaseSample) {
	bps, err := client.NewBatchPoints(client.BatchPointsConfig{Database: bp.database})
	if err != nil {
		log.Warn("miner/blockprofile: create batch points", "err", err)
		return
	}
	for _, s := range batch {
		fields := map[string]interface{}{
			"number":         int64(s.number),
			"prepare_ms":     ms(s.prepare),
			"fill_ms":        ms(s.fill),
			"finalize_ms":    ms(s.finalize),
			"hold_ms":        ms(s.hold),
			"signrel_ms":     ms(s.signRel),
			"insert_ms":      ms(s.insert),
			"slack_ms":       ms(s.slack),
			"total_ms":       ms(s.prepare + s.fill + s.finalize + s.hold + s.signRel + s.insert),
			"txs":            int64(s.txs),
			"gas":            int64(s.gas),
			"deadline_fired": s.deadline,

			// BBT: cross-node handoff — raw timings, see phaseSample comments.
			"parent_arrival_ms": ms(s.parentArrival),
			"parent_import_ms":  ms(s.parentImport),
		}
		// Timestamp = block time (1s-spaced, strictly increasing on clique) so
		// each block is a distinct, evenly-spaced point — the natural x-axis for
		// per-block bars, with no same-timestamp overwrites.
		pt, err := client.NewPoint(blockProfileMeasurement, bp.tags, fields, time.Unix(int64(s.blockTime), 0))
		if err != nil {
			continue
		}
		bps.AddPoint(pt)
	}
	if err := bp.client.Write(bps); err != nil {
		log.Warn("miner/blockprofile: InfluxDB write failed", "points", len(batch), "err", err)
	}
}

// close stops the writer goroutine after a final drain/flush.
func (bp *blockProfiler) close() {
	if bp == nil {
		return
	}
	close(bp.quit)
	bp.wg.Wait()
	bp.client.Close()
}

// ms converts a duration to milliseconds as a float (retains sign for slack).
func ms(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e6 }
