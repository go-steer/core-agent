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

package eventlog

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"google.golang.org/adk/v2/session"
	"gorm.io/gorm"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
)

func TestSpendStoreFoldSince_Rolling24hAcrossSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := openSpendStore(t)

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	west := time.FixedZone("UTC-5", -5*3600)

	// Inside the 24h window across multiple users, sessions, sub-sessions,
	// and a non-UTC timezone instant.
	inside := []struct {
		user, sid string
		rec       SpendRecord
	}{
		{"alice", "sess-a", SpendRecord{EventID: "ev-a1", Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 12.50, At: now.Add(-2 * time.Hour)}},
		// Exact duplicate EventID must be deduplicated idempotently.
		{"alice", "sess-a", SpendRecord{EventID: "ev-a1", Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 12.50, At: now.Add(-2 * time.Hour)}},
		{"bob", "sess-b", SpendRecord{EventID: "ev-b1", Author: "claude-opus-4-6", Tokens: 2000, CostUSD: 17.50, At: now.Add(-1 * time.Hour).In(west)}},
		{"alice", "sess-a:sub:worker:1", SpendRecord{EventID: "ev-sub1", Author: "gemini-2.5-flash", Tokens: 500, CostUSD: 5.00, At: since}},
	}
	for i, tc := range inside {
		if err := s.Append(ctx, spendTestApp, tc.user, tc.sid, tc.rec); err != nil {
			t.Fatalf("Append inside[%d]: %v", i, err)
		}
	}

	// Excluded: strictly older than 24h, and another app inside 24h.
	excluded := []struct {
		app, user, sid string
		rec            SpendRecord
	}{
		{spendTestApp, "alice", "sess-old-1", SpendRecord{Author: "gemini-2.5-pro", Tokens: 9000, CostUSD: 40.00, At: since.Add(-time.Second)}},
		{spendTestApp, "bob", "sess-old-2", SpendRecord{Author: "claude-opus-4-6", Tokens: 9000, CostUSD: 60.00, At: now.Add(-48 * time.Hour)}},
		{"other-app", "alice", "sess-other-app", SpendRecord{Author: "gemini-2.5-pro", Tokens: 9000, CostUSD: 99.00, At: now.Add(-10 * time.Minute)}},
	}
	for i, tc := range excluded {
		if err := s.Append(ctx, tc.app, tc.user, tc.sid, tc.rec); err != nil {
			t.Fatalf("Append excluded[%d]: %v", i, err)
		}
	}

	st, err := s.FoldSince(ctx, spendTestApp, since)
	if err != nil {
		t.Fatalf("FoldSince: %v", err)
	}
	// 12.50 + 17.50 + 5.00 = 35.00 across 3 unique calls.
	if !sameUSD(st.Session.CostUSD, 35.00) || st.Session.Calls != 3 || st.Session.Tokens != 3500 {
		t.Fatalf("FoldSince session = %+v, want $35.00 / 3 calls / 3500 tokens", st.Session)
	}
	if !sameUSD(st.ByAuthor["claude-opus-4-6"].CostUSD, 17.50) {
		t.Errorf("ByAuthor[claude-opus-4-6] = %+v, want $17.50", st.ByAuthor["claude-opus-4-6"])
	}

	// Nil receiver is inert; empty app folds to zero; zero since folds all rows for app.
	var nilStore *SpendStore
	if nilSt, err := nilStore.FoldSince(ctx, spendTestApp, since); err != nil || nilSt.Session != (SpendTotals{}) {
		t.Errorf("nil FoldSince = (%+v, %v), want zero and nil", nilSt, err)
	}
	if emptySt, err := s.FoldSince(ctx, "", since); err != nil || emptySt.Session != (SpendTotals{}) {
		t.Errorf("FoldSince empty app = (%+v, %v), want zero and nil", emptySt, err)
	}
	if allSt, err := s.FoldSince(ctx, spendTestApp, time.Time{}); err != nil || !sameUSD(allSt.Session.CostUSD, 135.00) {
		t.Errorf("FoldSince zero since = (%+v, %v), want $135.00", allSt, err)
	}
}

func TestSpendStoreFoldSince_LegacyBackfillAndRollingUpgrade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, db := openSpendStore(t)

	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)

	// Simulate legacy pre-#1275 rows with at_unix_nano = 0.
	if err := db.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		spendTestApp, "alice", "legacy-recent", "gemini-2.5-pro", 1000, 11.25, false, now.Add(-3*time.Hour),
	).Error; err != nil {
		t.Fatalf("insert legacy recent row: %v", err)
	}
	if err := db.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		spendTestApp, "alice", "legacy-old", "gemini-2.5-pro", 1000, 77.00, false, now.Add(-30*time.Hour),
	).Error; err != nil {
		t.Fatalf("insert legacy old row: %v", err)
	}

	// Rolling-upgrade query BEFORE backfill still counts legacy-recent and excludes legacy-old.
	stBefore, err := s.FoldSince(ctx, spendTestApp, since)
	if err != nil {
		t.Fatalf("FoldSince before backfill: %v", err)
	}
	if !sameUSD(stBefore.Session.CostUSD, 11.25) || stBefore.Session.Calls != 1 {
		t.Fatalf("FoldSince before backfill = %+v, want $11.25 / 1 call", stBefore.Session)
	}

	// Reopening runs backfillSpendAtUnixNano once.
	reopened, err := NewSpendStore(ctx, db)
	if err != nil {
		t.Fatalf("NewSpendStore (backfill): %v", err)
	}
	var zeroCount int64
	if err := db.WithContext(ctx).Model(&budgetSpendRow{}).Where("at_unix_nano = 0").Count(&zeroCount).Error; err != nil {
		t.Fatalf("count unbackfilled rows: %v", err)
	}
	if zeroCount != 0 {
		t.Fatalf("at_unix_nano = 0 rows remaining after backfill = %d, want 0", zeroCount)
	}

	stAfter, err := reopened.FoldSince(ctx, spendTestApp, since)
	if err != nil {
		t.Fatalf("FoldSince after backfill: %v", err)
	}
	if !sameUSD(stAfter.Session.CostUSD, 11.25) || stAfter.Session.Calls != 1 {
		t.Fatalf("FoldSince after backfill = %+v, want $11.25 / 1 call", stAfter.Session)
	}
}

func TestGuardrailStore_DailyBudgetExtensionAndDualResetEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "guardrail.db")))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	created, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: spendTestApp, UserID: spendTestUser, SessionID: spendTestSID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := h.Guardrail.AddDailyBudgetExtension(ctx, spendTestApp, spendTestUser, spendTestSID, 15.0); err != nil {
		t.Fatalf("AddDailyBudgetExtension: %v", err)
	}

	// A single reset event carrying BOTH session and daily budget raises
	// must apply both atomically (last_event_id dedup must not swallow daily).
	resetEv := wire.NewGuardrailResetAuditEventWithDaily("ops@example.com", []string{wire.GuardrailCostCeiling}, 5.0, 10.0)
	resetEv.ID = "ev-dual-reset"
	if err := h.Service.AppendEvent(ctx, created.Session, resetEv); err != nil {
		t.Fatalf("AppendEvent dual reset: %v", err)
	}
	// Replay of the same dual event must be a no-op via last_event_id dedup.
	if err := applyGuardrailEventOnDB(h.DB.WithContext(ctx), created.Session, resetEv); err != nil {
		t.Fatalf("applyGuardrailEventOnDB dual reset replay: %v", err)
	}

	st, err := h.Guardrail.Load(ctx, spendTestApp, spendTestUser, spendTestSID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !sameUSD(st.BudgetExtensionUSD, 5.0) {
		t.Errorf("BudgetExtensionUSD = %v, want 5.0", st.BudgetExtensionUSD)
	}
	if !sameUSD(st.DailyBudgetExtensionUSD, 25.0) {
		t.Errorf("DailyBudgetExtensionUSD = %v, want 25.0 (15.0 + 10.0)", st.DailyBudgetExtensionUSD)
	}
}

func TestSpendStoreFoldSince_LegacyOffsetsFilteredByInstant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, db := openSpendStore(t)

	// sinceUTC = 2026-11-30 12:00:00Z.
	// - Row A: "2026-11-30 08:00:00-05:00" == 13:00:00Z -> INSIDE window,
	//   even though lexically "08:00:00" < "12:00:00".
	// - Row B: "2026-11-30 16:00:00+05:00" == 11:00:00Z -> OUTSIDE window,
	//   even though lexically "16:00:00" > "12:00:00".
	sinceUTC := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	west := time.FixedZone("UTC-5", -5*3600)
	east := time.FixedZone("UTC+5", 5*3600)

	if err := db.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		spendTestApp, "alice", "legacy-west", "gemini-2.5-pro", 500, 14.00, false, time.Date(2026, 11, 30, 8, 0, 0, 0, west),
	).Error; err != nil {
		t.Fatalf("insert legacy west row: %v", err)
	}
	if err := db.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		spendTestApp, "alice", "legacy-east", "gemini-2.5-pro", 500, 33.00, false, time.Date(2026, 11, 30, 16, 0, 0, 0, east),
	).Error; err != nil {
		t.Fatalf("insert legacy east row: %v", err)
	}

	st, err := s.FoldSince(ctx, spendTestApp, sinceUTC)
	if err != nil {
		t.Fatalf("FoldSince: %v", err)
	}
	if !sameUSD(st.Session.CostUSD, 14.00) || st.Session.Calls != 1 {
		t.Fatalf("FoldSince legacy offset rows = %+v, want $14.00 / 1 call (include UTC-5 08:00=13:00Z, exclude UTC+5 16:00=11:00Z)", st.Session)
	}
}

func TestSpendStoreFoldSince_SurvivesSessionDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "delete-spend.db")))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	rootSID := "s-del-cap"
	childSID := rootSID + ":sub:worker:1"
	for _, sid := range []string{rootSID, childSID} {
		if _, err := h.Service.Create(ctx, &session.CreateRequest{
			AppName: spendTestApp, UserID: spendTestUser, SessionID: sid,
		}); err != nil {
			t.Fatalf("Create %s: %v", sid, err)
		}
	}
	if err := h.Spend.Append(ctx, spendTestApp, spendTestUser, rootSID, SpendRecord{
		EventID: "ev-root-1", Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 30.0, At: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("Append root: %v", err)
	}
	if err := h.Spend.Append(ctx, spendTestApp, spendTestUser, childSID, SpendRecord{
		EventID: "ev-child-1", Author: "gemini-2.5-flash", Tokens: 500, CostUSD: 19.0, At: now.Add(-30 * time.Minute),
	}); err != nil {
		t.Fatalf("Append child: %v", err)
	}

	// Delete the session tree (must not reset rolling 24h cap!).
	if err := h.Service.Delete(ctx, &session.DeleteRequest{
		AppName: spendTestApp, UserID: spendTestUser, SessionID: rootSID,
	}); err != nil {
		t.Fatalf("Service.Delete: %v", err)
	}

	// Per-session queries return empty.
	if st, err := h.Spend.FoldTree(ctx, spendTestApp, spendTestUser, rootSID); err != nil || st.Session.Calls != 0 {
		t.Fatalf("FoldTree after delete = (%+v, %v), want 0 calls", st.Session, err)
	}
	if hist, err := h.Spend.HistoryTree(ctx, spendTestApp, spendTestUser, rootSID); err != nil || len(hist) != 0 {
		t.Fatalf("HistoryTree after delete = (%d rows, %v), want 0", len(hist), err)
	}

	// Process-wide FoldSince inside 24h still includes the $49 spend!
	st24h, err := h.Spend.FoldSince(ctx, spendTestApp, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("FoldSince after delete: %v", err)
	}
	if !sameUSD(st24h.Session.CostUSD, 49.0) || st24h.Session.Calls != 2 {
		t.Fatalf("FoldSince after delete = %+v, want $49.00 / 2 calls", st24h.Session)
	}

	// Retrying the deleted session's already-committed EventID (e.g. a buffered
	// retry after an ambiguous write timeout) must deduplicate against the
	// detached row: no resurrection in HistoryTree and no double-count in FoldSince.
	if err := h.Spend.Append(ctx, spendTestApp, spendTestUser, rootSID, SpendRecord{
		EventID: "ev-root-1", Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 30.0, At: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("Append buffered retry of deleted session EventID: %v", err)
	}
	if hist, err := h.Spend.HistoryTree(ctx, spendTestApp, spendTestUser, rootSID); err != nil || len(hist) != 0 {
		t.Fatalf("HistoryTree after retry of deleted EventID = (%d rows, %v), want 0 (must not reattach)", len(hist), err)
	}
	stAfterRetry, err := h.Spend.FoldSince(ctx, spendTestApp, now.Add(-24*time.Hour))
	if err != nil || !sameUSD(stAfterRetry.Session.CostUSD, 49.0) || stAfterRetry.Session.Calls != 2 {
		t.Fatalf("FoldSince after retry of deleted EventID = (%+v, %v), want $49.00 / 2 calls (no double-count)", stAfterRetry.Session, err)
	}

	// Recreating the same session ID with a fresh EventID succeeds cleanly and
	// does not collide with the detached rows.
	if err := h.Spend.Append(ctx, spendTestApp, spendTestUser, rootSID, SpendRecord{
		EventID: "ev-root-2", Author: "gemini-2.5-pro", Tokens: 100, CostUSD: 2.0, At: now,
	}); err != nil {
		t.Fatalf("Append recreated session with new EventID: %v", err)
	}
	if hist, err := h.Spend.HistoryTree(ctx, spendTestApp, spendTestUser, rootSID); err != nil || len(hist) != 1 || !sameUSD(hist[0].CostUSD, 2.0) {
		t.Fatalf("HistoryTree after recreate = (%+v, %v), want 1 row @ $2.00", hist, err)
	}
	stAfterRecreate, err := h.Spend.FoldSince(ctx, spendTestApp, now.Add(-24*time.Hour))
	if err != nil || !sameUSD(stAfterRecreate.Session.CostUSD, 51.0) {
		t.Fatalf("FoldSince after recreate = (%+v, %v), want $51.00", stAfterRecreate.Session, err)
	}

	// Once the deleted spend ages past 24h, it drops out of FoldSince.
	stAged, err := h.Spend.FoldSince(ctx, spendTestApp, now.Add(24*time.Hour+time.Second))
	if err != nil || stAged.Session.Calls != 0 {
		t.Fatalf("FoldSince after age-out = (%+v, %v), want 0 calls", stAged.Session, err)
	}
}

func TestServiceDelete_BackfillsPreMigrationDedupeKeyBeforeScrubbing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "premig-dedupe.db")))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	const sid = "s-premig-del"
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: spendTestApp, UserID: spendTestUser, SessionID: sid,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	// Seed a row as if written before dedupe_key existed (event_id set, dedupe_key NULL).
	if err := h.DB.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano, event_id, dedupe_key) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
		spendTestApp, spendTestUser, sid, "gemini-2.5-pro", 500, 7.0, false, now.Add(-time.Hour), now.Add(-time.Hour).UnixNano(), "ev-premig-1",
	).Error; err != nil {
		t.Fatalf("seed pre-migration row: %v", err)
	}

	if err := h.Service.Delete(ctx, &session.DeleteRequest{
		AppName: spendTestApp, UserID: spendTestUser, SessionID: sid,
	}); err != nil {
		t.Fatalf("Service.Delete: %v", err)
	}
	// A buffered retry of the pre-migration EventID must deduplicate without
	// resurrecting History or double-counting FoldSince.
	if err := h.Spend.Append(ctx, spendTestApp, spendTestUser, sid, SpendRecord{
		EventID: "ev-premig-1", Author: "gemini-2.5-pro", Tokens: 500, CostUSD: 7.0, At: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("retry Append: %v", err)
	}
	if hist, err := h.Spend.History(ctx, spendTestApp, spendTestUser, sid); err != nil || len(hist) != 0 {
		t.Fatalf("History after retry = (%+v, %v), want empty", hist, err)
	}
	st, err := h.Spend.FoldSince(ctx, spendTestApp, now.Add(-24*time.Hour))
	if err != nil || !sameUSD(st.Session.CostUSD, 7.0) || st.Session.Calls != 1 {
		t.Fatalf("FoldSince after retry = (%+v, %v), want $7.00 / 1 call", st.Session, err)
	}
}

func TestSpendStore_FoldSinceSQLiteDoesNotBlockBehindWriteTx(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "wal-lockfree.db")
	h, err := Open(ctx, sqlite.Open(dbPath))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	now := time.Now().UTC()
	if err := h.Spend.Append(ctx, spendTestApp, spendTestUser, "s-wal", SpendRecord{
		EventID: "ev-wal-1", Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 12.50, At: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	// Hold SQLite's exclusive write lock on a separate connection. Because
	// openLocalDB sets _txlock=immediate on SQLite pools, wrapping FoldSince in
	// gorm.DB.Transaction would issue BEGIN IMMEDIATE and block/fail with
	// SQLITE_BUSY. A lock-free WAL read must succeed immediately.
	writerDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open writer conn: %v", err)
	}
	sqlDB, err := writerDB.DB()
	if err != nil {
		t.Fatalf("writer DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("writer Conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()

	// Timeout far shorter than sqliteBusyTimeoutMs (5000ms) so any attempt to
	// acquire the write lock fails immediately.
	readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	st, err := h.Spend.FoldSince(readCtx, spendTestApp, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("FoldSince blocked behind active SQLite write tx: %v", err)
	}
	if !sameUSD(st.Session.CostUSD, 12.50) || st.Session.Calls != 1 {
		t.Fatalf("FoldSince under WAL write lock = %+v, want $12.50 / 1 call", st.Session)
	}
}

func TestServiceDelete_PreservesOffsetFormattedLegacyRowsInWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "legacy-offset-del.db")))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	const sid = "s-legacy-offset"
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: spendTestApp, UserID: spendTestUser, SessionID: sid,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	west := time.FixedZone("UTC-5", -5*3600)
	east := time.FixedZone("UTC+5", 5*3600)

	// Row A: 23h ago formatted in UTC-5 -> lexically 28h before now UTC, but
	// true UTC instant is INSIDE the 24h rolling window -> must survive Delete.
	inWindowWest := now.Add(-23 * time.Hour).In(west)
	// Row B: 25h ago formatted in UTC+5 -> lexically 20h before now UTC, but
	// true UTC instant is OUTSIDE the 24h rolling window -> must be deleted.
	expiredEast := now.Add(-25 * time.Hour).In(east)

	if err := h.DB.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		spendTestApp, spendTestUser, sid, "gemini-2.5-pro", 100, 14.0, false, inWindowWest,
	).Error; err != nil {
		t.Fatalf("insert in-window west row: %v", err)
	}
	if err := h.DB.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		spendTestApp, spendTestUser, sid, "gemini-2.5-pro", 100, 33.0, false, expiredEast,
	).Error; err != nil {
		t.Fatalf("insert expired east row: %v", err)
	}

	if err := h.Service.Delete(ctx, &session.DeleteRequest{
		AppName: spendTestApp, UserID: spendTestUser, SessionID: sid,
	}); err != nil {
		t.Fatalf("Service.Delete: %v", err)
	}

	var count int64
	if err := h.DB.Model(&budgetSpendRow{}).Count(&count).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("remaining rows after Delete = %d, want 1 (in-window UTC-5 kept, expired UTC+5 deleted)", count)
	}
	st, err := h.Spend.FoldSince(ctx, spendTestApp, now.Add(-24*time.Hour))
	if err != nil || !sameUSD(st.Session.CostUSD, 14.0) || st.Session.Calls != 1 {
		t.Fatalf("FoldSince after Delete = (%+v, %v), want $14.00 / 1 call", st.Session, err)
	}

	// Verify pruneExpiredAnonymized applies the same UTC-instant comparison to
	// anonymized legacy rows.
	if err := h.DB.WithContext(ctx).Exec(
		`INSERT INTO agent_budget_spend (app_name, user_id, session_id, author, tokens, cost_usd, unpriced, at, at_unix_nano) VALUES (?, '', '', ?, ?, ?, ?, ?, 0)`,
		spendTestApp, "gemini-2.5-pro", 100, 29.0, false, expiredEast,
	).Error; err != nil {
		t.Fatalf("insert expired anonymized east row: %v", err)
	}
	if err := pruneExpiredAnonymized(ctx, h.DB, now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("pruneExpiredAnonymized: %v", err)
	}
	if err := h.DB.Model(&budgetSpendRow{}).Count(&count).Error; err != nil {
		t.Fatalf("count rows after prune: %v", err)
	}
	if count != 1 {
		t.Fatalf("remaining rows after pruneExpiredAnonymized = %d, want 1 (in-window UTC-5 preserved)", count)
	}
}
