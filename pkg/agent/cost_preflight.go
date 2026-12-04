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

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"

	adkmodel "google.golang.org/adk/v2/model"

	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type costPreflightContextKey struct{}

// preflightOwner identifies the agent whose model a request comes from,
// by pointer identity. The byte keeps two owners at two addresses: Go may
// give distinct zero-size values the same one.
type preflightOwner struct{ _ byte }

// preflightCall is one model request as the cost checks screening it see
// it. A check installed by a parent agent also screens its subagents'
// requests through the context chain, so the requester is not always the
// agent that installed the check.
type preflightCall struct {
	ctx context.Context
	req *adkmodel.LLMRequest
	// model is the requesting LLM's Name(), consulted when req.Model is
	// empty so a parent's check still prices and settles a child request
	// under the child's model rather than falling back to the parent's.
	model string
	// backend is the requesting agent's billing backend; a subagent on
	// another provider bills there, not on the checking agent's backend.
	backend string
	// owner is the requesting agent. A check may use its own measured
	// conversation only for its own requests: a subagent's request
	// carries the subagent's conversation, not the parent's. nil from a
	// wrapper built outside agent.New.
	owner *preflightOwner
	// settlerTracker and registerSettler, when both non-nil, let a
	// caller that bills usage directly to settlerTracker (such as
	// subagent.go's billSubagentTurn) retire this exact request's
	// preflight estimate on any ancestor Agent sharing that tracker
	// inside the same Agent mutex critical section as the tracker append,
	// rather than matching tracker turn counts that could collide with
	// concurrent unscreened side appends on the same model.
	settlerTracker  *usage.Tracker
	registerSettler func(func(commit func()))
}

// preflightRelease ends a passed check's reservation. produced reports
// whether the request yielded a response carrying usage. Only then will
// that usage reach a tracker and settle the estimate a check keeps for
// it, so a request that errored, was refused by a later check, or
// produced nothing must not leave an estimate behind for usage that will
// never arrive.
type preflightRelease func(produced bool)

// costPreflightCheck screens one model request before it is sent.
type costPreflightCheck func(call preflightCall) (preflightRelease, error)

func withCostPreflight(ctx context.Context, check costPreflightCheck) context.Context {
	if check == nil {
		return ctx
	}
	if parent := costPreflightFromContext(ctx); parent != nil {
		child := check
		check = func(call preflightCall) (preflightRelease, error) {
			parentRelease, err := parent(call)
			if err != nil {
				return nil, err
			}
			childRelease, err := child(call)
			if err != nil {
				// The request is never sent, so nothing will settle
				// the parent's estimate.
				if parentRelease != nil {
					parentRelease(false)
				}
				return nil, err
			}
			return func(produced bool) {
				if childRelease != nil {
					childRelease(produced)
				}
				if parentRelease != nil {
					parentRelease(produced)
				}
			}, nil
		}
	}
	return context.WithValue(ctx, costPreflightContextKey{}, check)
}

func costPreflightFromContext(ctx context.Context) costPreflightCheck {
	if ctx == nil {
		return nil
	}
	check, _ := ctx.Value(costPreflightContextKey{}).(costPreflightCheck)
	return check
}

// wrapCostPreflight wraps any existing costPreflightCheck in ctx with wrap.
// Returns ctx unchanged when ctx carries no check or wrap is nil.
func wrapCostPreflight(ctx context.Context, wrap func(next costPreflightCheck) costPreflightCheck) context.Context {
	if wrap == nil {
		return ctx
	}
	next := costPreflightFromContext(ctx)
	if next == nil {
		return ctx
	}
	return context.WithValue(ctx, costPreflightContextKey{}, wrap(next))
}

// SideUsageSettler pairs screened model requests made by one child or
// autonomous agent under inherited ancestor cost-preflight checks with the
// side-usage appends that bill those requests to a parent tracker, retiring
// each request's preflight estimate atomically with its tracker append so
// unrelated same-model side appends cannot consume it (#1203).
type SideUsageSettler struct {
	q subagentPreflightQueue
}

// AttachSideUsageSettler wraps any inherited cost-preflight check in ctx so
// screened requests made by a (and billed to tracker as side usage) register
// explicit per-request settlers on the returned SideUsageSettler. Returns ctx
// unchanged and a nil settler when a, tracker, or ctx's inherited preflight
// check is nil.
func (a *Agent) AttachSideUsageSettler(ctx context.Context, tracker *usage.Tracker) (context.Context, *SideUsageSettler) {
	if a == nil || tracker == nil || costPreflightFromContext(ctx) == nil {
		return ctx, nil
	}
	s := &SideUsageSettler{}
	return s.q.attach(ctx, a.preflightOwner, tracker), s
}

// AppendSideUsage records a side turn on tracker and atomically retires the
// oldest active preflight estimate registered on s, firing tracker observers
// only after releasing any ancestor preflight mutexes. Safe on a nil receiver
// (falls back to tracker.AppendSideUsage).
func (s *SideUsageSettler) AppendSideUsage(tracker *usage.Tracker, model string, u usage.TurnUsage, p usage.Pricing) usage.Turn {
	if tracker == nil {
		return usage.Turn{}
	}
	if s == nil {
		return tracker.AppendSideUsage(model, u, p)
	}
	var (
		turn   usage.Turn
		notify func()
	)
	s.q.billAndSettle(func() {
		turn, notify = tracker.AppendSideUsageDeferred(model, u, p)
	})
	if notify != nil {
		notify()
	}
	return turn
}

// AppendUsage records a normal conversation turn on tracker and atomically
// retires the oldest active preflight estimate registered on s, firing tracker
// observers only after releasing any ancestor preflight mutexes. Used by the
// fallback path where SubagentOptions.ParentTracker is nil and Inner carries
// the parent's tracker directly. Safe on a nil receiver.
func (s *SideUsageSettler) AppendUsage(tracker *usage.Tracker, model string, u usage.TurnUsage, p usage.Pricing) usage.Turn {
	if tracker == nil {
		return usage.Turn{}
	}
	if s == nil {
		return tracker.AppendUsage(model, u, p)
	}
	var (
		turn   usage.Turn
		notify func()
	)
	s.q.billAndSettle(func() {
		turn, notify = tracker.AppendUsageDeferred(model, u, p)
	})
	if notify != nil {
		notify()
	}
	return turn
}

// DiscardUnbilled retires any already-released preflight entries on s whose
// responses never reached AppendSideUsage (for example, an unbilled stream
// aborted after release). Safe on a nil receiver.
func (s *SideUsageSettler) DiscardUnbilled() {
	if s == nil {
		return
	}
	s.q.retireStaleReleased()
}

type subagentPreflightEntry struct {
	settlers []func(commit func())
	released bool
}

// subagentPreflightQueue pairs each screened model request made by one child
// run with the ancestor preflight settler callbacks that reserved an estimate
// for it, so AppendSideUsage appends to the parent tracker and retires only
// its own request's estimate atomically under the ancestor's preflight mutex
// (#1203).
type subagentPreflightQueue struct {
	mu      sync.Mutex
	entries []*subagentPreflightEntry
}

func (q *subagentPreflightQueue) attach(ctx context.Context, owner *preflightOwner, tracker *usage.Tracker) context.Context {
	if tracker == nil {
		return ctx
	}
	return wrapCostPreflight(ctx, func(next costPreflightCheck) costPreflightCheck {
		return func(call preflightCall) (preflightRelease, error) {
			if call.registerSettler != nil || call.owner != owner {
				return next(call)
			}
			// Retire any already-released entries left behind by an earlier
			// sequential request that never triggered TurnTap.Commit before
			// screening the new request, so neither phantom estimates nor
			// FIFO pairing drift survive into next(call).
			q.retireStaleReleased()

			entry := &subagentPreflightEntry{}
			call.settlerTracker = tracker
			call.registerSettler = func(settle func(commit func())) {
				if settle != nil {
					entry.settlers = append(entry.settlers, settle)
				}
			}
			rel, err := next(call)
			if err != nil {
				return nil, err
			}
			if len(entry.settlers) == 0 {
				return rel, nil
			}
			q.mu.Lock()
			q.entries = append(q.entries, entry)
			q.mu.Unlock()
			return func(produced bool) {
				if !produced {
					q.drop(entry)
				} else {
					q.mu.Lock()
					entry.released = true
					q.mu.Unlock()
				}
				if rel != nil {
					rel(produced)
				}
			}, nil
		}
	})
}

func (q *subagentPreflightQueue) drop(target *subagentPreflightEntry) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, e := range q.entries {
		if e == target {
			q.entries = append(q.entries[:i], q.entries[i+1:]...)
			return
		}
	}
}

func (q *subagentPreflightQueue) retireStaleReleased() {
	q.mu.Lock()
	var stale []*subagentPreflightEntry
	kept := q.entries[:0]
	for _, e := range q.entries {
		if e.released {
			stale = append(stale, e)
		} else {
			kept = append(kept, e)
		}
	}
	q.entries = kept
	q.mu.Unlock()
	for _, e := range stale {
		runPreflightSettlers(e.settlers, nil)
	}
}

// billAndSettle pops the oldest active preflight entry and runs commit inside
// the nested critical sections of every ancestor settler registered for that
// request (outermost ancestor first, matching withCostPreflight's evaluation
// order). External tracker observers must run after billAndSettle returns.
func (q *subagentPreflightQueue) billAndSettle(commit func()) {
	q.mu.Lock()
	var settlers []func(commit func())
	if len(q.entries) > 0 {
		settlers = q.entries[0].settlers
		q.entries = q.entries[1:]
	}
	q.mu.Unlock()
	runPreflightSettlers(settlers, commit)
}

func runPreflightSettlers(settlers []func(commit func()), commit func()) {
	run := commit
	for i := len(settlers) - 1; i >= 0; i-- {
		s, next := settlers[i], run
		run = func() { s(next) }
	}
	if run != nil {
		run()
	}
}

type costPreflightError struct{ reason string }

func (e *costPreflightError) Error() string { return e.reason }

// requestUsageHistory tracks the most recent measured request and the
// tool results appended since it for a subagent without its own tracker.
type requestUsageHistory struct {
	mu                  sync.Mutex
	model               string
	inputTokens         int
	cachedInputTokens   int
	pendingContextBytes int
	measured            bool
}

func (h *requestUsageHistory) record(model string, u usage.TurnUsage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	u = u.Clamped()
	h.model = model
	h.inputTokens = u.InputTokens
	h.cachedInputTokens = u.CachedInputTokens
	h.pendingContextBytes = 0
	h.measured = h.inputTokens > 0
}

func (h *requestUsageHistory) addPendingContextBytes(n int) {
	if n > 0 {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.pendingContextBytes += n
	}
}

func (h *requestUsageHistory) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inputTokens = 0
	h.cachedInputTokens = 0
	h.pendingContextBytes = 0
	h.measured = false
}

func (h *requestUsageHistory) estimate(model string) (tokens, cached int, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.measured || h.model != model {
		return 0, 0, false
	}
	tokens = h.inputTokens + usage.EstimateTokensFromBytes(h.pendingContextBytes)
	return tokens, h.cachedInputTokens, true
}

// estimateRequestInput returns the larger of the previous measured
// conversation size (plus its unmeasured tail) and a byte-based estimate
// of this request. Observed cache reads are priced at the cache-read rate.
//
// tracker and history must describe the conversation this request
// continues. A check screening another agent's request passes neither:
// that request carries its own, usually much smaller, context, and
// pricing it at the checking agent's window refused a 25-token request
// after a 400K-token turn.
func estimateRequestInput(req *adkmodel.LLMRequest, model string, tracker *usage.Tracker, history *requestUsageHistory) (tokens, cached int, ok bool) {
	if req == nil {
		return 0, 0, false
	}
	requestTokens, ok := estimateSerializedRequestTokens(req)
	if !ok {
		return 0, 0, false
	}
	tokens = requestTokens

	var measured bool
	if history != nil {
		var historyTokens, historyCached int
		historyTokens, historyCached, measured = history.estimate(model)
		if measured {
			if historyTokens > tokens {
				tokens = historyTokens
			}
			cached = historyCached
		}
	}
	// Skip tracker.Last() when ResetContextWindowFill is active (#1298):
	// compaction or a checkpoint sliced history and invalidated the
	// pre-boundary prompt-cache prefix, so reusing Last().CachedInputTokens
	// would price an uncached post-compaction request at the cache-read rate.
	if !measured && tracker != nil && !tracker.ContextWindowFillReset() {
		if last, hasLast := tracker.Last(); hasLast && (last.Model == model || last.RequestedModel == model) {
			historyTokens, _ := tracker.ContextWindowUsedEstimated()
			if historyTokens > tokens {
				tokens = historyTokens
			}
			cached = last.CachedInputTokens
		}
	}
	if cached > tokens {
		cached = tokens
	}
	return tokens, cached, true
}

func estimateSerializedRequestTokens(req *adkmodel.LLMRequest) (int, bool) {
	encoded, err := json.Marshal(struct {
		Contents any `json:"contents,omitempty"`
		Config   any `json:"config,omitempty"`
	}{
		Contents: req.Contents,
		Config:   req.Config,
	})
	if err != nil {
		return 0, false
	}
	if len(encoded) == 0 {
		return 0, false
	}
	return usage.EstimateTokensFromBytes(len(encoded)), true
}

// estimateInputCost prices a request's estimated input. Callers check
// price.Unpriced first: an unpriced model is not screened at all (see
// warnUnpricedOnce), because a refusal per request would trip the turn
// for a configuration problem no reset can fix.
func estimateInputCost(req *adkmodel.LLMRequest, model string, tracker *usage.Tracker, history *requestUsageHistory, price usage.Pricing) (float64, error) {
	tokens, cached, ok := estimateRequestInput(req, model, tracker, history)
	if !ok {
		return 0, &costPreflightError{reason: fmt.Sprintf("could not estimate input tokens for model %q; refusing the request while a cost budget is active", model)}
	}
	return price.CostUSDWithCache(tokens-cached, cached, 0), nil
}

func isCostPreflightError(err error) bool {
	var target *costPreflightError
	return errors.As(err, &target)
}

// warnUnpricedOnce logs, once per model and backend for this agent, that
// a cost ceiling cannot screen a model nobody prices.
//
// The ceiling checks skip such a request rather than refuse it. Pricing
// is a property of the configuration, not of a turn, so the place to
// stop it is where the operator configured it: startup refuses an
// operator-set ceiling over an unpriced model, and so do /model and a
// runtime spawn. A model that still arrives here got past those doors.
// Refusing it per request, as this check first did, tripped the turn at
// $0 spent and advanced the guardrail streak, and three such turns
// halted a session that no reset could revive while the model stayed
// unpriced. It never counts toward the streak.
func (a *Agent) warnUnpricedOnce(model, backend string) {
	if a == nil {
		return
	}
	key := backend + "/" + model
	a.mu.Lock()
	if a.unpricedWarned[key] {
		a.mu.Unlock()
		return
	}
	if a.unpricedWarned == nil {
		a.unpricedWarned = make(map[string]bool)
	}
	a.unpricedWarned[key] = true
	a.mu.Unlock()
	log.Printf("agent:%s %s", a.logSessionSuffix(), unpricedCeilingWarning(model, backend))
}

// unpricedCeilingWarning is the runtime half of the unpriced-model
// message. It names the same remedies as the startup refusal in
// cmd/core-agent (unpricedCeilingWhy), so an operator sees one story.
// The $0 remedy is model.pricing: core-models rejects all-zero
// models[].rates when it loads a profile.
func unpricedCeilingWarning(model, backend string) string {
	where := ""
	if backend != "" {
		where = fmt.Sprintf(" on backend %q", backend)
	}
	return fmt.Sprintf("cost ceiling: model %q%s has no price, so the ceiling cannot screen its requests and counts its calls as $0. "+
		"Set model.pricing for it (zero rates are fine there for a self-hosted model you don't pay per token for), "+
		"declare real models[].rates in its provider profile, or drop the ceiling",
		model, where)
}
