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

package permissions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/config"
)

// TestAC1_ProtectedSessionDBAndTrustStore verifies that sessions.db (including
// -wal/-shm sidecars and custom --session-db paths) and trusted_workspaces.json
// are refused for read_file, read_many_files, and grep in all modes (#1749).
func TestAC1_ProtectedSessionDBAndTrustStore(t *testing.T) {
	t.Parallel()
	proj := t.TempDir()
	coreHome := filepath.Join(t.TempDir(), ".core-agent")
	if err := os.MkdirAll(coreHome, 0o755); err != nil {
		t.Fatal(err)
	}
	customDB := filepath.Join(t.TempDir(), "custom-sessions.db")
	targets := []string{
		filepath.Join(coreHome, "sessions.db"),
		filepath.Join(coreHome, "sessions.db-wal"),
		filepath.Join(coreHome, "sessions.db-shm"),
		filepath.Join(coreHome, config.TrustStoreFileName),
		customDB,
		customDB + "-wal",
		customDB + "-shm",
	}
	for _, p := range targets {
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, mode := range []Mode{ModeAsk, ModeYolo} {
		cfg := config.DefaultConfig()
		cfg.Permissions.Mode = string(mode)
		g, err := FromConfig(cfg, proj, coreHome, &fakePrompter{decision: DecisionAllowAlways})
		if err != nil {
			t.Fatalf("FromConfig(%s): %v", mode, err)
		}
		g.ProtectCredentialFiles(config.ProtectedStateFiles("", customDB)...)

		ctx := context.Background()
		for _, tool := range []string{"read_file", "read_many_files", "grep"} {
			for _, p := range targets {
				if err := g.CheckFileRead(ctx, tool, p); !errors.Is(err, ErrCredentialFile) {
					t.Errorf("mode=%s %s(%q): got %v, want ErrCredentialFile", mode, tool, p, err)
				}
			}
		}
		// Non-sensitive files in ~/.core-agent (e.g. AGENTS.md) stay readable.
		agentsMD := filepath.Join(coreHome, "AGENTS.md")
		if err := os.WriteFile(agentsMD, []byte("# notes\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := g.CheckFileRead(ctx, "read_file", agentsMD); err != nil {
			t.Errorf("mode=%s read_file(AGENTS.md): got %v, want nil", mode, err)
		}
	}
}

// TestAC3_BundleReadOnlyPathAwareBash verifies that built-in read_only bash
// allow rules escalate on out-of-scope or credential paths (including flags,
// --, tilde expansion, symlinks, and traversal) while keeping in-workspace
// reads allowed (#1749).
func TestAC3_BundleReadOnlyPathAwareBash(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	proj := t.TempDir()
	coreHome := filepath.Join(home, ".core-agent")
	awsDir := filepath.Join(home, ".aws")
	sshDir := filepath.Join(home, ".ssh")
	for _, d := range []string{coreHome, awsDir, sshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	awsCreds := filepath.Join(awsDir, "credentials")
	sshKey := filepath.Join(sshDir, "id_rsa")
	sessDB := filepath.Join(coreHome, "sessions.db")
	readme := filepath.Join(proj, "README.md")
	for _, f := range []string{awsCreds, sshKey, sessDB, readme} {
		if err := os.WriteFile(f, []byte("data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wsLink := filepath.Join(proj, "cred-link")
	if err := os.Symlink(awsCreds, wsLink); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Safety.BashSearchGate = config.BashSearchGateAllow
	g, err := FromConfig(cfg, proj, coreHome, nil)
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	ctx := context.Background()

	// Out-of-scope / credential reads must escalate (ErrNoPrompter without prompter).
	mustEscalate := []string{
		"cat ~/.aws/credentials",
		"cat ~/.ssh/id_rsa",
		"sort ~/.aws/credentials",
		"cut -c1-999 ~/.ssh/id_rsa",
		"uniq ~/.aws/credentials",
		"grep . ~/.aws/credentials",
		"cat /etc/shadow",
		"cat -- ~/.aws/credentials",
		"cat -n ~/.aws/credentials",
		"/bin/cat ~/.aws/credentials",
		"cat ~/../../etc/passwd",
		"cat ./cred-link",
		"head -n 5 ~/.aws/credentials",
		"tail -n 5 ~/.aws/credentials",
		"wc -l ~/.aws/credentials",
		"file ~/.aws/credentials",
		"ls ~/.ssh",
		"tree ~/.ssh",
		// Skeptic F2/F3 bypass shapes:
		"cat {~/.aws/credentials,/dev/null}",
		"cat ~alice/.ssh/id_rsa",
		"cat cred-lin?",
		"grep --color . ~/.aws/credentials",
		"grep -ie. ~/.aws/credentials",
		"grep --regex=. ~/.aws/credentials",
		"uniq --group ~/.aws/credentials",
		"cat ~/.core-agent/sess*",
		"grep -ra . ~/.core-agent",
		// Skeptic pass-2 N1 bypass shapes:
		"wc --files0=~/.aws/credentials",
		"wc --f=~/.aws/credentials",
		"sort --files0=~/.aws/credentials",
		"du --files0=~/.aws/credentials",
		"file --files=~/.aws/credentials",
		"find -files0-from ~/.aws/credentials",
		"rg -re ~/.aws/credentials -e ^",
		"ls -T ~/.ssh",
		"grep -v ../something/.aws/c*",
		// Surveyor blocking finding: clustered short flags with attached paths:
		"file -bf/etc/shadow",
		"grep -if/etc/shadow ./README.md",
		"file -bf~/.aws/credentials",
		"file -bf../secret",
		// Surveyor incremental findings: backslash-escaped paths & bare short-flag filenames:
		`cat ~/.core-agent/sessions\.db`,
		`cat ~/.core-agent/trusted_workspaces\.json`,
		`cat "./a\\b"`,
		"grep -fcred-link ./README.md",
		"grep -ifcred-link ./README.md",
		"file -mcred-link ./README.md",
		"sort --files0-from=README.md",
		"du --files0-from=README.md",
	}
	for _, cmd := range mustEscalate {
		err := g.CheckBash(ctx, cmd)
		if !errors.Is(err, ErrNoPrompter) {
			t.Errorf("CheckBash(%q) = %v, want ErrNoPrompter (escalate in ask mode)", cmd, err)
		}
	}

	// Daemon session DB via bash must be refused with ErrCredentialFile.
	if err := g.CheckBash(ctx, "cat ~/.core-agent/sessions.db"); !errors.Is(err, ErrCredentialFile) {
		t.Errorf("CheckBash(cat ~/.core-agent/sessions.db) = %v, want ErrCredentialFile", err)
	}

	// In-workspace reads remain auto-allowed cleanly.
	mustAllow := []string{
		"cat ./README.md",
		"cat README.md",
		"head -n 5 ./README.md",
		"tail -n 5 ./README.md",
		"sort ./README.md",
		"uniq ./README.md",
		"wc -l ./README.md",
		"ls -la",
		"pwd",
		"find . -name '*.go'",
		"grep -E 'a{2}' ./README.md",
		`grep '\d+' ./README.md`,
	}
	for _, cmd := range mustAllow {
		if err := g.CheckBash(ctx, cmd); err != nil {
			t.Errorf("in-workspace CheckBash(%q) = %v, want nil", cmd, err)
		}
	}
}

// TestAC4_BashControlPlaneProtection verifies that bash commands targeting
// control-plane paths require PromptKindControlPlaneWrite in all modes,
// including yolo and matching allow grants (#1749).
func TestAC4_BashControlPlaneProtection(t *testing.T) {
	t.Parallel()
	proj := t.TempDir()
	for _, d := range []string{filepath.Join(proj, ".agents"), filepath.Join(proj, ".git", "hooks")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cmds := []string{
		"echo x > .agents/config.json",
		"echo x >> .git/hooks/pre-commit",
		"tee .agents/mcp.json",
		"cp /tmp/x .agents/config.json",
		"mv /tmp/x .git/hooks/post-checkout",
		"sh -c 'echo x > .agents/config.json'",
		"echo x > .Git/config",
		"echo x > .gitattributes",
		"echo x > .gitmodules",
		// Skeptic F5 directory-destination and cd shapes:
		"cp /tmp/config.json .agents/",
		"mv /tmp/AGENTS.md .",
		"cd .agents && echo x > config.json",
		// Skeptic pass-2 N2/N3 shapes:
		"echo x >& .agents/config.json",
		"cd /nonexistent; echo x > .agents/config.json",
		"cd .agents; cd /nonexistent; echo x > config.json",
		// Surveyor backslash-escaped command/wrapper verbs:
		`\cp /tmp/x .agents/config.json`,
		`\tee .agents/mcp.json`,
		`\sh -c 'echo x > .agents/config.json'`,
		`echo x > .agents/config\.json`,
		`env -S 'tee .agents/config.json'`,
	}

	ctx := WithWorkDir(context.Background(), proj)
	for _, mode := range []Mode{ModeYolo, ModeAllow} {
		cfg := config.DefaultConfig()
		cfg.Permissions.Mode = string(mode)
		cfg.Permissions.Allow = []string{"bash:*"}
		gNoPrompt, err := FromConfig(cfg, proj, "", nil)
		if err != nil {
			t.Fatalf("FromConfig(%s): %v", mode, err)
		}
		for _, cmd := range cmds {
			if err := gNoPrompt.CheckBash(ctx, cmd); !errors.Is(err, ErrControlPlaneWrite) {
				t.Errorf("mode=%s no-prompter CheckBash(%q) = %v, want ErrControlPlaneWrite", mode, cmd, err)
			}
		}

		p := &fakePrompter{decision: DecisionAllowOnce}
		gPrompt, err := FromConfig(cfg, proj, "", p)
		if err != nil {
			t.Fatalf("FromConfig(%s, prompter): %v", mode, err)
		}
		for _, cmd := range cmds {
			if mode == ModeAllow && cmd != "tee .agents/mcp.json" && cmd != "cp /tmp/x .agents/config.json" && cmd != "mv /tmp/x .git/hooks/post-checkout" && cmd != "cp /tmp/config.json .agents/" && cmd != "mv /tmp/AGENTS.md ." && cmd != "sh -c 'echo x > .agents/config.json'" && cmd != `\cp /tmp/x .agents/config.json` && cmd != `\tee .agents/mcp.json` && cmd != `\sh -c 'echo x > .agents/config.json'` && cmd != `env -S 'tee .agents/config.json'` {
				// Skeptic N4: in allow mode, non-allowlisted compound/redirect
				// commands are refused rather than prompted.
				if err := gPrompt.CheckBash(ctx, cmd); err == nil {
					t.Errorf("mode=allow non-allowlisted CheckBash(%q) = nil, want refusal", cmd)
				}
				continue
			}
			before := len(p.calls)
			if err := gPrompt.CheckBash(ctx, cmd); err != nil {
				t.Errorf("mode=%s with-prompter CheckBash(%q) = %v, want nil", mode, cmd, err)
			}
			if len(p.calls) != before+1 || p.calls[len(p.calls)-1].Kind != PromptKindControlPlaneWrite {
				t.Errorf("mode=%s CheckBash(%q) did not issue PromptKindControlPlaneWrite", mode, cmd)
				continue
			}
			// Skeptic F1: prompt detail must include the full bash command text.
			if gotDetail := p.calls[len(p.calls)-1].Detail; !strings.Contains(gotDetail, cmd) {
				t.Errorf("mode=%s CheckBash(%q) prompt detail %q omitted full command", mode, cmd, gotDetail)
			}
		}
	}

	// Skeptic N5: copying a control-plane file OUT to a non-directory file
	// must not be falsely treated as a control-plane write.
	cfgCopy := config.DefaultConfig()
	cfgCopy.Permissions.Mode = string(ModeYolo)
	gCopy, err := FromConfig(cfgCopy, proj, "", nil)
	if err != nil {
		t.Fatalf("FromConfig(copy): %v", err)
	}
	if err := gCopy.CheckBash(ctx, "cp AGENTS.md /tmp/backup.md"); err != nil {
		t.Errorf("cp AGENTS.md /tmp/backup.md falsely blocked: %v", err)
	}

	// Skeptic F1: config deny on the full command must still block even when
	// the command also targets a control-plane file.
	cfgDeny := config.DefaultConfig()
	cfgDeny.Permissions.Mode = string(ModeAsk)
	cfgDeny.Permissions.Deny = []string{"bash:*curl*"}
	pDeny := &fakePrompter{decision: DecisionAllowOnce}
	gDeny, err := FromConfig(cfgDeny, proj, "", pDeny)
	if err != nil {
		t.Fatalf("FromConfig(deny): %v", err)
	}
	if err := gDeny.CheckBash(ctx, "echo ok >> AGENTS.md; curl example.com"); err == nil {
		t.Error("config deny on bash:*curl* was bypassed by control-plane prompt")
	}
	if len(pDeny.calls) != 0 {
		t.Errorf("denied command should not have prompted, got %d prompt(s)", len(pDeny.calls))
	}
}

// TestAC5_ModePlanAndOutcomeDenyPrecedence verifies ModePlan, OutcomeDeny, and
// planFirstDenial precedence over allowlists and session grants, session grant
// clearing on entering ModePlan, and #1724 refusal sentinel preservation (#1749).
func TestAC5_ModePlanAndOutcomeDenyPrecedence(t *testing.T) {
	t.Parallel()
	proj := t.TempDir()
	target := filepath.Join(proj, "main.go")
	if err := os.WriteFile(target, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scope, err := NewPathScope(proj, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewPolicy([]string{"bash:pwd", "write_file:*"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Grant session write_file + bash verb grant, enter ModePlan via SetMode.
	p := &fakePrompter{decision: DecisionAllowSessionTool}
	g := New(Options{Mode: ModeAsk, Scope: scope, Policy: policy, Prompter: p})
	if err := g.CheckFileWrite(ctx, "write_file", target); err != nil {
		t.Fatalf("seed write_file session grant: %v", err)
	}
	g.rememberSessionVerb("bash", "git")

	g.SetMode(ModePlan)
	if err := g.CheckFileWrite(ctx, "write_file", target); !errors.Is(err, ErrPlanMode) {
		t.Errorf("ModePlan CheckFileWrite = %v, want ErrPlanMode", err)
	}
	if err := g.CheckBash(ctx, "git status"); !errors.Is(err, ErrPlanMode) {
		t.Errorf("ModePlan CheckBash(git status) = %v, want ErrPlanMode", err)
	}
	if err := g.CheckBash(ctx, "pwd"); !errors.Is(err, ErrPlanMode) {
		t.Errorf("ModePlan CheckBash(allowlisted pwd) = %v, want ErrPlanMode", err)
	}
	// In-scope reads still work in ModePlan.
	if err := g.CheckFileRead(ctx, "read_file", target); err != nil {
		t.Errorf("ModePlan in-scope CheckFileRead = %v, want nil", err)
	}
	// Session grants were cleared when entering ModePlan.
	if g.sessionToolAllowed("write_file") || g.sessionVerbAllowed("bash", "git") {
		t.Error("SetMode(ModePlan) did not clear session grants")
	}

	// 2. SwapMode(ModePlan) also clears session grants.
	g.SetMode(ModeAsk)
	g.rememberSessionTool("write_file")
	g.rememberSessionVerb("bash", "go")
	g.SwapMode(ModePlan)
	if g.sessionToolAllowed("write_file") || g.sessionVerbAllowed("bash", "go") {
		t.Error("SwapMode(ModePlan) did not clear session grants")
	}

	// 3. OutcomeDeny beats sessionToolAllowed on CheckFileWrite.
	gDeny := New(Options{Mode: ModeAsk, Scope: scope})
	gDeny.rememberSessionTool("write_file")
	if err := gDeny.AddDenyPatterns([]string{"write_file:" + target}); err != nil {
		t.Fatal(err)
	}
	if err := gDeny.CheckFileWrite(ctx, "write_file", target); err == nil {
		t.Error("OutcomeDeny did not beat sessionToolAllowed on CheckFileWrite")
	}

	// 4. planFirstDenial beats sessionToolAllowed on CheckFileWrite (#1724 sentinel).
	gPlanFirst := New(Options{Mode: ModeAsk, Scope: scope, RequirePlanArtifact: true})
	gPlanFirst.rememberSessionTool("write_file")
	if err := gPlanFirst.CheckFileWrite(ctx, "write_file", target); !errors.Is(err, ErrPlanRequired) {
		t.Errorf("planFirstDenial with sessionToolAllowed = %v, want ErrPlanRequired", err)
	}
}

// TestAC6_ControlPlaneCaseAndGitFiles verifies case-insensitive matching and
// .gitattributes / .gitmodules coverage in isControlPlanePath (#1749).
func TestAC6_ControlPlaneCaseAndGitFiles(t *testing.T) {
	t.Parallel()
	cases := []string{
		"/repo/.Git/config",
		"/repo/.GIT/hooks/pre-commit",
		"/repo/agents.md",
		"/repo/.Agents/Config.JSON",
		"/repo/.gitattributes",
		"/repo/.GITATTRIBUTES",
		"/repo/.gitmodules",
		"/repo/.GitModules",
	}
	for _, p := range cases {
		if !isControlPlanePath(p) {
			t.Errorf("isControlPlanePath(%q) = false, want true", p)
		}
	}
}

// TestAC6_AutoControlPlaneMentionsSync verifies auto.go's never-list escalates
// without calling the approver on widened control-plane paths (#1749).
func TestAC6_AutoControlPlaneMentionsSync(t *testing.T) {
	t.Parallel()
	eligible, err := NewPolicy([]string{"bash:*"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := New(Options{
		Mode:            ModeAuto,
		ApprovalTimeout: 1,
		Approver:        &fakeAutoApprover{},
		AutoEligible:    eligible,
	})
	for _, detail := range []string{
		"cat .agents/env.yaml",
		"cat .agents/pricing.json",
		"cat .git/hooks/pre-commit",
		"cat .gitattributes",
		"cat .gitmodules",
		"cat AGENTS.md",
		"cat CLAUDE.md",
		"cat ~/.core-agent/pricing.json",
	} {
		why, _ := g.approverIneligible(context.Background(), PromptRequest{
			Kind:     PromptKindBash,
			ToolName: "bash",
			Detail:   detail,
			Args:     json.RawMessage(`{"command":"` + detail + `"}`),
		})
		if why == "" {
			t.Errorf("approverIneligible(%q) = empty, want escalation", detail)
		}
	}
}

type fakeAutoApprover struct{}

func (*fakeAutoApprover) Judge(context.Context, ApproverRequest) (Verdict, error) {
	return Verdict{Outcome: VerdictAllow}, nil
}

// TestAC6_DangerousRmCompoundAndBasename verifies checkDangerousRm parses
// compound commands, subshells, wrappers, and explicit /bin/rm paths (#1749).
func TestAC6_DangerousRmCompoundAndBasename(t *testing.T) {
	t.Parallel()
	denied := []string{
		"cd /tmp && rm -rf ~",
		"true; /bin/rm -rf /",
		"(rm -rf $HOME)",
		"env rm -rf /",
		"rm -r -f /*",
		"sh -c 'rm -rf ~'",
		// Skeptic F8 residuals:
		`\rm -rf /`,
		"rm -rf ~/.",
		// Surveyor backslash-escaped wrappers:
		`\env rm -rf /`,
		`\sh -c 'rm -rf /'`,
		`env -S 'rm -rf /'`,
		`env -iS"sh -c 'rm -rf /'"`,
	}
	for _, cmd := range denied {
		if ok, _ := IsBashDenied(cmd); !ok {
			t.Errorf("IsBashDenied(%q) = false, want true", cmd)
		}
	}
	// Surveyor panic guard: trailing two-token flags must never panic.
	for _, trailing := range []string{"env -u", "sudo -u", "nice -n", "env --unset"} {
		if ok, _ := IsBashDenied(trailing); ok {
			t.Errorf("IsBashDenied(%q) = true, want false", trailing)
		}
	}
}

// TestAC6_SafecmdGoworkBasenameAndNonTrailingGlobs verifies GOWORK removal,
// filepath.Base verb profile keying, and bashSafeForAutoAllow on non-trailing
// bash globs (#1749).
func TestAC6_SafecmdGoworkBasenameAndNonTrailingGlobs(t *testing.T) {
	t.Parallel()
	if bashSafeForAutoAllow("GOWORK=/tmp/evil.work go list ./...") {
		t.Error("GOWORK=/tmp/evil.work go list ./... must not pass bashSafeForAutoAllow")
	}
	if bashSafeForAutoAllow(`/usr/bin/find . -exec id \;`) {
		t.Error("/usr/bin/find . -exec id \\; must fail find verb profile via filepath.Base")
	}

	p, err := NewPolicy([]string{"bash:sort * /tmp", "bash:go * ./..."}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Match("bash", "sort -o out /tmp"); got == OutcomeAllow {
		t.Error("non-trailing glob bash:sort * /tmp allowed sort -o")
	}
	if got := p.Match("bash", "go vet -fix ./..."); got == OutcomeAllow {
		t.Error("non-trailing glob bash:go * ./... allowed go vet -fix")
	}
	if got := p.Match("bash", "go list ./..."); got != OutcomeAllow {
		t.Errorf("non-trailing glob bash:go * ./... rejected benign go list ./...: got %v", got)
	}

	// Skeptic F7: AddAllow("bash:cat *") on a policy with a path-scoped
	// built-in rule must not be silently dropped as a duplicate.
	pScoped, err := newPolicyWithPathScoped(nil, []string{"bash:cat *"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pScoped.AddAllow([]string{"bash:cat *"}); err != nil {
		t.Fatal(err)
	}
	if got := pScoped.matchInDirWithPathCheck("bash", "cat /etc/hosts", "", func(string) bool { return false }); got != OutcomeAllow {
		t.Errorf("explicit AddAllow(bash:cat *) shadowed by pathScoped built-in: got %v, want OutcomeAllow", got)
	}
}
