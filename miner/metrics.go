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
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

// BBT: phase-metrics — per-phase block-production timing instruments.
//
// These decompose one block's production slot into the phases drawn in the
// block-production diagram:
//
//	b(n-1).timestamp ── prepare ── fill (ends at MECO) ── finalize ── signrel + hold(wait) ── insert ──→ b(n).timestamp
//
// The old single "seal" window is split into two: signrel (sign + release
// overshoot past header.Time) and hold (the deliberate wait until header.Time —
// the slot's leftover headroom, not work). See recordBlockPhases for how the
// split is derived miner-side.
//
// They are registered on the default registry, so the standard --metrics
// exporters (InfluxDB push, Prometheus scrape) pick them up automatically with
// no extra wiring — same mechanism as the chain/* timers in core/blockchain.go.
//
// ResettingTimers give per-interval percentiles (p50/p95/max), which is the
// right shape for aggregate trend panels and alerting (e.g. "finalize p95
// approaching DelayLeftOver"). They are NOT sufficient for the per-block stacked
// bars — a 1s block against any realistic scrape/push interval aliases — so the
// per-block breakdown is emitted separately (see the per-block sink). Updating a
// registered metric is a no-op unless metrics are enabled, so these are safe to
// always populate on the sealing path.
var (
	// phasePrepareTimer measures prepareWork: building the block header.
	phasePrepareTimer = metrics.NewRegisteredResettingTimer("miner/phase/prepare", nil)
	// phaseFillTimer measures fillTransactions: applying user transactions
	// (the phase the slot-deadline / MECO timer bounds).
	phaseFillTimer = metrics.NewRegisteredResettingTimer("miner/phase/fill", nil)
	// phaseFinalizeTimer measures FinalizeAndAssemble: system transactions and
	// block assembly (the "Sys Tx" segment).
	phaseFinalizeTimer = metrics.NewRegisteredResettingTimer("miner/phase/finalize", nil)
	// phaseHoldTimer measures the hold: the deliberate wait until header.Time
	// (the slot's leftover headroom). Large = healthy slack; approaching zero =
	// the chain is running hot against the slot. This is idle wait, not work.
	phaseHoldTimer = metrics.NewRegisteredResettingTimer("miner/phase/hold", nil)
	// phaseSignRelTimer measures the sign + release overshoot past header.Time
	// (engine signing plus goroutine/channel scheduling). Small and roughly
	// constant with a local keystore; grows with a remote/HSM signer.
	phaseSignRelTimer = metrics.NewRegisteredResettingTimer("miner/phase/signrel", nil)
	// phaseInsertTimer measures InsertChain: writing the sealed block to disk
	// (the "DB Insert" segment).
	phaseInsertTimer = metrics.NewRegisteredResettingTimer("miner/phase/insert", nil)

	// deadlineFiredMeter counts blocks whose transaction packing was cut short
	// by the slot-deadline timer (MECO reached — a partial block shipped on
	// time). Its rate is the fraction of blocks running hot against the slot.
	deadlineFiredMeter = metrics.NewRegisteredMeter("miner/deadline/fired", nil)

	// slackGauge holds, in nanoseconds, the most recent block's remaining slot
	// slack: header.Time - (moment the block finished inserting). Positive means
	// the block landed with room to spare; negative means it landed late and has
	// eaten into the next slot's budget. This is the single scalar an operator
	// watches to know whether block production is keeping up with the schedule.
	slackGauge = metrics.NewRegisteredGauge("miner/slack", nil)
)

// recordBlockPhases feeds one sealed block's phase durations into the aggregate
// instruments. hold is the deliberate wait until header.Time (leftover slot
// headroom) and signRel is the sign + release overshoot past header.Time;
// insert is the InsertChain (DB write) time; the build-side phases come from the
// task. slack is header.Time minus the moment the block finished landing
// (positive = landed early, negative = landed late).
//
// This is the aggregate (Prometheus/InfluxDB interval) layer only. It is
// deliberately cheap and lock-free — updating a registered metric is a no-op
// when metrics are disabled — so it is safe to call unconditionally on the
// sealing result path. The per-block stacked-bar breakdown, which the interval
// reporters cannot represent, is emitted separately.
//
// BBT: phase-metrics
func (w *worker) recordBlockPhases(block *types.Block, p phaseTimings, hold, signRel, insert, slack time.Duration) {
	phasePrepareTimer.Update(p.prepare)
	phaseFillTimer.Update(p.fill)
	phaseFinalizeTimer.Update(p.finalize)
	phaseHoldTimer.Update(hold)
	phaseSignRelTimer.Update(signRel)
	phaseInsertTimer.Update(insert)
	if p.deadlineFired {
		deadlineFiredMeter.Mark(1)
	}
	slackGauge.Update(slack.Nanoseconds())
}
