// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package compose

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// DailySpendWindow is the rolling window over which DailySpendLedger
// aggregates process-wide spend (#1275).
const DailySpendWindow = 24 * time.Hour

// dailySpendQueryTimeout bounds rolling 24-hour spend queries when a caller
// supplies a context with no deadline so a stalled DB cannot block hot paths
// indefinitely (#1275).
const (
	dailySpendQueryTimeout    = 5 * time.Second
	syntheticDailyEventIDPref = "daily-spend-"
	facadeSpendEventIDPref    = "facade-spend-"
	maxPendingSpendRecords    = 10_000
	maxPendingFlushBatch      = 64
	maxConsecutiveFlushErrors = 3
)

func withDailySpendQueryTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, dailySpendQueryTimeout)
}

type dailySpendEntry struct {
	at      time.Time
	costUSD float64
}

type pendingDailySpend struct {
	id   uint64
	user string
	sid  string
	rec  eventlog.SpendRecord
}

// DailySpendLedger tracks process-wide rolling 24-hour spend across all
// sessions in a daemon or standalone CLI process (#1275).
//
// When backed by a durable eventlog.SpendStore, Total queries the indexed
// rolling window across every session of app in agent_budget_spend so daily
// spend survives restarts and session eviction. If a durable Append fails
// transiently, the unwritten SpendRecord is retained in an in-memory pending
// buffer, retried on subsequent writes and Total queries, and added into Total
// while unflushed so transient write failures never undercount rolling spend.
// When store is nil (in-memory runs without --session-db), DailySpendLedger
// keeps a thread-safe in-memory rolling 24-hour ledger fed via
// usage.Tracker.SetOnTurn.
type DailySpendLedger struct {
	store          *eventlog.SpendStore
	app            string
	sharedInMemory bool
	flushMu        sync.Mutex
	mu             sync.Mutex
	entries        []dailySpendEntry
	pending        []pendingDailySpend
	nextPendingID  uint64
	pendingCount   atomic.Int64
	nextWriteSeq   atomic.Uint64
	now            func() time.Time
}

type defaultDailyLedgerKey struct {
	store *eventlog.SpendStore
	app   string
}

var (
	defaultDailyLedgersMu sync.Mutex
	defaultDailyLedgers   = map[defaultDailyLedgerKey]*DailySpendLedger{}
)

// defaultDailySpendLedger returns the process-wide default DailySpendLedger
// shared across BuildSessionFactory, BuildSessionResumer, direct ReproduceAgent
// calls, AutoContinueBootScan, and (when store == nil) agent.RunOneShot when
// SessionFactoryDeps.DailySpend is left nil (#1275). Callers that inject an
// explicit deps.DailySpend remain isolated.
func defaultDailySpendLedger(store *eventlog.SpendStore, app string) *DailySpendLedger {
	if app == "" {
		app = spendLedgerApp
	}
	key := defaultDailyLedgerKey{store: store, app: app}
	defaultDailyLedgersMu.Lock()
	defer defaultDailyLedgersMu.Unlock()
	if l, ok := defaultDailyLedgers[key]; ok {
		return l
	}
	l := NewDailySpendLedger(store, app)
	if store == nil {
		l.sharedInMemory = true
	}
	defaultDailyLedgers[key] = l
	return l
}

// lookupDefaultDailySpendLedger returns an already-registered default ledger
// for (store, app) without allocating a new entry. Used by AutoResumer so it
// sees any unflushed pending spend buffered by a live writer on the same store.
func lookupDefaultDailySpendLedger(store *eventlog.SpendStore, app string) *DailySpendLedger {
	if app == "" {
		app = spendLedgerApp
	}
	defaultDailyLedgersMu.Lock()
	defer defaultDailyLedgersMu.Unlock()
	return defaultDailyLedgers[defaultDailyLedgerKey{store: store, app: app}]
}

func resetDefaultDailySpendLedgers() {
	defaultDailyLedgersMu.Lock()
	defaultDailyLedgers = map[defaultDailyLedgerKey]*DailySpendLedger{}
	defaultDailyLedgersMu.Unlock()
}

// NewDailySpendLedger constructs a rolling 24-hour spend ledger scoped to app.
// An empty app defaults to spendLedgerApp ("core-agent"). Passing a nil store
// activates the in-memory rolling 24-hour fallback.
func NewDailySpendLedger(store *eventlog.SpendStore, app string) *DailySpendLedger {
	if app == "" {
		app = spendLedgerApp
	}
	return &DailySpendLedger{
		store: store,
		app:   app,
		now:   time.Now,
	}
}

// WithClock overrides the clock used for rolling 24-hour window bounds.
// Primarily intended for deterministic tests. Passing nil restores time.Now.
func (l *DailySpendLedger) WithClock(now func() time.Time) *DailySpendLedger {
	if l == nil {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	l.mu.Lock()
	l.now = now
	l.mu.Unlock()
	return l
}

func (l *DailySpendLedger) currentTime() time.Time {
	l.mu.Lock()
	fn := l.now
	l.mu.Unlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

// Record appends one billed Turn to the in-memory rolling 24-hour ledger.
// No-op when l is backed by a durable SpendStore (which records turns through
// InstallOnTracker) or when turn.CostUSD <= 0.
func (l *DailySpendLedger) Record(turn usage.Turn) {
	if l == nil || l.store != nil || turn.CostUSD <= 0 {
		return
	}
	if l.sharedInMemory {
		agent.RecordSharedDailySpend(l.app, turn)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	nowFn := l.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	at := turn.At.UTC()
	if at.IsZero() {
		at = now
	}
	cutoff := now.Add(-DailySpendWindow)
	l.pruneLocked(cutoff)
	if !at.Before(cutoff) {
		l.entries = append(l.entries, dailySpendEntry{at: at, costUSD: turn.CostUSD})
	}
}

// Total returns cumulative spend across all sessions in the rolling 24-hour
// window [now-24h, now]. In durable mode, when no failed writes are buffered
// (steady state), it queries SpendStore.FoldSince directly without acquiring
// flushMu so concurrent sessions do not serialize on DB latency. Whenever any
// failed writes are buffered, it holds flushMu across flushPendingLocked,
// SpendStore.FoldSince, and pendingTotalSince so a concurrent flush cannot
// move a record between SQL and the pending buffer mid-read.
func (l *DailySpendLedger) Total(ctx context.Context) (float64, error) {
	if l == nil {
		return 0, nil
	}
	qctx, cancel := withDailySpendQueryTimeout(ctx)
	defer cancel()
	if l.store != nil {
		if l.pendingCount.Load() == 0 {
			cutoff := l.currentTime().Add(-DailySpendWindow)
			st, err := l.store.FoldSince(qctx, l.app, cutoff)
			if err != nil {
				return 0, err
			}
			if l.pendingCount.Load() == 0 {
				return st.Session.CostUSD, nil
			}
		}
		l.flushMu.Lock()
		defer l.flushMu.Unlock()
		l.flushPendingLocked(qctx)
		cutoff := l.currentTime().Add(-DailySpendWindow)
		st, err := l.store.FoldSince(qctx, l.app, cutoff)
		if err != nil {
			return 0, err
		}
		// Adding pendingTotalSince fails conservative (safe toward the cap) if
		// an ambiguous timeout both committed a row and left writes degraded
		// during flushPendingLocked; it self-heals on the next clean flush.
		return st.Session.CostUSD + l.pendingTotalSince(cutoff), nil
	}
	if l.sharedInMemory {
		return agent.SharedDailySpendUSD(l.app), nil
	}
	cutoff := l.currentTime().Add(-DailySpendWindow)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(cutoff)
	var total float64
	for _, e := range l.entries {
		total += e.costUSD
	}
	return total, nil
}

// InstallOnTracker connects tracker to this ledger. When backed by a durable
// SpendStore, it installs the durable turn writer (matching InstallSpendLedger)
// scoped to l.app with retry buffering on transient write errors. When running
// in-memory, it registers l.Record via tracker.SetOnTurn.
func (l *DailySpendLedger) InstallOnTracker(ctx context.Context, tracker *usage.Tracker, user, sid string) {
	if l == nil || tracker == nil {
		return
	}
	if fn := l.turnWriter(ctx, user, sid); fn != nil {
		tracker.SetOnTurn(fn)
	}
}

func (l *DailySpendLedger) turnWriter(ctx context.Context, user, sid string) func(usage.Turn) {
	if l == nil {
		return nil
	}
	if l.store == nil {
		return l.Record
	}
	if ctx == nil {
		ctx = context.Background()
	}
	baseCtx := context.WithoutCancel(ctx)
	return func(turn usage.Turn) {
		writeCtx, cancel := context.WithTimeout(baseCtx, spendLedgerWriteTimeout)
		defer cancel()
		rec := spendRecordFromTurn(turn)
		if rec.At.IsZero() {
			rec.At = l.currentTime()
		}
		if rec.EventID == "" {
			// Synthesize a deterministic per-write dedupe key before the first
			// Append so a retry after an ambiguous write timeout deduplicates
			// cleanly on idx_budget_spend_event. turnFromSpendRecord strips
			// syntheticDailyEventIDPref on restore so restored event-less turns
			// keep Turn.EventID == "" (#1433, #1275).
			rec.EventID = fmt.Sprintf("%s%d-%d-%d", syntheticDailyEventIDPref, os.Getpid(), rec.At.UTC().UnixNano(), l.nextWriteSeq.Add(1))
		}
		// Persist the current charge first so a slow pending backlog cannot
		// exhaust writeCtx before this charge reaches durable storage (#1275).
		if err := l.store.Append(writeCtx, l.app, user, sid, rec); err != nil {
			slog.Warn("compose: spend ledger append failed; buffering pending spend for retry",
				"session", sid, "model", turn.Model, "event_id", rec.EventID, "err", err)
			l.bufferPending(user, sid, rec)
			return
		}
		if l.pendingCount.Load() > 0 && writeCtx.Err() == nil {
			l.flushPending(writeCtx)
		}
	}
}

func (l *DailySpendLedger) bufferPending(user, sid string, rec eventlog.SpendRecord) {
	if rec.EventID == "" {
		at := rec.At
		if at.IsZero() {
			at = l.currentTime()
		}
		rec.EventID = fmt.Sprintf("%s%d-%d-%d", syntheticDailyEventIDPref, os.Getpid(), at.UTC().UnixNano(), l.nextWriteSeq.Add(1))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending) >= maxPendingSpendRecords {
		dropped := l.pending[0]
		l.pending = l.pending[1:]
		slog.Warn("compose: pending daily spend buffer full; dropping oldest record",
			"session", dropped.sid, "cost_usd", dropped.rec.CostUSD, "limit", maxPendingSpendRecords)
	}
	l.nextPendingID++
	l.pending = append(l.pending, pendingDailySpend{
		id:   l.nextPendingID,
		user: user,
		sid:  sid,
		rec:  rec,
	})
	l.pendingCount.Store(int64(len(l.pending)))
}

func (l *DailySpendLedger) flushPending(ctx context.Context) {
	if l == nil || l.store == nil || l.pendingCount.Load() == 0 {
		return
	}
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.flushPendingLocked(ctx)
}

// flushPendingLocked retries buffered writes while the caller holds l.flushMu.
// Strict lock order is l.flushMu -> l.mu; l.mu is never held across store I/O.
// Makes bounded non-head-of-line progress: a record-specific failure is
// retained and rotated to the tail while subsequent writable records continue
// flushing, stopping after maxConsecutiveFlushErrors consecutive errors so a
// full DB outage does not hammer storage.
func (l *DailySpendLedger) flushPendingLocked(ctx context.Context) {
	l.mu.Lock()
	snap := append([]pendingDailySpend(nil), l.pending...)
	l.mu.Unlock()
	if len(snap) == 0 {
		return
	}
	limit := len(snap)
	if limit > maxPendingFlushBatch {
		limit = maxPendingFlushBatch
	}
	flushed := make(map[uint64]bool, limit)
	failed := make(map[uint64]bool)
	consecutiveErrs := 0
	for _, item := range snap[:limit] {
		if err := l.store.Append(ctx, l.app, item.user, item.sid, item.rec); err != nil {
			failed[item.id] = true
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutiveFlushErrors {
				break
			}
			continue
		}
		consecutiveErrs = 0
		flushed[item.id] = true
	}
	if len(flushed) == 0 && len(failed) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := make([]pendingDailySpend, 0, len(l.pending))
	var rotated []pendingDailySpend
	for _, item := range l.pending {
		if flushed[item.id] {
			continue
		}
		if failed[item.id] {
			rotated = append(rotated, item)
			continue
		}
		kept = append(kept, item)
	}
	kept = append(kept, rotated...)
	if len(kept) == 0 {
		l.pending = nil
	} else {
		l.pending = kept
	}
	l.pendingCount.Store(int64(len(l.pending)))
}

// pendingTotalSince sums unflushed buffered spend inside [cutoff, now]. It does
// NOT drop expired records from l.pending so durable spend history is still
// retried by flushPendingLocked once writes recover (#1275).
func (l *DailySpendLedger) pendingTotalSince(cutoff time.Time) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var sum float64
	for _, item := range l.pending {
		if !item.rec.At.IsZero() && item.rec.At.UTC().Before(cutoff) {
			continue
		}
		sum += item.rec.CostUSD
	}
	return sum
}

func (l *DailySpendLedger) pruneLocked(cutoff time.Time) {
	if len(l.entries) == 0 {
		return
	}
	kept := l.entries[:0]
	for _, e := range l.entries {
		if !e.at.Before(cutoff) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		l.entries = nil
		return
	}
	l.entries = kept
}
