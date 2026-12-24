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
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckSecretSourceFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	dir := t.TempDir()
	attachToken := write(filepath.Join(dir, "attach-token"))
	forgeToken := write(filepath.Join(dir, "forge-token"))
	plain := write(filepath.Join(dir, "plain-token"))
	linkToAttach := filepath.Join(dir, "link-to-attach")
	if err := os.Symlink(attachToken, linkToAttach); err != nil {
		t.Fatal(err)
	}

	g := New(Options{Mode: ModeYolo})
	// The attach token is a daemon credential; the forge token is the vcs
	// suite's own file, protected from agent tools but readable as a
	// forge credential.
	g.ProtectCredentialFiles(attachToken)
	g.protectVCSTokenFiles(forgeToken)

	awsCreds := write(filepath.Join(home, ".aws", "credentials"))
	hardLinkToAWS := filepath.Join(dir, "innocent-token")
	if err := os.Link(awsCreds, hardLinkToAWS); err != nil {
		t.Fatal(err)
	}
	refused := map[string]string{
		"aws credentials":                awsCreds,
		"ssh key":                        write(filepath.Join(home, ".ssh", "id_ed25519")),
		"kubeconfig":                     write(filepath.Join(home, ".kube", "config")),
		"git credentials":                write(filepath.Join(home, ".git-credentials")),
		"netrc":                          write(filepath.Join(home, ".netrc")),
		"daemon credential file":         attachToken,
		"symlink to a daemon credential": linkToAttach,
		"hard link to a host credential": hardLinkToAWS,
	}
	for name, p := range refused {
		if err := g.CheckSecretSourceFile(p); !errors.Is(err, ErrProtectedSecretSource) {
			t.Errorf("%s (%s): err = %v, want ErrProtectedSecretSource", name, p, err)
		}
	}

	// The forge's own token file and an unrelated file pass, and both
	// stay off limits to agent tools.
	for _, p := range []string{forgeToken, plain, ""} {
		if err := g.CheckSecretSourceFile(p); err != nil {
			t.Errorf("CheckSecretSourceFile(%q) = %v, want nil", p, err)
		}
	}
	if err := g.CheckFileRead(context.Background(), "read_file", forgeToken); err == nil {
		t.Errorf("CheckFileRead(forge token) = nil, want refusal for agent tools")
	}

	// Registering a forge token file must not exempt a daemon credential
	// that happens to share the path.
	g.protectVCSTokenFiles(attachToken)
	if err := g.CheckSecretSourceFile(attachToken); !errors.Is(err, ErrProtectedSecretSource) {
		t.Errorf("attach token also listed as forge token: err = %v, want ErrProtectedSecretSource", err)
	}
	// A nil gate still refuses host credential paths.
	var nilGate *Gate
	if err := nilGate.CheckSecretSourceFile(refused["aws credentials"]); !errors.Is(err, ErrProtectedSecretSource) {
		t.Errorf("nil gate: err = %v, want ErrProtectedSecretSource", err)
	}
	if err := nilGate.CheckSecretSourceFile(plain); err != nil {
		t.Errorf("nil gate, plain file: err = %v, want nil", err)
	}
}
