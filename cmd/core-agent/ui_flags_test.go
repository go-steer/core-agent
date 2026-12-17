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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/runner"
)

func TestResolveAttachUIAssets_NeitherSet(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	assets, closeUI, code := resolveAttachUIAssets("", false, &buf)
	if code != runner.ExitOK {
		t.Fatalf("code = %d, want %d", code, runner.ExitOK)
	}
	if assets != nil || closeUI != nil {
		t.Fatalf("got (assets=%v, closeUI!=nil:%t), want (nil, false)", assets, closeUI != nil)
	}
	if buf.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", buf.String())
	}
}

func TestResolveAttachUIAssets_DeprecatedUIFlagFailsWithMigrationHint(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	assets, closeUI, code := resolveAttachUIAssets("", true, &buf)
	if code != runner.ExitConfigError {
		t.Fatalf("code = %d, want %d", code, runner.ExitConfigError)
	}
	if assets != nil || closeUI != nil {
		t.Fatalf("got (assets=%v, closeUI!=nil:%t), want (nil, false)", assets, closeUI != nil)
	}
	out := buf.String()
	for _, want := range []string{"deprecated", "ghcr.io/go-steer/mast-web", "mast-web-server", "--ui-dir", "v4.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("stderr %q missing %q", out, want)
		}
	}
}

func TestResolveAttachUIAssets_UIDirServesLocalDirectoryAndBlocksSymlinkEscape(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	outsideFile := filepath.Join(outer, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(outer, "dist")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>ok</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "leak.txt")); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	assets, closeUI, code := resolveAttachUIAssets(dir, false, &buf)
	if code != runner.ExitOK {
		t.Fatalf("code = %d, want %d (stderr=%q)", code, runner.ExitOK, buf.String())
	}
	if assets == nil || closeUI == nil {
		t.Fatalf("got (assets=%v, closeUI!=nil:%t), want non-nil", assets, closeUI != nil)
	}
	t.Cleanup(closeUI)

	data, err := fs.ReadFile(assets, "index.html")
	if err != nil {
		t.Fatalf("ReadFile(index.html): %v", err)
	}
	if string(data) != "<html>ok</html>" {
		t.Fatalf("index.html = %q, want %q", string(data), "<html>ok</html>")
	}
	if _, err := fs.ReadFile(assets, "leak.txt"); err == nil {
		t.Fatal("ReadFile(leak.txt) succeeded on symlink escaping --ui-dir; want confinement error")
	}
	if strings.Contains(buf.String(), "deprecated") {
		t.Errorf("--ui-dir alone should not warn about --ui deprecation: %q", buf.String())
	}
}

func TestResolveAttachUIAssets_UIWithUIDirWarnsAndServesDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var buf bytes.Buffer
	assets, closeUI, code := resolveAttachUIAssets(dir, true, &buf)
	if code != runner.ExitOK {
		t.Fatalf("code = %d, want %d", code, runner.ExitOK)
	}
	if assets == nil || closeUI == nil {
		t.Fatalf("got (assets=%v, closeUI!=nil:%t), want non-nil", assets, closeUI != nil)
	}
	t.Cleanup(closeUI)
	if !strings.Contains(buf.String(), "--ui is deprecated") {
		t.Errorf("expected deprecation notice when --ui accompanies --ui-dir, got %q", buf.String())
	}
}

func TestResolveAttachUIAssets_UIDirMissingOrNotDirFails(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	var buf bytes.Buffer
	if assets, closeUI, code := resolveAttachUIAssets(missing, false, &buf); code != runner.ExitConfigError || assets != nil || closeUI != nil {
		t.Fatalf("missing dir: got (assets=%v, closeUI!=nil:%t, code=%d), want (nil, false, %d)", assets, closeUI != nil, code, runner.ExitConfigError)
	}

	notDir := filepath.Join(t.TempDir(), "index.html")
	if err := os.WriteFile(notDir, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if assets, closeUI, code := resolveAttachUIAssets(notDir, false, &buf); code != runner.ExitConfigError || assets != nil || closeUI != nil {
		t.Fatalf("regular file: got (assets=%v, closeUI!=nil:%t, code=%d), want (nil, false, %d)", assets, closeUI != nil, code, runner.ExitConfigError)
	}
	if !strings.Contains(buf.String(), "not a directory") {
		t.Errorf("expected 'not a directory' error, got %q", buf.String())
	}
}

func TestStepValidateInteractiveAndOutputFlags_RejectsBareUIEarly(t *testing.T) {
	t.Parallel()
	st := &runState{
		opts:       runOptions{deprecatedUI: true},
		stdinIsTTY: func() bool { return false },
	}
	if code := stepValidateInteractiveAndOutputFlags(st); code != runner.ExitConfigError {
		t.Fatalf("code = %d, want %d", code, runner.ExitConfigError)
	}
	if st.flagsValidated {
		t.Fatal("flagsValidated should stay false when --ui fails early validation")
	}
}

func TestStepStartAttachAndPeerHub_RejectsUIDirWithoutListener(t *testing.T) {
	t.Parallel()
	st := &runState{
		cfg:                     config.DefaultConfig(),
		sessionEventlogResolved: true,
		opts: runOptions{
			attach: attachOpts{UIDir: t.TempDir()},
		},
	}
	if code := stepStartAttachAndPeerHub(st); code != runner.ExitConfigError {
		t.Fatalf("code = %d, want %d when --ui-dir is passed without --attach-listen or --attach-unix-socket", code, runner.ExitConfigError)
	}
}
