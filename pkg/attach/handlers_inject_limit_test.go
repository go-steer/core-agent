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
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/config"
)

// The POST /inject body cap is configurable (#1676). It was a fixed
// 8 KiB, sized for operator nudges, and a monitor that opens an
// incident session with its evidence in the first inject had to
// squeeze that evidence under it. /resume shares the cap (its steer
// text is an injected message); /wake keeps its own fixed 8 KiB.

// jsonBodyOfSize returns a JSON object {"<field>":"xxx..."} that is
// exactly total bytes long, so a test can sit on either side of a cap
// to the byte rather than somewhere near it.
func jsonBodyOfSize(t *testing.T, field string, total int64) []byte {
	t.Helper()
	prefix := fmt.Sprintf(`{%q:"`, field)
	const suffix = `"}`
	pad := total - int64(len(prefix)+len(suffix))
	if pad < 1 {
		t.Fatalf("jsonBodyOfSize(%q, %d): too small for the envelope", field, total)
	}
	body := prefix + strings.Repeat("x", int(pad)) + suffix
	if int64(len(body)) != total {
		t.Fatalf("jsonBodyOfSize built %d bytes, want %d", len(body), total)
	}
	return []byte(body)
}

// postBody POSTs raw bytes and returns the status and response body.
func postBody(t *testing.T, url string, body []byte) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// limitFixture registers ag on a server built from opts and returns
// the session base URL (.../sessions/core-agent/s1).
func limitFixture(t *testing.T, ag Registrant, opts Options) string {
	t.Helper()
	reg := NewSessionRegistry()
	if _, err := reg.Register(ag); err != nil {
		t.Fatal(err)
	}
	base, cleanup := startTestServerOpts(t, reg, opts)
	t.Cleanup(cleanup)
	return base + "/sessions/core-agent/s1"
}

// assertCap checks that a body of exactly limit bytes is accepted and
// one byte more is refused the way an over-cap body always has been:
// 400 with "request body too large (max N bytes)".
func assertCap(t *testing.T, url, field string, limit int64) {
	t.Helper()
	if code, body := postBody(t, url, jsonBodyOfSize(t, field, limit)); code != http.StatusOK {
		t.Errorf("%d-byte body (at the cap): status %d, want 200: %s", limit, code, body)
	}
	code, body := postBody(t, url, jsonBodyOfSize(t, field, limit+1))
	if code != http.StatusBadRequest {
		t.Errorf("%d-byte body (cap+1): status %d, want 400", limit+1, code)
	}
	if want := fmt.Sprintf("request body too large (max %d bytes)", limit); !strings.Contains(body, want) {
		t.Errorf("%d-byte body (cap+1): body %q, want it to contain %q", limit+1, body, want)
	}
}

func TestInjectLimit_DefaultIs64KiB(t *testing.T) {
	t.Parallel()
	if DefaultMaxInjectBytes != 64*1024 {
		t.Fatalf("DefaultMaxInjectBytes = %d, want %d", DefaultMaxInjectBytes, 64*1024)
	}
	ag := &stubRegistrant{app: "core-agent", user: "u", sid: "s1"}
	base := limitFixture(t, ag, Options{})

	// The case #1676 was filed for: a machine payload well past the
	// old 8 KiB cap goes through on a default listener.
	if code, body := postBody(t, base+"/inject", jsonBodyOfSize(t, "message", 32*1024)); code != http.StatusOK {
		t.Errorf("32 KiB inject on a default listener: status %d, want 200: %s", code, body)
	}
	assertCap(t, base+"/inject", "message", DefaultMaxInjectBytes)
}

func TestInjectLimit_ConfiguredValueIsHonoured(t *testing.T) {
	t.Parallel()
	for _, limit := range []int64{1024, 96 * 1024} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			t.Parallel()
			ag := &stubRegistrant{app: "core-agent", user: "u", sid: "s1"}
			base := limitFixture(t, ag, Options{MaxInjectBytes: limit})
			assertCap(t, base+"/inject", "message", limit)
		})
	}
}

// /resume carries an injected message (the steer text), so it follows
// the same configured cap rather than a constant of its own.
func TestInjectLimit_ResumeSharesTheCap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		opts  Options
		limit int64
	}{
		{"default", Options{}, DefaultMaxInjectBytes},
		{"configured", Options{MaxInjectBytes: 2048}, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag := &pausingRegistrant{stubRegistrant: stubRegistrant{app: "core-agent", user: "u", sid: "s1"}}
			base := limitFixture(t, ag, tc.opts)
			assertCap(t, base+"/resume", "steer", tc.limit)
		})
	}
}

// /wake keeps its fixed 8 KiB cap whatever the inject cap is: a wake
// that carries real context should be an inject.
func TestInjectLimit_WakeUnchanged(t *testing.T) {
	t.Parallel()
	if wakeMaxBytes != 8*1024 {
		t.Fatalf("wakeMaxBytes = %d, want %d", wakeMaxBytes, 8*1024)
	}
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"default inject cap", Options{}},
		{"raised inject cap", Options{MaxInjectBytes: MaxInjectBytesCeiling}},
		{"lowered inject cap", Options{MaxInjectBytes: 1024}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag := &stubRegistrant{app: "core-agent", user: "u", sid: "s1"}
			base := limitFixture(t, ag, tc.opts)
			assertCap(t, base+"/wake", "prompt", wakeMaxBytes)
		})
	}
}

// TestInjectLimit_Ceiling: a cap above MaxInjectBytesCeiling is refused,
// so one inject, even grown six-fold by JSON escaping, stays a small
// share of the /events line attachclient reads (maxSSELine, 16 MiB) —
// room for a turn whose event coalesces many queued injects. The
// config package bounds the field with the same number.
func TestInjectLimit_Ceiling(t *testing.T) {
	t.Parallel()
	if MaxInjectBytesCeiling != config.AttachMaxInjectBytesCeiling {
		t.Fatalf("MaxInjectBytesCeiling = %d, config.AttachMaxInjectBytesCeiling = %d: they must match", MaxInjectBytesCeiling, config.AttachMaxInjectBytesCeiling)
	}
	const scannerMax, envelope = 1 << 20, 64 << 10
	if 6*MaxInjectBytesCeiling+envelope > scannerMax {
		t.Fatalf("worst-case encoded inject %d B plus envelope exceeds the client's %d B line limit", 6*MaxInjectBytesCeiling, scannerMax)
	}
	if _, err := NewServer(Options{Registry: NewSessionRegistry(), Addr: "127.0.0.1:0", MaxInjectBytes: MaxInjectBytesCeiling + 1}); err == nil {
		t.Fatal("NewServer(MaxInjectBytes: ceiling+1): want error, got nil")
	}
	ag := &stubRegistrant{app: "core-agent", user: "u", sid: "s1"}
	base := limitFixture(t, ag, Options{MaxInjectBytes: MaxInjectBytesCeiling})
	assertCap(t, base+"/inject", "message", MaxInjectBytesCeiling)
}

func TestInjectLimit_NegativeIsRejected(t *testing.T) {
	t.Parallel()
	_, err := NewServer(Options{Registry: NewSessionRegistry(), Addr: "127.0.0.1:0", MaxInjectBytes: -1})
	if err == nil {
		t.Fatal("NewServer(MaxInjectBytes: -1): want error, got nil")
	}
	if !strings.Contains(err.Error(), "MaxInjectBytes") {
		t.Errorf("error %q does not name MaxInjectBytes", err)
	}
}

// A handlers built as a struct literal (as many tests here do) has a
// zero cap field; that must mean the default, not "refuse every body".
func TestInjectLimit_ZeroValueHandlersUseTheDefault(t *testing.T) {
	t.Parallel()
	if got := (&handlers{}).maxInjectBytes(); got != DefaultMaxInjectBytes {
		t.Errorf("zero-value handlers cap = %d, want DefaultMaxInjectBytes (%d)", got, DefaultMaxInjectBytes)
	}
	if got := (&handlers{injectMaxBytes: 1024}).maxInjectBytes(); got != 1024 {
		t.Errorf("configured handlers cap = %d, want 1024", got)
	}
}
