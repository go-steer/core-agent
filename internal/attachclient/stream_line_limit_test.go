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

package attachclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestStream_LongEventLine: one /events data line past the old 1 MiB
// scanner bound — a turn whose user event coalesces several large
// queued injects (#1676) — is delivered, and the frames after it too,
// instead of ending the stream on an event every reconnect replays.
func TestStream_LongEventLine(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 3<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: agent\ndata: {\"seq\":1,\"event\":{\"author\":%q}}\n\n", big)
		fmt.Fprint(w, "event: agent\ndata: {\"seq\":2,\"event\":{\"author\":\"user\"}}\n\n")
	}))
	t.Cleanup(srv.Close)
	p, err := ParseURL(srv.URL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	frames, err := New(p, "", 0).Stream(ctx, "/sessions/s", 0)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var seqs []int64
	for f := range frames {
		if f.Seq == 1 && (f.Event == nil || len(f.Event.Author) != len(big)) {
			t.Errorf("seq 1 arrived truncated")
		}
		seqs = append(seqs, f.Seq)
	}
	if fmt.Sprint(seqs) != "[1 2]" {
		t.Errorf("frames = %v, want [1 2]", seqs)
	}
}
