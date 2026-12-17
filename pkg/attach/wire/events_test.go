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

package wire

import (
	"encoding/json"
	"testing"
	"time"
)

// TestInboxEvent_QueuedAtOmitZero pins that InboxEvent omits queued_at
// when zero (the dequeued frame shape in SSE spec §5) and emits it
// when populated (the queued frame shape), #939.
func TestInboxEvent_QueuedAtOmitZero(t *testing.T) {
	t.Parallel()

	dequeued, err := json.Marshal(InboxEvent{
		State:    InboxStateDequeued,
		PromptID: "p-9c4a",
	})
	if err != nil {
		t.Fatalf("marshal dequeued: %v", err)
	}
	if got, want := string(dequeued), `{"state":"dequeued","prompt_id":"p-9c4a"}`; got != want {
		t.Errorf("dequeued = %s, want %s", got, want)
	}

	ts := time.Date(2026, 6, 7, 19, 42, 11, 0, time.UTC)
	queued, err := json.Marshal(InboxEvent{
		State:    InboxStateQueued,
		PromptID: "p-9c4a",
		QueuedAt: ts,
	})
	if err != nil {
		t.Fatalf("marshal queued: %v", err)
	}
	if got, want := string(queued), `{"state":"queued","prompt_id":"p-9c4a","queued_at":"2026-06-07T19:42:11Z"}`; got != want {
		t.Errorf("queued = %s, want %s", got, want)
	}
}
