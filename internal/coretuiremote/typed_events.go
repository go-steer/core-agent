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

// Typed event-stream subscriber for SSE protocol v1.1.0 — projects
// attach.* payloads carried on attach.Frame.TypedData into
// coretui.Event's push-mode fields. See
// docs/site/content/docs/reference/attach-events.md and core-tui's
// docs/sse-event-stream-protocol.md for the wire contract.
//
// Layering: attachclient is the transport layer (unmarshal SSE
// frames into attach.* types); this file is the projection layer
// (attach.* → coretui.* with identical-shape struct copies). Keeping
// the two separate means attachclient stays UI-library-agnostic
// (other consumers — web TUI, IDE plugin — could reuse it without
// pulling core-tui).
//
// Forward compatibility: unknown event types and decode errors are
// dropped silently (per spec §3) rather than crashing the stream.
// Adding a new typed event = adding its case in client.go's
// parseStreamFrame + a new case in translateTypedFrame.

package coretuiremote

import (
	coretui "github.com/go-steer/core-tui/tui"

	"github.com/go-steer/core-agent/v3/pkg/attach"
)

// consumeTypedFrame handles one typed (non-legacy) SSE frame on behalf
// of the Run / Events read loops. Most frames project straight into a
// coretui.Event via translateTypedFrame; the ones that drive an
// adapter-side capability instead of the chat transcript are absorbed
// here and reported as "nothing to yield".
//
// `wake` is the first of those (#802). core-tui consumes it through the
// WakeRequester channel, not through the event stream, because it is
// an out-of-band attention signal rather than something that belongs in
// the transcript — coretui.Event has no field for it and inventing a
// synthetic text row would put "a subagent finished" in the middle of
// the model's output.
//
// Kept as a method next to the pure projection function so the loops
// have exactly one call site per frame and a future side-effecting
// frame type has an obvious home rather than a second special case
// inlined in two loops.
// `pause` is the second, and differs from `wake` in that it does both:
// the frame updates the adapter's cached gate state AND projects into
// the transcript. core-tui wants both halves and says why — the event is
// what makes a transition render immediately, PauseState is what makes a
// TUI attaching to an already-held session render the banner at all.
// `capabilities` is absorbed for its protocol_version, which the prompt
// bridge reads to decide whether this daemon can take a deny's reason
// (#1165), and failure_rows.go reads to decide whether to render the
// durable failure rows (#1258); it never renders.
func (a *Adapter) consumeTypedFrame(frame attach.Frame) (coretui.Event, bool) {
	// A guardrail-trip or turn-error whose durable row already rendered
	// (#1258) is the same failure a second time.
	if !a.firstSighting(typedFailureEventID(frame)) {
		return coretui.Event{}, false
	}
	if frame.Type == attach.EventWake {
		a.signalWake()
		return coretui.Event{}, false
	}
	if frame.Type == attach.EventCapabilities {
		if p, ok := frame.TypedData.(*attach.Capabilities); ok && p != nil {
			a.mu.Lock()
			a.daemonProtocol = p.ProtocolVersion
			a.mu.Unlock()
			if a.protocolKnown != nil {
				a.protocolOnce.Do(func() { close(a.protocolKnown) })
			}
		}
		return coretui.Event{}, false
	}
	if frame.Type == attach.EventPause {
		if p, ok := frame.TypedData.(*attach.PauseEvent); ok && p != nil {
			a.applyPauseEvent(p)
		}
	}
	return translateTypedFrame(frame)
}

// translateTypedFrame projects an attach.Frame carrying a typed
// SSE payload (StatusUpdate / UsageUpdate / InboxEvent /
// TurnComplete / TurnError / PauseEvent / GuardrailTrip /
// Capabilities) into a coretui.Event with the matching push-mode
// field set. Returns false when the frame's Type is unrecognized,
// TypedData is nil, or the payload is of an unexpected concrete
// type — caller skips the emit.
//
// Capabilities is intentionally a no-op for v1: it's a handshake
// frame consumed only by the future RemoteTransport=Auto
// negotiation (Phase 2 in core-tui's design). Ignoring it now
// keeps the stream flowing without crashing on the legitimately-
// expected first frame of every session.
func translateTypedFrame(frame attach.Frame) (coretui.Event, bool) {
	switch frame.Type {
	case attach.EventStatusUpdate:
		p, ok := frame.TypedData.(*attach.StatusUpdate)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		return coretui.Event{StatusUpdate: statusUpdateToCoreTui(p)}, true
	case attach.EventUsageUpdate:
		p, ok := frame.TypedData.(*attach.UsageUpdate)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		ev := coretui.Event{UsageUpdate: usageUpdateToCoreTui(p)}
		// Per-turn info piggybacks on the same Event so core-tui's
		// per-turn footer updates from the authoritative server-side
		// number instead of the adapter's applyPricing estimate. The
		// framework's emitEvent fans out both usageMsg (for
		// currentCost) and usageUpdateMsg (for sessionUsage) from a
		// single Event that has both fields set.
		if p.LastTurn != nil {
			ev.Usage = &coretui.Usage{
				InputTokens:  p.LastTurn.TokensIn,
				OutputTokens: p.LastTurn.TokensOut,
			}
			ev.CostUSD = p.LastTurn.CostUSD
			ev.Model = p.LastTurn.Model
		}
		return ev, true
	case attach.EventInbox:
		p, ok := frame.TypedData.(*attach.InboxEvent)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		return coretui.Event{Inbox: inboxEventToCoreTui(p)}, true
	case attach.EventTurnComplete:
		p, ok := frame.TypedData.(*attach.TurnComplete)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		return coretui.Event{TurnComplete: turnCompleteToCoreTui(p)}, true
	case attach.EventTurnError:
		p, ok := frame.TypedData.(*attach.TurnError)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		return coretui.Event{TurnError: turnErrorToCoreTui(p)}, true
	case attach.EventPause:
		p, ok := frame.TypedData.(*attach.PauseEvent)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		return coretui.Event{Pause: pauseEventToCoreTui(p)}, true
	case attach.EventGuardrailTrip:
		p, ok := frame.TypedData.(*attach.GuardrailTrip)
		if !ok || p == nil {
			return coretui.Event{}, false
		}
		return coretui.Event{GuardrailTrip: guardrailTripToCoreTui(p)}, true
	case attach.EventCapabilities:
		// Phase 2 will read this to negotiate poll-vs-push. For now,
		// acknowledge the frame and drop it so the stream stays
		// flowing without emitting a no-op coretui.Event.
		return coretui.Event{}, false
	case attach.EventWatchdogAlert:
		// Protocol v1.21.0 (#713): advisory watchdog-alert frames have no
		// push-mode field on pinned coretui.Event yet (critical cuts and
		// halts still surface via EventGuardrailTrip). Acknowledge and drop
		// cleanly until core-tui adds a dedicated WatchdogAlert slot.
		return coretui.Event{}, false
	default:
		return coretui.Event{}, false
	}
}

func statusUpdateToCoreTui(p *attach.StatusUpdate) *coretui.StatusUpdate {
	return &coretui.StatusUpdate{
		Model:      p.Model,
		Provider:   p.Provider,
		PermMode:   p.PermMode,
		TurnState:  p.TurnState,
		ContextPct: p.ContextPct,
	}
}

func usageUpdateToCoreTui(p *attach.UsageUpdate) *coretui.UsageUpdate {
	out := &coretui.UsageUpdate{
		TokensInTotal:  p.TokensInTotal,
		TokensOutTotal: p.TokensOutTotal,
		CostUSDTotal:   p.CostUSDTotal,
		TurnsTotal:     p.TurnsTotal,
	}
	if len(p.ByModel) > 0 {
		out.ByModel = make(map[string]coretui.UsageByModel, len(p.ByModel))
		for model, bucket := range p.ByModel {
			out.ByModel[model] = coretui.UsageByModel{
				TokensIn:  bucket.TokensIn,
				TokensOut: bucket.TokensOut,
				CostUSD:   bucket.CostUSD,
				Turns:     bucket.Turns,
			}
		}
	}
	return out
}

func inboxEventToCoreTui(p *attach.InboxEvent) *coretui.InboxEvent {
	return &coretui.InboxEvent{
		State:    p.State,
		PromptID: p.PromptID,
		QueuedAt: p.QueuedAt,
	}
}

// turnCompleteToCoreTui projects the optional-cost attach.TurnComplete
// into coretui.TurnSummary. attach uses *float64 for cost (nil =
// "cost deferred, see next usage-update" per spec v1.1.0 §2.5);
// coretui uses float64 with the same 0-means-deferred contract.
// nil → 0 collapses to the documented deferred signal; populated
// values pass through.
func turnCompleteToCoreTui(p *attach.TurnComplete) *coretui.TurnSummary {
	out := &coretui.TurnSummary{
		PromptID:  p.PromptID,
		Model:     p.Model,
		TokensIn:  p.TokensIn,
		TokensOut: p.TokensOut,
		LatencyMs: p.LatencyMs,
	}
	if p.CostUSD != nil {
		out.CostUSD = *p.CostUSD
	}
	return out
}

// guardrailTripToCoreTui projects the v1.13.0 guardrail-trip payload
// across the module boundary field-for-field. No translation to do and
// deliberately none invented: Guardrail carries the daemon's own
// vocabulary (`watchdog` / `cost_ceiling`), which core-tui matches
// against its GuardrailWatchdog / GuardrailCostCeiling constants and
// otherwise renders as given, and Reason is operator-facing prose the
// guardrail wrote — an adapter that reworded either would be putting
// this side's guess in front of the producer's answer.
//
// HaltedTurn is the field that has to survive the hop intact. core-tui
// arms a one-shot absorb off it so the `canceled` turn-error that
// follows an in-turn halt renders nothing; drop it and every halt
// paints a contentless cancel block under the row that just explained
// itself. It is a plain bool on both sides with no zero-value
// ambiguity — false means the turn completed and `turn-complete`
// follows, which is a real answer and not an absent one.
func guardrailTripToCoreTui(p *attach.GuardrailTrip) *coretui.GuardrailTrip {
	return &coretui.GuardrailTrip{
		Guardrail:  p.Guardrail,
		Reason:     p.Reason,
		HaltedTurn: p.HaltedTurn,
	}
}

func turnErrorToCoreTui(p *attach.TurnError) *coretui.TurnError {
	return &coretui.TurnError{
		Kind:      p.Kind,
		Code:      p.Code,
		Message:   p.Message,
		Retryable: p.Retryable,
		Hint:      p.Hint,
	}
}
