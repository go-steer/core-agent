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

// Durable budget spend ledger (#1359).
//
// A session cost ceiling that resets on process restart bounds spend
// per process rather than per session. SpendStore maintains an
// append-only ledger (agent_budget_spend) on the same database
// connection as the eventlog overlay and guardrail store: one row per
// priced model call at the rate in force when the call was made,
// foldable in O(1) via an indexed GROUP BY author aggregate.

package eventlog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SpendRecord is one priced model call recorded in agent_budget_spend.
//
// Author is the event's author or model attribution verbatim. CostUSD
// is what the call cost when it was made, priced by the catalog in
// force at the time. Unpriced marks a call the catalog could not price,
// so a restored figure preserves the same unpriced-turn signal a live
// tracker carries.
//
// The remaining fields (#1433) carry the per-call shape a usage.Tracker
// needs to be restored from the ledger without re-pricing: the model
// and backend the call was billed on, the token buckets, whether it
// was a side call, and the event it was committed on.
type SpendRecord struct {
	Author   string
	Tokens   int64
	CostUSD  float64
	Unpriced bool
	// At is the wall-clock time of the call. Zero means "now".
	At time.Time

	// EventID is the ledger's idempotency key within a session: a
	// second Append with the same (app, user, session, EventID) is a
	// no-op. Empty makes no idempotency claim — the row is stored
	// with a NULL key and never deduplicated.
	EventID string
	// Model and Backend are what the call was priced on
	// (usage.Turn.Model / usage.Turn.Backend). RequestedModel is
	// populated only when the provider served (and priced) a model
	// different from the requested one (#1548).
	Model          string
	RequestedModel string
	Backend        string
	// Side marks a call recorded with usage.Tracker.AppendSideUsage.
	Side bool
	// Token buckets, as on usage.Turn. Tokens above is their sum for
	// the Fold aggregate; these are what a restored Turn is built from.
	InputTokens              int64
	CachedInputTokens        int64
	CacheCreationInputTokens int64
	OutputTokens             int64
	ThoughtsTokens           int64
	ToolUseTokens            int64
}

// SpendTotals is one accumulator's folded form.
type SpendTotals struct {
	Tokens  int64
	CostUSD float64
	Calls   int
}

// SpendState is what folding a session's ledger produces: the session's
// total, and the same rows broken out by author so per-subagent or
// per-model ceilings come back too.
//
// Session includes every call ByAuthor also accounts for — the two are
// projections of the same rows, computed in the same query.
type SpendState struct {
	Session  SpendTotals
	ByAuthor map[string]SpendTotals
	// Unpriced counts calls the catalog could not price.
	Unpriced int
}

// budgetSpendRow is the GORM model for the agent_budget_spend table.
// Append-only: one row per priced model call, ordered by Seq.
//
// EventID is nullable on purpose (#1433): rows written before the
// column existed, and rows whose caller named no event, carry NULL,
// which every supported engine (SQLite, Postgres, MySQL) treats as
// distinct under the unique index — so the index can be created over
// a populated table and a key-less row is never mistaken for a
// duplicate. The idempotency guarantee holds for rows that do name
// their event, which is every row the pkg/compose writer produces.
type budgetSpendRow struct {
	Seq       int64  `gorm:"primaryKey;autoIncrement"`
	AppName   string `gorm:"not null;index:idx_budget_spend_session,priority:1;uniqueIndex:idx_budget_spend_event,priority:1;uniqueIndex:idx_budget_spend_dedupe,priority:1;index:idx_budget_spend_app_at,priority:1"`
	UserID    string `gorm:"not null;index:idx_budget_spend_session,priority:2;uniqueIndex:idx_budget_spend_event,priority:2"`
	SessionID string `gorm:"not null;index:idx_budget_spend_session,priority:3;uniqueIndex:idx_budget_spend_event,priority:3"`
	Author    string
	Tokens    int64
	CostUSD   float64
	Unpriced  bool
	At        time.Time `gorm:"not null"`
	// Added by #1275. Integer Unix nanoseconds indexed alongside AppName so
	// rolling-window range queries (FoldSince) compare identically across
	// SQLite, Postgres, and MySQL regardless of host timezone or fractional-
	// second text formatting. Also carries a standalone index so startup
	// backfill (at_unix_nano = 0) and anonymized-row pruning seek by index
	// instead of scanning the full table.
	AtUnixNano int64 `gorm:"not null;default:0;index:idx_budget_spend_app_at,priority:2;index:idx_budget_spend_at_unix_nano"`

	// Added by #1433. AutoMigrate adds the columns to a table created
	// by #1430; see TestSpendStoreMigratesAPreExistingTable.
	// size:191 keeps MySQL InnoDB utf8mb4 index keys bounded instead of
	// falling back to an unindexable LONGTEXT column.
	EventID *string `gorm:"size:191;uniqueIndex:idx_budget_spend_event,priority:4"`
	// Added by #1275. PII-free SHA-256 digest of (user, session, event_id)
	// kept intact when deleteSession scrubs user_id, session_id, and
	// event_id on in-window rows, so a buffered retry of an already-committed
	// Append hits idx_budget_spend_dedupe (ON CONFLICT DO NOTHING) instead of
	// reattaching spend to the deleted session or double-counting in FoldSince.
	// Nullable so rows with empty EventID (NULL) are never deduplicated and
	// AutoMigrate over existing tables never collides on NULL.
	DedupeKey                *string `gorm:"size:64;uniqueIndex:idx_budget_spend_dedupe,priority:2"`
	Model                    string
	RequestedModel           string
	Backend                  string
	Side                     bool
	InputTokens              int64
	CachedInputTokens        int64
	CacheCreationInputTokens int64
	OutputTokens             int64
	ThoughtsTokens           int64
	ToolUseTokens            int64
}

// TableName pins the table name independent of GORM's pluralization,
// matching agent_eventlog, agent_run_lock, and agent_guardrail_state.
func (budgetSpendRow) TableName() string { return "agent_budget_spend" }

// SpendStore persists and folds a session's per-call spend (#1359).
//
// A nil *SpendStore is usable and does nothing: Append is a no-op and
// Fold reports empty state — the "no durable store configured" case at
// the call sites, same shape as GuardrailStore.
//
// Safe for concurrent use.
type SpendStore struct {
	db *gorm.DB
}

// NewSpendStore constructs a store over an existing GORM connection —
// typically Handle.DB, the connection the guardrail store and
// pkg/attach's session ACL store already share. AutoMigrates
// agent_budget_spend; safe against an existing database.
func NewSpendStore(ctx context.Context, db *gorm.DB) (*SpendStore, error) {
	if db == nil {
		return nil, errors.New("eventlog: NewSpendStore: db is required")
	}
	if err := db.WithContext(ctx).AutoMigrate(&budgetSpendRow{}); err != nil {
		return nil, fmt.Errorf("eventlog: AutoMigrate agent_budget_spend: %w", err)
	}
	if err := backfillSpendAtUnixNano(ctx, db); err != nil {
		return nil, fmt.Errorf("eventlog: backfill agent_budget_spend.at_unix_nano: %w", err)
	}
	if err := pruneExpiredAnonymized(ctx, db, time.Now().UTC().Add(-spendAnonymizedRetention)); err != nil {
		return nil, fmt.Errorf("eventlog: prune expired anonymized spend rows: %w", err)
	}
	return &SpendStore{db: db}, nil
}

const (
	spendBackfillBatchSize   = 500
	spendAnonymizedRetention = 24 * time.Hour
)

// backfillSpendAtUnixNano populates at_unix_nano for rows persisted before
// #1275 added the column. Runs in bounded seq-paginated batches so large
// pre-upgrade tables migrate incrementally without long lock holds or
// unbounded memory use, and terminates even if legacy rows have zero At.
func backfillSpendAtUnixNano(ctx context.Context, db *gorm.DB) error {
	var lastSeq int64
	for {
		var rows []struct {
			Seq int64
			At  time.Time
		}
		if err := db.WithContext(ctx).
			Model(&budgetSpendRow{}).
			Select("seq, at").
			Where("seq > ? AND at_unix_nano = 0", lastSeq).
			Order("seq ASC").
			Limit(spendBackfillBatchSize).
			Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		lastSeq = rows[len(rows)-1].Seq
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, r := range rows {
				if r.At.IsZero() {
					continue
				}
				ns := r.At.UTC().UnixNano()
				if ns == 0 {
					continue
				}
				if err := tx.Model(&budgetSpendRow{}).
					Where("seq = ? AND at_unix_nano = 0", r.Seq).
					Update("at_unix_nano", ns).Error; err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if len(rows) < spendBackfillBatchSize {
			return nil
		}
	}
}

func newBudgetSpendRow(app, user, sid string, rec SpendRecord) budgetSpendRow {
	at := rec.At
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC()
	row := budgetSpendRow{
		AppName:                  app,
		UserID:                   user,
		SessionID:                sid,
		Author:                   rec.Author,
		Tokens:                   rec.Tokens,
		CostUSD:                  rec.CostUSD,
		Unpriced:                 rec.Unpriced,
		At:                       at,
		AtUnixNano:               at.UnixNano(),
		Model:                    rec.Model,
		RequestedModel:           rec.RequestedModel,
		Backend:                  rec.Backend,
		Side:                     rec.Side,
		InputTokens:              rec.InputTokens,
		CachedInputTokens:        rec.CachedInputTokens,
		CacheCreationInputTokens: rec.CacheCreationInputTokens,
		OutputTokens:             rec.OutputTokens,
		ThoughtsTokens:           rec.ThoughtsTokens,
		ToolUseTokens:            rec.ToolUseTokens,
	}
	if rec.EventID != "" {
		id := rec.EventID
		row.EventID = &id
		dk := spendDedupeKey(user, sid, rec.EventID)
		row.DedupeKey = &dk
	}
	return row
}

// spendDedupeKey derives a fixed-size, PII-free idempotency key for an
// event-attributed spend row. Preserved across deleteSession when user_id,
// session_id, and event_id are scrubbed so a buffered retry of an already-
// committed Append hits idx_budget_spend_dedupe instead of reattaching spend
// to a deleted session or double-counting in FoldSince (#1275).
func spendDedupeKey(user, sid, eventID string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:%s\x00%d:%s\x00%s", len(user), user, len(sid), sid, eventID)
	return hex.EncodeToString(h.Sum(nil))
}

// Append writes one call's spend.
//
// Idempotent on rec.EventID (#1433): a row already present for
// (app, user, sid, EventID) is left alone and no error is returned —
// `ON CONFLICT DO NOTHING` on SQLite and Postgres, which GORM's MySQL
// dialector renders as `ON DUPLICATE KEY UPDATE` of the key to itself.
// An empty EventID is stored as NULL and is never deduplicated.
func (s *SpendStore) Append(ctx context.Context, app, user, sid string, rec SpendRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	if app == "" || sid == "" {
		return fmt.Errorf("eventlog: SpendStore.Append: app and session are required (got app=%q sid=%q)", app, sid)
	}
	row := newBudgetSpendRow(app, user, sid, rec)
	if err := s.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&row).Error; err != nil {
		return fmt.Errorf("eventlog: SpendStore.Append: %w", err)
	}
	return nil
}

// AppendBatch writes multiple spend rows atomically in a single
// transaction, with the same EventID idempotency semantics as Append
// (#1433). Used when seeding a pre-ledger session's historical turns so
// a transient mid-replay error never commits a partial ledger.
func (s *SpendStore) AppendBatch(ctx context.Context, app, user, sid string, recs []SpendRecord) error {
	if s == nil || s.db == nil || len(recs) == 0 {
		return nil
	}
	if app == "" || sid == "" {
		return fmt.Errorf("eventlog: SpendStore.AppendBatch: app and session are required (got app=%q sid=%q)", app, sid)
	}
	rows := make([]budgetSpendRow, len(recs))
	for i, rec := range recs {
		rows[i] = newBudgetSpendRow(app, user, sid, rec)
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for i := range rows {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows[i]).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("eventlog: SpendStore.AppendBatch: %w", err)
	}
	return nil
}

// spendAgg is one author's aggregate, as the fold query returns it.
type spendAgg struct {
	Author   string
	Tokens   int64
	CostUSD  float64
	Calls    int
	Unpriced int
}

// Fold reconstructs the session's spend from its ledger.
//
// One GROUP BY author, summed in the database rather than in Go: the
// ledger is one row per model call, and a long-running session is the
// case this exists for.
//
// A session with no rows folds to the zero value and no error.
func (s *SpendStore) Fold(ctx context.Context, app, user, sid string) (SpendState, error) {
	if s == nil || s.db == nil {
		return SpendState{}, nil
	}
	tx := s.db.WithContext(ctx).
		Model(&budgetSpendRow{}).
		Where("app_name = ? AND user_id = ? AND session_id = ?", app, user, sid)
	return foldSpendQuery(tx)
}

// FoldTree reconstructs the spend across a root session and every
// derived "<parent>:sub:..." sub-session in its tree, matching the
// scoping of WithSessionTree (#1359).
func (s *SpendStore) FoldTree(ctx context.Context, app, user, parentSID string) (SpendState, error) {
	if s == nil || s.db == nil {
		return SpendState{}, nil
	}
	tx := s.db.WithContext(ctx).
		Model(&budgetSpendRow{}).
		Where("app_name = ? AND user_id = ?", app, user).
		Where("session_id = ? OR session_id LIKE ? ESCAPE '"+branchPrefixEscape+"'",
			parentSID, escapeLike(parentSID)+":sub:%")
	return foldSpendQuery(tx)
}

// FoldSince reconstructs spend across every session of app recorded at or
// after since (#1275). Used by process-wide rolling-window cost caps, and
// intentionally includes anonymized spend rows retained from deleted sessions
// until they age out of the rolling window.
//
// A zero since folds every row for app. When since is non-zero, migrated rows
// are aggregated via idx_budget_spend_app_at (app_name, at_unix_nano >= ?),
// and any unbackfilled legacy rows (at_unix_nano = 0) written by an older
// replica during a rolling upgrade are filtered by exact UTC instant in Go so
// SQLite text-timezone offsets cannot mis-order timestamps.
//
// Nil-safe: a nil *SpendStore returns the zero SpendState and nil error.
func (s *SpendStore) FoldSince(ctx context.Context, app string, since time.Time) (SpendState, error) {
	if s == nil || s.db == nil {
		return SpendState{}, nil
	}
	if since.IsZero() {
		return foldSpendQuery(s.db.WithContext(ctx).
			Model(&budgetSpendRow{}).
			Where("app_name = ?", app))
	}
	sinceUTC := since.UTC()
	var txOpts *sql.TxOptions
	if s.db.Dialector != nil {
		switch s.db.Name() {
		case "postgres":
			// PostgreSQL READ COMMITTED takes a fresh snapshot per statement;
			// REPEATABLE READ keeps both reads on one consistent snapshot so a
			// concurrent startup backfill cannot move a row between them (#1275).
			txOpts = &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
		case "mysql":
			txOpts = &sql.TxOptions{ReadOnly: true}
		}
	}
	if txOpts != nil {
		var out SpendState
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			st, err := foldSinceQuery(tx, app, sinceUTC)
			if err != nil {
				return err
			}
			out = st
			return nil
		}, txOpts)
		if err != nil {
			return SpendState{}, err
		}
		return out, nil
	}
	// On SQLite, openLocalDB configures _txlock=immediate so gorm.DB.Transaction
	// always issues BEGIN IMMEDIATE and takes SQLite's exclusive write lock.
	// Running plain SELECTs without an explicit transaction keeps FoldSince
	// lock-free under WAL (matching pkg/eventlog/sql.go) (#1275).
	return foldSinceQuery(s.db.WithContext(ctx), app, sinceUTC)
}

func foldSinceQuery(db *gorm.DB, app string, sinceUTC time.Time) (SpendState, error) {
	// Exclude at_unix_nano = 0 from the indexed fold so a negative (pre-1970)
	// since cutoff never counts unbackfilled legacy rows twice.
	st, err := foldSpendQuery(db.
		Model(&budgetSpendRow{}).
		Where("app_name = ? AND at_unix_nano != 0 AND at_unix_nano >= ?", app, sinceUTC.UnixNano()))
	if err != nil {
		return SpendState{}, err
	}
	return foldLegacySinceTx(db, app, sinceUTC, st)
}

// foldLegacySinceTx scans any unbackfilled legacy rows (at_unix_nano = 0)
// written by an older replica during a rolling upgrade within the caller's
// read transaction. Uses an exact composite-index equality seek on
// idx_budget_spend_app_at (app_name, at_unix_nano) — returning 0 rows in
// O(log N) once backfilled — and paginates by seq in bounded batches of
// spendBackfillBatchSize so even a large unbackfilled table never loads
// unbounded rows into memory.
func foldLegacySinceTx(tx *gorm.DB, app string, sinceUTC time.Time, st SpendState) (SpendState, error) {
	var lastSeq int64
	for {
		var legacy []struct {
			Seq      int64
			Author   string
			Tokens   int64
			CostUSD  float64
			Unpriced bool
			At       time.Time
		}
		if err := tx.
			Model(&budgetSpendRow{}).
			Select("seq, author, tokens, cost_usd, unpriced, at").
			Where("app_name = ? AND at_unix_nano = 0 AND seq > ?", app, lastSeq).
			Order("seq ASC").
			Limit(spendBackfillBatchSize).
			Find(&legacy).Error; err != nil {
			return SpendState{}, fmt.Errorf("eventlog: SpendStore.FoldSince legacy: %w", err)
		}
		if len(legacy) == 0 {
			return st, nil
		}
		lastSeq = legacy[len(legacy)-1].Seq
		for _, r := range legacy {
			if r.At.IsZero() || r.At.UTC().Before(sinceUTC) {
				continue
			}
			st.Session.Tokens += r.Tokens
			st.Session.CostUSD += r.CostUSD
			st.Session.Calls++
			if r.Unpriced {
				st.Unpriced++
			}
			if st.ByAuthor == nil {
				st.ByAuthor = make(map[string]SpendTotals)
			}
			cur := st.ByAuthor[r.Author]
			cur.Tokens += r.Tokens
			cur.CostUSD += r.CostUSD
			cur.Calls++
			st.ByAuthor[r.Author] = cur
		}
		if len(legacy) < spendBackfillBatchSize {
			return st, nil
		}
	}
}

func foldSpendQuery(tx *gorm.DB) (SpendState, error) {
	var st SpendState
	var aggs []spendAgg
	err := tx.
		Select("author AS author, "+
			"COALESCE(SUM(tokens), 0) AS tokens, "+
			"COALESCE(SUM(cost_usd), 0) AS cost_usd, "+
			"COUNT(*) AS calls, "+
			"COALESCE(SUM(CASE WHEN unpriced = ? THEN 1 ELSE 0 END), 0) AS unpriced", true).
		Group("author").
		Scan(&aggs).Error
	if err != nil {
		return SpendState{}, fmt.Errorf("eventlog: SpendStore.Fold: %w", err)
	}
	if len(aggs) == 0 {
		return st, nil
	}
	st.ByAuthor = make(map[string]SpendTotals, len(aggs))
	for _, a := range aggs {
		st.Session.Tokens += a.Tokens
		st.Session.CostUSD += a.CostUSD
		st.Session.Calls += a.Calls
		st.Unpriced += a.Unpriced
		st.ByAuthor[a.Author] = SpendTotals{Tokens: a.Tokens, CostUSD: a.CostUSD, Calls: a.Calls}
	}
	return st, nil
}

// History returns the session's spend rows oldest-first — the per-call
// cost trail behind a folded total.
func (s *SpendStore) History(ctx context.Context, app, user, sid string) ([]SpendRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	return historyQuery(s.db.WithContext(ctx).
		Where("app_name = ? AND user_id = ? AND session_id = ?", app, user, sid))
}

// HistoryTree is History over a root session and every derived
// "<parent>:sub:..." sub-session in its tree, oldest-first across the
// whole tree — the rows a resumed session's usage.Tracker is restored
// from (#1433). Empty, with no error, for a session with no rows.
func (s *SpendStore) HistoryTree(ctx context.Context, app, user, parentSID string) ([]SpendRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	return historyQuery(s.db.WithContext(ctx).
		Where("app_name = ? AND user_id = ?", app, user).
		Where("session_id = ? OR session_id LIKE ? ESCAPE '"+branchPrefixEscape+"'",
			parentSID, escapeLike(parentSID)+":sub:%"))
}

func historyQuery(tx *gorm.DB) ([]SpendRecord, error) {
	var rows []budgetSpendRow
	if err := tx.Order("seq ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("eventlog: SpendStore.History: %w", err)
	}
	out := make([]SpendRecord, 0, len(rows))
	for _, r := range rows {
		rec := SpendRecord{
			Author:                   r.Author,
			Tokens:                   r.Tokens,
			CostUSD:                  r.CostUSD,
			Unpriced:                 r.Unpriced,
			At:                       r.At,
			Model:                    r.Model,
			RequestedModel:           r.RequestedModel,
			Backend:                  r.Backend,
			Side:                     r.Side,
			InputTokens:              r.InputTokens,
			CachedInputTokens:        r.CachedInputTokens,
			CacheCreationInputTokens: r.CacheCreationInputTokens,
			OutputTokens:             r.OutputTokens,
			ThoughtsTokens:           r.ThoughtsTokens,
			ToolUseTokens:            r.ToolUseTokens,
		}
		if r.EventID != nil {
			rec.EventID = *r.EventID
		}
		out = append(out, rec)
	}
	return out, nil
}

// deleteSession removes or detaches spend rows for the deleted session and its
// derived ":sub:" child sessions (#1434, #1275):
//   - rows already older than the 24-hour rolling window are hard-deleted
//     immediately because they can no longer affect MaxDailyUSD;
//   - in-window rows have user_id, session_id, and event_id scrubbed so
//     per-session queries (Fold, FoldTree, History, HistoryTree) return empty
//     and recreating the same session ID with new events cannot collide on
//     idx_budget_spend_event, while dedupe_key stays intact so a buffered retry
//     of an already-committed Append hits idx_budget_spend_dedupe instead of
//     reattaching or double-counting, and FoldSince keeps counting spend until
//     it ages past 24 hours;
//   - previously anonymized rows for appName that have aged past 24 hours are
//     pruned so agent_budget_spend stays bounded under create/delete churn.
func (s *SpendStore) deleteSession(ctx context.Context, appName, userID, sessionID string) error {
	if s == nil || s.db == nil || sessionID == "" {
		return nil
	}
	cutoff := time.Now().UTC().Add(-spendAnonymizedRetention)
	cutoffNano := cutoff.UnixNano()
	subPattern := escapeLike(sessionID) + ":sub:%"
	sessionScope := func(q *gorm.DB) *gorm.DB {
		return q.Where("app_name = ? AND user_id = ?", appName, userID).
			Where("session_id = ? OR session_id LIKE ? ESCAPE '"+branchPrefixEscape+"'", sessionID, subPattern)
	}
	anonymizedAppScope := func(q *gorm.DB) *gorm.DB {
		return q.Where("app_name = ? AND user_id = ? AND session_id = ?", appName, "", "")
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 1. Hard-delete rows for this session already older than 24h.
		if err := sessionScope(tx).
			Where("at_unix_nano != 0 AND at_unix_nano < ?", cutoffNano).
			Delete(&budgetSpendRow{}).Error; err != nil {
			return err
		}
		if err := deleteExpiredLegacySpendTx(tx, sessionScope, cutoff); err != nil {
			return err
		}
		// 2. Populate dedupe_key on any pre-migration rows that still have
		// event_id set and dedupe_key NULL before scrubbing visible attribution.
		if err := backfillSessionDedupeKeysTx(tx, sessionScope); err != nil {
			return err
		}
		// 3. Anonymize remaining in-window rows so FoldSince retains 24h spend
		// while dedupe_key continues to deduplicate buffered retries.
		if err := sessionScope(tx.Model(&budgetSpendRow{})).
			Updates(map[string]any{
				"user_id":    "",
				"session_id": "",
				"event_id":   nil,
			}).Error; err != nil {
			return err
		}
		// 4. Reclaim previously anonymized rows that have aged past 24h.
		if err := anonymizedAppScope(tx).
			Where("at_unix_nano != 0 AND at_unix_nano < ?", cutoffNano).
			Delete(&budgetSpendRow{}).Error; err != nil {
			return err
		}
		return deleteExpiredLegacySpendTx(tx, anonymizedAppScope, cutoff)
	}); err != nil {
		return fmt.Errorf("eventlog: delete spend rows for session %q: %w", sessionID, err)
	}
	return nil
}

// backfillSessionDedupeKeysTx ensures any pre-migration row matching scope
// with a non-empty event_id and NULL dedupe_key receives its dedupe_key before
// deleteSession clears user_id, session_id, and event_id (#1275).
func backfillSessionDedupeKeysTx(tx *gorm.DB, scope func(*gorm.DB) *gorm.DB) error {
	var lastSeq int64
	for {
		var rows []struct {
			Seq       int64
			UserID    string
			SessionID string
			EventID   *string
		}
		if err := scope(tx.Model(&budgetSpendRow{})).
			Select("seq, user_id, session_id, event_id").
			Where("event_id IS NOT NULL AND event_id != '' AND dedupe_key IS NULL AND seq > ?", lastSeq).
			Order("seq ASC").
			Limit(spendBackfillBatchSize).
			Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		lastSeq = rows[len(rows)-1].Seq
		for _, r := range rows {
			if r.EventID == nil || *r.EventID == "" {
				continue
			}
			dk := spendDedupeKey(r.UserID, r.SessionID, *r.EventID)
			if err := tx.Model(&budgetSpendRow{}).
				Where("seq = ? AND dedupe_key IS NULL", r.Seq).
				Update("dedupe_key", dk).Error; err != nil {
				return err
			}
		}
		if len(rows) < spendBackfillBatchSize {
			return nil
		}
	}
}

// deleteExpiredLegacySpendTx deletes unbackfilled legacy rows (at_unix_nano = 0)
// matching scope whose parsed UTC instant is strictly before cutoffUTC.
// Compares parsed Go instants rather than SQL text on `at` so SQLite rows
// persisted with non-UTC timezone offsets are never mis-ordered (#1275).
func deleteExpiredLegacySpendTx(tx *gorm.DB, scope func(*gorm.DB) *gorm.DB, cutoffUTC time.Time) error {
	var lastSeq int64
	for {
		var rows []struct {
			Seq int64
			At  time.Time
		}
		if err := scope(tx.Model(&budgetSpendRow{})).
			Select("seq, at").
			Where("at_unix_nano = 0 AND seq > ?", lastSeq).
			Order("seq ASC").
			Limit(spendBackfillBatchSize).
			Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		lastSeq = rows[len(rows)-1].Seq
		var expiredSeqs []int64
		for _, r := range rows {
			if !r.At.IsZero() && r.At.UTC().Before(cutoffUTC) {
				expiredSeqs = append(expiredSeqs, r.Seq)
			}
		}
		if len(expiredSeqs) > 0 {
			if err := tx.Where("seq IN ?", expiredSeqs).Delete(&budgetSpendRow{}).Error; err != nil {
				return err
			}
		}
		if len(rows) < spendBackfillBatchSize {
			return nil
		}
	}
}

// pruneExpiredAnonymized removes detached (deleted-session) spend rows older
// than cutoff on SpendStore startup so rows from deleted sessions do not
// accumulate indefinitely when no further deletions occur (#1275).
func pruneExpiredAnonymized(ctx context.Context, db *gorm.DB, cutoff time.Time) error {
	cutoffUTC := cutoff.UTC()
	cutoffNano := cutoffUTC.UnixNano()
	anonymizedScope := func(q *gorm.DB) *gorm.DB {
		return q.Where("user_id = ? AND session_id = ?", "", "")
	}
	if err := anonymizedScope(db.WithContext(ctx)).
		Where("at_unix_nano != 0 AND at_unix_nano < ?", cutoffNano).
		Delete(&budgetSpendRow{}).Error; err != nil {
		return err
	}
	return deleteExpiredLegacySpendTx(db.WithContext(ctx), anonymizedScope, cutoffUTC)
}
