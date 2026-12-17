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

package attach

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestOmitZeroTimeFields_Audit pins the #939 package-wide audit of
// optional time.Time wire fields: every struct field that previously
// carried a no-op `,omitempty` tag now uses `,omitzero` and omits the
// key when zero rather than emitting "0001-01-01T00:00:00Z".
func TestOmitZeroTimeFields_Audit(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 9, 3, 14, 21, 7, 0, time.UTC)

	tests := []struct {
		name        string
		zeroVal     any
		populated   any
		fieldKey    string
		wantZeroSub string // optional exact match for zeroVal
	}{
		{
			name:      "PauseResponse.Since",
			zeroVal:   PauseResponse{Session: "s1", Paused: false, State: AgentStateIdle},
			populated: PauseResponse{Session: "s1", Paused: true, Transitioned: true, State: AgentStatePaused, Since: ts},
			fieldKey:  `"paused_since"`,
		},
		{
			name:      "PauseInfo.Since",
			zeroVal:   PauseInfo{Paused: false},
			populated: PauseInfo{Paused: true, Since: ts},
			fieldKey:  `"paused_since"`,
		},
		{
			name:      "PricingInfo.LastRefresh",
			zeroVal:   PricingInfo{Source: "builtin", KnownModels: 10},
			populated: PricingInfo{Source: "user-external", KnownModels: 10, LastRefresh: ts},
			fieldKey:  `"last_refresh"`,
		},
		{
			name:      "ModelPricing.UpdatedAt",
			zeroVal:   ModelPricing{InputUSDPerMTok: 1.0, OutputUSDPerMTok: 2.0},
			populated: ModelPricing{InputUSDPerMTok: 1.0, OutputUSDPerMTok: 2.0, UpdatedAt: ts},
			fieldKey:  `"updated_at"`,
		},
		{
			name:        "InboxEvent.QueuedAt",
			zeroVal:     InboxEvent{State: InboxStateDequeued, PromptID: "p-1"},
			populated:   InboxEvent{State: InboxStateQueued, PromptID: "p-1", QueuedAt: ts},
			fieldKey:    `"queued_at"`,
			wantZeroSub: `{"state":"dequeued","prompt_id":"p-1"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			zeroRaw, err := json.Marshal(tc.zeroVal)
			if err != nil {
				t.Fatalf("marshal zero: %v", err)
			}
			if strings.Contains(string(zeroRaw), tc.fieldKey) {
				t.Errorf("zero value emitted %s: %s", tc.fieldKey, zeroRaw)
			}
			if strings.Contains(string(zeroRaw), "0001-01-01") {
				t.Errorf("zero value emitted year-1 placeholder: %s", zeroRaw)
			}
			if tc.wantZeroSub != "" && string(zeroRaw) != tc.wantZeroSub {
				t.Errorf("zero value = %s, want %s", zeroRaw, tc.wantZeroSub)
			}

			popRaw, err := json.Marshal(tc.populated)
			if err != nil {
				t.Fatalf("marshal populated: %v", err)
			}
			if !strings.Contains(string(popRaw), tc.fieldKey+`:"2026-09-03T14:21:07Z"`) {
				t.Errorf("populated value missing expected timestamp %s: %s", tc.fieldKey, popRaw)
			}
		})
	}
}

// TestSessionDescriptor_LastTouchedAtZeroStaysOnWire pins the one
// deliberate exception from #939: GET /sessions documents that
// "0001-01-01T00:00:00Z" on last_touched_at means "never touched", so
// the key must remain present even when zero.
func TestSessionDescriptor_LastTouchedAtZeroStaysOnWire(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(sessionDescriptor{
		AppName:     "core-agent",
		UserID:      "alice@example.com",
		SessionID:   "s-1",
		HasEventLog: true,
		Status:      sessionStatusIdle,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"last_touched_at":"0001-01-01T00:00:00Z"`) {
		t.Errorf("zero LastTouchedAt must remain on wire as year-1 never-touched sentinel, got: %s", raw)
	}
}

// TestProtocolVersion_AtLeast1_22 pins the protocol minor bump that
// signals zero time.Time fields are omitted via omitzero (#939).
func TestProtocolVersion_AtLeast1_22(t *testing.T) {
	t.Parallel()
	major, minor, ok := protocolMajorMinor(protocolVersion)
	if !ok {
		t.Fatalf("protocolVersion = %q, not parseable as major.minor", protocolVersion)
	}
	if major < 1 || (major == 1 && minor < 22) {
		t.Errorf("protocolVersion = %q, want >= 1.22.0 (omitzero on optional time.Time fields, #939)", protocolVersion)
	}
}
