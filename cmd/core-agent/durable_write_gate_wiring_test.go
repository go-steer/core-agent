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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/glebarez/sqlite"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/runner"
)

const durableGateE2EChildEnv = "CORE_AGENT_1593_DURABLE_GATE_CHILD"

func writeScriptedWriteFileTurns(t *testing.T, dir, targetPath, content string) string {
	t.Helper()
	lines := []map[string]any{
		{
			"responses": []any{map[string]any{
				"Content": map[string]any{
					"role": "model",
					"parts": []any{map[string]any{
						"functionCall": map[string]any{
							"id":   "call-write-1",
							"name": "write_file",
							"args": map[string]any{
								"path":    targetPath,
								"content": content,
							},
						},
					}},
				},
				"TurnComplete": true,
				"FinishReason": "STOP",
			}},
		},
		{
			"responses": []any{map[string]any{
				"Content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "finished"}},
				},
				"TurnComplete": true,
				"FinishReason": "STOP",
			}},
		},
	}
	var buf bytes.Buffer
	for _, line := range lines {
		raw, err := json.Marshal(line)
		if err != nil {
			t.Fatalf("marshal scripted turn: %v", err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	scriptPath := filepath.Join(dir, "script.jsonl")
	if err := os.WriteFile(scriptPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write script.jsonl: %v", err)
	}
	return scriptPath
}

func makeDurableGateTestState(t *testing.T, tmp, cfgPath, scriptPath, dbPath string, yolo bool) *runState {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s := newRunState(ctx, cancel, runOptions{
		driver: driverOpts{
			prompt: "create target file",
			color:  "never",
			yolo:   yolo,
		},
		workspace: workspaceOpts{
			cfgPath:          cfgPath,
			agentsDirFlag:    filepath.Dir(cfgPath),
			allowPathEntries: []config.PathScopeAllowEntry{{Path: tmp, Access: "rw"}},
		},
		model: modelOpts{
			providerOverride: "scripted",
			scriptPath:       scriptPath,
			noPricingRefresh: true,
		},
		toolCatalog: toolCatalogOpts{
			noBackgroundAgents: true,
			noMCPDigest:        true,
		},
		session: sessionOpts{
			sessionDB:     true,
			sessionDBSet:  true,
			sessionDBPath: dbPath,
		},
		guardrails: guardrailOpts{
			trust: true,
		},
		prompt: promptOpts{
			quiet: true,
		},
	})
	s.flagSet = flag.NewFlagSet("test", flag.ContinueOnError)
	s.stdinIsTTY = func() bool { return false }
	t.Cleanup(s.close)
	return s
}

func pluginNames(a *agent.Agent) []string {
	plugins := a.Plugins()
	names := make([]string, 0, len(plugins))
	for _, p := range plugins {
		if p != nil {
			names = append(names, p.Name())
		}
	}
	return names
}

// TestCLIBinary_WiresOutboxAndWriteGateInOrderAndParksUnapprovedWrite is the
// production-wiring regression test for #1593: it boots cmd/core-agent through
// startupSteps + executeDriver in headless default (ask) mode, asserts both
// plugins are registered in settled order (effects first, approval second),
// proves an unapproved write_file is refused and durably parked in SQLite, and
// proves resuming with operator approval executes write_file once and persists
// the approval Decision.
func TestCLIBinary_WiresOutboxAndWriteGateInOrderAndParksUnapprovedWrite(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	cfgPath := filepath.Join(agentsDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"permissions":{"mode":"ask"}}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	target := filepath.Join(tmp, "gated.txt")
	dbPath := filepath.Join(tmp, "sessions.db")
	scriptPath := writeScriptedWriteFileTurns(t, tmp, target, "approved payload\n")

	s := makeDurableGateTestState(t, tmp, cfgPath, scriptPath, dbPath, false)
	if code := runStartupSteps(s, startupSteps); code != runner.ExitOK {
		t.Fatalf("runStartupSteps exited with %d, want %d", code, runner.ExitOK)
	}
	if code := s.executeDriver(); code != runner.ExitOK {
		t.Fatalf("executeDriver exited with %d, want %d", code, runner.ExitOK)
	}

	if s.agentRef == nil {
		t.Fatalf("agentRef is nil after executeDriver")
	}
	wantOrder := []string{"mast-effects-outbox", approval.PluginName}
	if got := pluginNames(s.agentRef); !slices.Equal(got, wantOrder) {
		t.Fatalf("agent plugins = %v, want settled order %v", got, wantOrder)
	}

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("write_file created %s without approval (err=%v); durable write gate was not active", target, err)
	}

	parks, err := s.eventlogHandle.ListParks(context.Background(), agent.DefaultAppName, "", "")
	if err != nil {
		t.Fatalf("ListParks: %v", err)
	}
	if len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval || len(parks[0].Pending) != 1 {
		t.Fatalf("ListParks = %+v, want 1 session awaiting approval with 1 parked call", parks)
	}
	park := parks[0].Pending[0]
	if park.ProposedTool != "write_file" {
		t.Fatalf("parked ProposedTool = %q, want write_file", park.ProposedTool)
	}

	// Resume the parked call with an explicit operator approval verdict.
	resumeMsg := &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:   park.InterruptID,
				Name: "adk_request_confirmation",
				Response: approval.ConfirmationResponse(approval.Verdict{
					Verdict:  approval.OutcomeApprove,
					Scope:    approval.ScopeOnce,
					Approver: "ops@example.com",
				}),
			},
		}},
	}
	for _, runErr := range s.agentRef.RunContent(context.Background(), resumeMsg) {
		if runErr != nil {
			t.Fatalf("resume RunContent: %v", runErr)
		}
	}

	gotBytes, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("expected target file after operator approval: %v", err)
	}
	if string(gotBytes) != "approved payload\n" {
		t.Fatalf("target content = %q, want %q", string(gotBytes), "approved payload\n")
	}

	afterParks, err := s.eventlogHandle.ListParks(context.Background(), agent.DefaultAppName, "", parks[0].SessionID)
	if err != nil {
		t.Fatalf("ListParks after resume: %v", err)
	}
	if len(afterParks) != 0 {
		t.Fatalf("expected 0 open parks after approval resume, got %+v", afterParks)
	}

	decisions, err := s.eventlogHandle.Decisions.ListDecisions(context.Background(), parks[0].SessionID)
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	if len(decisions) == 0 || decisions[0].Tool != "write_file" || decisions[0].Approver != "ops@example.com" {
		t.Fatalf("persisted decisions = %+v, want write_file approved by ops@example.com", decisions)
	}
}

// TestCLIBinary_YoloExecutesWriteThroughOutbox verifies that --yolo still wires
// both plugins in settled order while letting mutating writes execute without
// parking for human approval.
func TestCLIBinary_YoloExecutesWriteThroughOutbox(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	cfgPath := filepath.Join(agentsDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"permissions":{"mode":"ask"}}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	target := filepath.Join(tmp, "yolo.txt")
	dbPath := filepath.Join(tmp, "sessions.db")
	scriptPath := writeScriptedWriteFileTurns(t, tmp, target, "yolo payload\n")

	s := makeDurableGateTestState(t, tmp, cfgPath, scriptPath, dbPath, true)
	if code := runStartupSteps(s, startupSteps); code != runner.ExitOK {
		t.Fatalf("runStartupSteps exited with %d, want %d", code, runner.ExitOK)
	}
	if code := s.executeDriver(); code != runner.ExitOK {
		t.Fatalf("executeDriver exited with %d, want %d", code, runner.ExitOK)
	}

	wantOrder := []string{"mast-effects-outbox", approval.PluginName}
	if got := pluginNames(s.agentRef); !slices.Equal(got, wantOrder) {
		t.Fatalf("agent plugins = %v, want settled order %v", got, wantOrder)
	}
	gotBytes, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("expected target file in --yolo mode: %v", err)
	}
	if string(gotBytes) != "yolo payload\n" {
		t.Fatalf("target content = %q, want %q", string(gotBytes), "yolo payload\n")
	}
	parks, err := s.eventlogHandle.ListParks(context.Background(), agent.DefaultAppName, "", "")
	if err != nil {
		t.Fatalf("ListParks: %v", err)
	}
	if len(parks) != 0 {
		t.Fatalf("expected 0 parks in --yolo mode, got %+v", parks)
	}
}

// TestCLIBinary_MainProcessRefusesWriteWithoutApproval executes cmd/core-agent's
// real main() entrypoint as a subprocess the way a user runs the binary and
// asserts an unapproved write_file is refused and durably parked in SQLite (#1593).
func TestCLIBinary_MainProcessRefusesWriteWithoutApproval(t *testing.T) {
	if os.Getenv(durableGateE2EChildEnv) == "1" {
		runDurableGateMainChild()
		return
	}
	t.Parallel()

	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	cfgPath := filepath.Join(agentsDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"permissions":{"mode":"ask"}}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	target := filepath.Join(tmp, "should-not-exist.txt")
	dbPath := filepath.Join(tmp, "sessions.db")
	scriptPath := writeScriptedWriteFileTurns(t, tmp, target, "unapproved\n")

	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIBinary_MainProcessRefusesWriteWithoutApproval$", "-test.count=1")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(),
		durableGateE2EChildEnv+"=1",
		"CORE_AGENT_1593_CFG="+cfgPath,
		"CORE_AGENT_1593_SCRIPT="+scriptPath,
		"CORE_AGENT_1593_DB="+dbPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("core-agent main() failed: %v\noutput:\n%s", err, out)
	}

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("core-agent binary wrote %s without approval (err=%v)\noutput:\n%s", target, err, out)
	}

	h, err := eventlog.Open(context.Background(), sqlite.Open(dbPath))
	if err != nil {
		t.Fatalf("eventlog.Open(%s): %v", dbPath, err)
	}
	defer func() { _ = h.Close() }()

	parks, err := h.ListParks(context.Background(), agent.DefaultAppName, "", "")
	if err != nil {
		t.Fatalf("ListParks: %v", err)
	}
	if len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval {
		list, _ := h.Service.List(context.Background(), &session.ListRequest{AppName: agent.DefaultAppName})
		t.Fatalf("ListParks = %+v, want 1 open approval park in session DB (sessions=%d, output=%q)", parks, len(list.Sessions), string(out))
	}
	if len(parks[0].Pending) != 1 || parks[0].Pending[0].ProposedTool != "write_file" {
		t.Fatalf("Pending = %+v, want 1 parked write_file call", parks[0].Pending)
	}
}

func runDurableGateMainChild() {
	os.Args = []string{
		"core-agent",
		"-c", os.Getenv("CORE_AGENT_1593_CFG"),
		"--provider=scripted",
		"--script", os.Getenv("CORE_AGENT_1593_SCRIPT"),
		"--session-db",
		"--session-db-path", os.Getenv("CORE_AGENT_1593_DB"),
		"--no-background-agents",
		"--no-mcp-digest",
		"--no-pricing-refresh",
		"--trust",
		"--quiet",
		"-p", "write the target file",
	}
	main()
	os.Exit(0)
}
