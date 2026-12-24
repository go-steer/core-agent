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

package vcs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	adkagent "google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// ErrUnsafeCloneDestination is wrapped by every vcs_clone refusal of a
// destination directory that is reached through a symbolic link, lies in a
// .git directory, or is (or contains) the working directory, the project
// root, the home directory or the filesystem root.
var ErrUnsafeCloneDestination = errors.New("vcs: unsafe clone destination")

// prepareCloneDest vets lexDest, the directory vcs_clone is about to fill,
// gates the call, and empties the directory when it already holds a
// checkout. It returns the symlink-resolved destination to clone into.
// args is the call's decoded input, shown to whoever judges the write.
//
// A fresh clone (lexDest absent or empty) is gated as a read, as before:
// it only adds a tree under workspace_dir. Replacing an existing checkout
// deletes files, so it is gated as a write on the resolved path (prompted in
// ask, refused in plan mode and outside the path scope or sandbox) and the
// delete is confined to workspace_dir with os.Root.
func (s *Suite) prepareCloneDest(ctx adkagent.Context, lexDest string, args CloneArgs) (string, error) {
	wsLex := filepath.Clean(s.workspaceDir)
	wsReal, err := permissions.ResolvePath(wsLex)
	if err != nil {
		return "", fmt.Errorf("vcs_clone: resolve workspace_dir %s: %w", wsLex, err)
	}
	rel, err := filepath.Rel(wsLex, lexDest)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("vcs_clone: %s is not below workspace_dir %s (%w)", lexDest, wsLex, ErrUnsafeCloneDestination)
	}
	dest := filepath.Join(wsReal, rel)
	if err := s.checkCloneDest(wsLex, wsReal, lexDest, dest); err != nil {
		return "", err
	}

	empty, err := dirIsEmpty(dest)
	if err != nil {
		return "", fmt.Errorf("vcs_clone: inspect %s: %w", dest, err)
	}
	if empty {
		if err := s.gate.CheckFileRead(ctx, "vcs_clone", dest); err != nil {
			return "", err
		}
		return dest, nil
	}
	if err := s.gate.CheckFileWriteWithArgs(ctx, "vcs_clone", dest, args); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(wsReal)
	if err != nil {
		return "", fmt.Errorf("vcs_clone: open workspace_dir %s: %w", wsReal, err)
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(rel); err != nil {
		return "", fmt.Errorf("vcs_clone: clean workspace %s: %w", dest, err)
	}
	return dest, nil
}

// checkCloneDest refuses a destination whose path below workspace_dir runs
// through a symbolic link, whose workspace_dir is reached through a link
// from inside a project directory (a checked-out repository controls those
// path components), that lies in a .git directory, or that is or contains a
// protected directory.
func (s *Suite) checkCloneDest(wsLex, wsReal, lexDest, dest string) error {
	if got, err := permissions.ResolvePath(lexDest); err != nil || got != dest {
		return fmt.Errorf("vcs_clone: %s is reached through a symbolic link below workspace_dir (%w)", lexDest, ErrUnsafeCloneDestination)
	}
	if err := s.checkWorkspaceReach(wsLex, wsReal); err != nil {
		return err
	}
	if slices.ContainsFunc(strings.Split(filepath.ToSlash(dest), "/"), func(c string) bool { return s.pathsEqual(c, ".git") }) {
		return fmt.Errorf("vcs_clone: %s is inside a .git directory (%w)", dest, ErrUnsafeCloneDestination)
	}
	for _, p := range s.protectedDirs {
		if s.pathsEqual(p, dest) || s.within(p, dest) {
			return fmt.Errorf("vcs_clone: %s is or contains %s (%w)", dest, p, ErrUnsafeCloneDestination)
		}
	}
	return nil
}

// checkWorkspaceReach refuses a workspace_dir inside a project directory
// that is reached through a symbolic link: a checked-out repository
// controls those path components.
func (s *Suite) checkWorkspaceReach(wsLex, wsReal string) error {
	for _, proj := range s.projectDirs {
		rel, err := filepath.Rel(proj, wsLex)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		projReal, err := permissions.ResolvePath(proj)
		if err != nil || !s.pathsEqual(filepath.Join(projReal, rel), wsReal) {
			return fmt.Errorf("vcs_clone: workspace_dir %s is reached through a symbolic link inside %s; set an absolute vcs.workspace_dir instead (%w)", wsLex, proj, ErrUnsafeCloneDestination)
		}
	}
	return nil
}

// pathsEqual compares two paths or path components the way the suite's
// filesystem does: case-insensitively when foldCase is set (the default
// filesystems of macOS and Windows), where ".GIT" is the .git directory.
func (s *Suite) pathsEqual(a, b string) bool {
	if s.foldCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// within reports whether path is root or below it, folding case like
// pathsEqual.
func (s *Suite) within(path, root string) bool {
	if s.foldCase {
		path, root = strings.ToLower(path), strings.ToLower(root)
	}
	return isWithin(path, root)
}

// isWithin reports whether path is root or below it.
func isWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// dirIsEmpty reports whether path is absent or an empty directory. A
// non-directory counts as not empty, so replacing it is gated as a write.
func dirIsEmpty(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	f, err := os.Open(path) // #nosec G304 -- path is the vetted clone destination.
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return false, nil
}
