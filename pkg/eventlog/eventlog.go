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

// Package eventlog is the durable, append-only audit log that backs
// agent.Agent's session.Service. Each event the ADK runner appends to
// a session is persisted to the underlying database (SQLite, MySQL, or
// Postgres via GORM) and assigned a monotonic seq number. Subscribers
// can replay history with Since(fromSeq) or live-tail with
// Watch(fromSeq).
//
// The package layers on top of ADK's session/database service: ADK
// owns the events / sessions / state tables, and we add a thin
// agent_eventlog overlay table whose rows reference ADK's events by
// id and add the seq column. Both run on one GORM connection pool,
// and the overlay row is written inside ADK's own AppendEvent
// transaction (see atomic.go), so an event and its seq commit
// together. event_id is unique-indexed so the fallback two-write path
// stays idempotent on retry.
//
// The transcript — ADK's service plus the seq-ordered read-back — is
// also available behind the Transcript interface, and OpenTranscript
// builds the same Handle over any other backend (pkg/statestore) while
// keeping the control and per-session state tables on a local SQL
// database. docs/external-state-design.md is the design.
//
// See docs/archive/eventlog-plan.md and docs/archive/eventlog-decisions.md for the
// design rationale and milestone breakdown.
package eventlog

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"

	"google.golang.org/adk/v2/session"
	"gorm.io/gorm"
)

// Stream is the append-only event log primitive. Implementations are
// expected to be safe for concurrent use.
//
// What every implementation promises, and what it does not:
//
//   - Seq is unique and strictly increasing within one root session
//     tree. A session ID's root is the part before its first ":sub:";
//     its tree is the root plus every "<root>:sub:..." descendant, at
//     any depth. An ID with no ":sub:" in it is its own root, which
//     includes derived IDs such as "<sid>:digest". Seq is NOT
//     promised to be unique across trees, so never compare or merge
//     seqs from two different trees. The SQL implementation happens
//     to assign one global sequence, which satisfies this.
//   - A query scoped to one session is always served: ForSession or
//     WithSessionTree with a non-empty session ID. Any other query
//     (none of those options, or an empty session ID, which every
//     option treats as a wildcard) may span trees, and may be refused
//     with an error wrapping ErrUnscopedQuery by an implementation
//     that cannot enumerate its whole store. The SQL implementation
//     serves every query.
//
// docs/external-state-design.md is why the contract stops there.
type Stream interface {
	// Append writes ev to the log under sess. Returns the assigned
	// seq number. The event itself is also expected to be persisted
	// via the paired session.Service.AppendEvent. In the SQL
	// implementation Stream.Append only writes the overlay row that
	// carries the seq.
	//
	// Most callers don't invoke this directly; agent.Run drives the
	// session.Service which in turn calls Append internally.
	Append(ctx context.Context, sess session.Session, ev *session.Event) (seq int64, err error)

	// Since returns events with seq > fromSeq, in seq order. Bounded
	// by current end-of-log; returns when caught up. Apply filters
	// via QueryOption (ForSession, WithBranchPrefix, WithAuthor,
	// WithLimit). An unscoped call may yield ErrUnscopedQuery; see
	// the Stream doc.
	Since(ctx context.Context, fromSeq int64, opts ...QueryOption) iter.Seq2[Entry, error]

	// Watch returns events with seq > fromSeq, in seq order, blocking
	// for new events as they're appended. Cancel ctx to stop. Same
	// QueryOptions as Since, and the same scoping rule.
	//
	// How new events are noticed is implementation-defined. The SQL
	// implementation polls the database, by default every 200ms,
	// configurable via Open's WithWatchInterval option.
	Watch(ctx context.Context, fromSeq int64, opts ...QueryOption) iter.Seq2[Entry, error]

	// Close releases resources held by the Stream (typically the
	// underlying gorm.DB connection pool). Safe to call multiple
	// times.
	Close() error
}

// BranchLister is an OPTIONAL Stream extension: report the distinct
// branch labels that exist under a query's filters, without hydrating
// a single event.
//
// It answers "what ran here?", which the Since/Watch pair can only
// answer by reading every row and looking at the branch column. The
// caller that needs it is the attach layer's subagent-events endpoint:
// a subagent declared as "cluster" writes its turns under the branch
// the runner minted for the instance ("bg.cluster-1"), so resolving a
// name to its branches means asking the log which branches are there
// (go-steer/core-agent#694).
//
// Not part of Stream itself — adding a method to a published interface
// breaks every implementation outside this repo. Type-assert for it
// and degrade when it's absent:
//
//	if bl, ok := stream.(eventlog.BranchLister); ok { ... }
//
// Honors the same QueryOptions as Since, including WithLimit (a cap on
// the number of DISTINCT labels returned, not on rows scanned). Labels
// come back sorted, and the empty branch — the parent session's own
// turns — is omitted.
type BranchLister interface {
	Branches(ctx context.Context, opts ...QueryOption) ([]string, error)
}

// Entry is one row from the event log: the assigned seq plus the
// underlying ADK session.Event (loaded via the paired
// session.Service).
//
// Metadata is an optional sidecar map populated by a MetadataExtractor
// (see WithMetadataExtractor). The eventlog package itself is agnostic
// to the keys — agent.Agent wires an extractor that pulls
// auth.Caller.Identity (key "caller") and proxy attribution
// (key "proxy_by") from the request context. Rows persisted before
// the sidecar column shipped read back as a nil Metadata map.
type Entry struct {
	// Seq orders entries within one root session tree; see the
	// Stream doc for what it does and does not promise.
	Seq      int64
	Event    *session.Event
	Metadata map[string]string
}

// MetadataExtractor pulls the per-event sidecar metadata from the
// context at Append time. Return nil (or empty map) to skip — empty
// maps round-trip as nil on the read side. Callers wire an extractor
// via WithMetadataExtractor; the default is no-op (preserves the
// pre-sidecar shape on disk).
//
// The function is called inside Append's request context, so it can
// safely fetch request-scoped values without spawning goroutines.
type MetadataExtractor func(ctx context.Context) map[string]string

// Handle bundles the Stream with the session.Service that writes to
// the same database. agent.WithEventLog(handle) wires both into an
// agent.Agent in one call.
type Handle struct {
	// Stream is the seq + replay + watch primitive.
	Stream Stream
	// Service is the session.Service backed by the same database.
	// Pass to agent.WithSessionService (or use the
	// agent.WithEventLog convenience that does both at once).
	Service session.Service
	// Guardrail is the durable O(1) guardrail state store backed by
	// agent_guardrail_state on the local database (#1360). Nil only on
	// a Handle with no local SQL database.
	Guardrail *GuardrailStore
	// Spend is the durable append-only spend ledger backed by
	// agent_budget_spend on the local database (#1359). Nil only on a
	// Handle with no local SQL database.
	Spend *SpendStore
	// Decisions is the durable write-gate decision store backed by
	// agent_approval_decisions on the local database (#1400). Nil only
	// on a Handle with no local SQL database.
	Decisions *DecisionStore
	// DB exposes the local database connection so adjacent substrates
	// (e.g., pkg/attach.SessionACLStore) can share it without
	// re-opening it. Read-only access from outside pkg/eventlog —
	// mutations happen via the typed stores. Nil before Open returns.
	// Close closes the pool but leaves the field set.
	//
	// On a Handle from Open this is also where the transcript lives;
	// on a Handle from OpenTranscript it holds only the control and
	// state tables (the overlay table there is empty). Read a nil DB
	// as "this Handle has no SQL connection to share", never as
	// "closed" or "unhealthy": use Ping for that.
	DB *gorm.DB
	// db is the same value as DB, kept as an unexported alias for
	// the original lifecycle code in Close (so the cleanup nil-out
	// stays correct).
	db                    *gorm.DB
	lockHeartbeatInterval time.Duration
	lockStaleAfter        time.Duration
	pauseMu               sync.Mutex
	// residency is set by OpenTranscript under WithResidencyLease.
	residency *residency
}

// Close releases all resources held by the Handle: the Stream and the
// one connection pool ADK's session service and the overlay share.
// Safe to call multiple times.
func (h *Handle) Close() error {
	if h == nil {
		return nil
	}
	var firstErr error
	// Leases heartbeat against the database closed below, so they go
	// first; releasing them also lets a successor take the trees at once
	// instead of waiting out the staleness window.
	if h.residency != nil {
		h.residency.closeAll()
	}
	if h.Stream != nil {
		if err := h.Stream.Close(); err != nil {
			firstErr = err
		}
	}
	if h.db != nil {
		if err := closeGormDB(h.db); err != nil && firstErr == nil {
			firstErr = err
		}
		h.db = nil
	}
	return firstErr
}

// closeGormDB closes the underlying *sql.DB connection pool behind a
// gorm.DB. ADK's session service and the overlay share that one pool.
func closeGormDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Option configures Open.
type Option func(*openOpts)

type openOpts struct {
	residencyLease        bool
	residencyLost         func(appName, userID, root string, stolen bool)
	watchInterval         time.Duration
	gormConfig            *gorm.Config
	skipWAL               bool
	metadataExtractor     MetadataExtractor
	lockHeartbeatInterval time.Duration
	lockStaleAfter        time.Duration
}

func defaultOpenOpts() openOpts {
	return openOpts{
		watchInterval: 200 * time.Millisecond,
	}
}

// WithWatchInterval sets the polling interval Watch uses to check for
// new rows. Default is 200ms. Smaller values reduce subscriber latency
// at the cost of database load; larger values do the opposite.
func WithWatchInterval(d time.Duration) Option {
	return func(o *openOpts) {
		if d > 0 {
			o.watchInterval = d
		}
	}
}

// WithGORMConfig overrides the gorm.Config for the one connection pool
// Open creates. ADK's session service and the overlay share that pool,
// so the whole config (not just its Logger) governs ADK's queries too.
// Useful for silencing the default logger in tests
// (gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}).
func WithGORMConfig(c *gorm.Config) Option {
	return func(o *openOpts) { o.gormConfig = c }
}

// WithSkipWAL disables the automatic PRAGMA journal_mode=WAL set on
// SQLite databases at Open time. WAL is on by default because it
// permits concurrent readers alongside a writer; turn it off for
// in-memory databases or read-only setups where WAL adds no value.
func WithSkipWAL() Option {
	return func(o *openOpts) { o.skipWAL = true }
}

// WithMetadataExtractor wires a function that produces sidecar
// metadata for each appended event. The map (JSON-encoded) is stored
// in the overlay row's metadata column and surfaces on Entry.Metadata
// at read time. Nil disables the sidecar (default).
//
// agent.New wires an extractor that pulls the per-request caller +
// proxy attribution from the context so multi-session audit logs
// carry who triggered each event without coupling pkg/eventlog to
// pkg/auth.
func WithMetadataExtractor(fn MetadataExtractor) Option {
	return func(o *openOpts) { o.metadataExtractor = fn }
}

// WithLockHeartbeat overrides the heartbeat cadence and staleness
// window used by Handle.AcquireLock (defaults: 5s interval, 30s
// staleness window). Non-positive arguments keep their respective
// defaults.
func WithLockHeartbeat(interval, staleAfter time.Duration) Option {
	return func(o *openOpts) {
		if interval > 0 {
			o.lockHeartbeatInterval = interval
		}
		if staleAfter > 0 {
			o.lockStaleAfter = staleAfter
		}
	}
}

// QueryOption filters Since/Watch results.
type QueryOption func(*queryOpts)

type queryOpts struct {
	appName, userID, sessionID string
	treeAppName, treeUserID    string
	treeParentID               string
	branchPrefixes             []string
	author                     string
	authorSuffix               string
	limit                      int
}

// ForSession restricts results to one session triple. Without it,
// queries scan across every session in the database — useful for
// audit dashboards, dangerous for high-volume reads. An empty argument
// is a wildcard, so ForSession(app, user, "") is unscoped too. Only
// the SQL implementation is promised to serve unscoped queries; others
// may refuse them with ErrUnscopedQuery (see the Stream doc).
func ForSession(appName, userID, sessionID string) QueryOption {
	return func(q *queryOpts) {
		q.appName = appName
		q.userID = userID
		q.sessionID = sessionID
	}
}

// WithSessionTree restricts results to the parent session ID and any
// derived sub-session IDs. The subagent runner names its session
// "<parent>:sub:<branch>" by convention; this option's underlying SQL
// matches the parent + every "<parent>:sub:%" descendant in one query
// so an audit can pull the whole tree without a follow-up join.
//
// When set, takes precedence over the (App, User, Session) triple
// from ForSession — the two are mutually exclusive in practice
// because WithSessionTree implies the (app, user) pair already.
// Mutually composable with the other QueryOptions (WithBranchPrefix,
// WithAuthor, WithAuthorSuffix, WithLimit).
func WithSessionTree(appName, userID, parentSessionID string) QueryOption {
	return func(q *queryOpts) {
		q.treeAppName = appName
		q.treeUserID = userID
		q.treeParentID = parentSessionID
	}
}

// WithBranchPrefix matches events whose Branch field begins with
// prefix. Use to scope queries to a subagent subtree once Phase 4 of
// the eventlog plan ships subagent runners that set Branch.
//
// Repeated calls accumulate and are OR'd together — see
// WithAnyBranchPrefix, which this delegates to.
func WithBranchPrefix(prefix string) QueryOption {
	return WithAnyBranchPrefix(prefix)
}

// WithAnyBranchPrefix matches events whose Branch begins with ANY of
// the supplied prefixes (an OR group, AND'd with the other filters).
//
// One subagent is reachable under several branch spellings depending
// on how it was launched — a sync subagent tool tags its events with
// the bare name, the background runner with "bg.<name>", RunSubtask
// with "sub.<name>", the remote runner with "remote.<name>" — so an
// operator asking "what did subagent X do?" needs the union, not a
// single prefix (#638).
//
// Empty prefixes are dropped: a caller building the list from
// user input can't accidentally widen the query to everything by
// passing "". LIKE metacharacters ('%', '_') in a prefix are escaped,
// so a prefix matches literally and only the intended subtree.
func WithAnyBranchPrefix(prefixes ...string) QueryOption {
	return func(q *queryOpts) {
		for _, p := range prefixes {
			if p != "" {
				q.branchPrefixes = append(q.branchPrefixes, p)
			}
		}
	}
}

// WithAuthor matches events emitted by a specific author. The
// autonomous driver uses Author="<binary>/autonomous" for checkpoint
// events; consumer-supplied authors work the same way.
func WithAuthor(name string) QueryOption {
	return func(q *queryOpts) { q.author = name }
}

// WithAuthorSuffix matches events whose Author ends with the supplied
// suffix. Used by ResumeAutonomous to find checkpoint events
// regardless of which binary emitted them — checkpoints land with
// Author="<binary>/autonomous", so suffix "/autonomous" matches
// checkpoints from any core-agent-family process. Empty suffix is a
// no-op (matches everything).
func WithAuthorSuffix(suffix string) QueryOption {
	return func(q *queryOpts) { q.authorSuffix = suffix }
}

// WithLimit caps the number of entries returned. Zero or negative is
// treated as no limit.
func WithLimit(n int) QueryOption {
	return func(q *queryOpts) {
		if n > 0 {
			q.limit = n
		}
	}
}

// ErrClosed is returned by Stream methods invoked after Close.
var ErrClosed = errors.New("eventlog: stream is closed")

// ErrUnscopedQuery is what a Stream returns (wrapped) from Since or
// Watch when the query names no session ID (neither ForSession nor
// WithSessionTree with a non-empty one) and the implementation cannot
// serve a query across its whole store. It is yielded before any
// entry and before Watch blocks. The SQL implementation never returns
// it. It is exported ahead of the
// first implementation that does, so a caller that reads across
// sessions (an audit dashboard, say) can handle it with errors.Is from
// the start.
var ErrUnscopedQuery = errors.New("eventlog: query must be scoped to a session or session tree")

// IsSessionNotFound reports whether err means "that session is not in
// the log", as opposed to a real failure to read it.
//
// ADK's database session service wraps GORM's ErrRecordNotFound with
// %w behind the text "database error while fetching session", which
// reads like a database fault and is not one — a session that has
// never been written is the ordinary state of every session before its
// first event. Callers that treat any non-nil error as a problem log a
// scary line on a healthy cold boot; this is the check that tells the
// two apart without matching on message text.
//
// It matches two sentinels. GORM's ErrRecordNotFound is what ADK's
// database service has always wrapped, and session.ErrNotFound is the
// backend-neutral sentinel ADK added later (its in-memory and Vertex
// services return it, and the database service now wraps it as well).
// Matching both keeps the classification true for any session.Service
// behind a Handle, which is the precondition for the non-SQL backends
// docs/external-state-design.md plans (#1192).
//
// It lives here rather than in the callers because the GORM coupling
// is this package's to own.
func IsSessionNotFound(err error) bool {
	return err != nil && (errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, session.ErrNotFound))
}

// Ping reports whether the event log is still readable, for use by a
// readiness probe (#946).
//
// It issues a real bounded read against the overlay table rather than
// pinging the connection pool. On SQLite a pool ping proves almost
// nothing: the pool hands back a live *sql.DB whose file may since
// have been deleted, replaced, or locked by another writer, and
// database/sql only discovers that on a statement. One indexed row
// read is the cheapest query that actually touches the file.
//
// A closed Handle reports ErrClosed rather than panicking, so a probe
// racing shutdown fails cleanly instead of taking the process with it.
func (h *Handle) Ping(ctx context.Context) error {
	if h == nil || h.DB == nil {
		return ErrClosed
	}
	var seq int64
	// Scan (not First) so an empty log is success, not
	// ErrRecordNotFound — a daemon that has served no events yet is
	// ready, and the probe must not say otherwise on a cold boot.
	if err := h.DB.WithContext(ctx).
		Model(&agentEventRow{}).
		Select("seq").
		Limit(1).
		Scan(&seq).Error; err != nil {
		return fmt.Errorf("eventlog: ping: %w", err)
	}
	return nil
}
