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

//go:build linux

package childenv

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// landlockReferABI is the first Landlock ABI that lets a domain allow
	// renaming and linking across directories (LANDLOCK_ACCESS_FS_REFER).
	// Under ABI 1 a domain always denies them, so ABI 1 isn't used.
	landlockReferABI = 2
	// landlockScopeSignalABI is the first Landlock ABI with scoped signals,
	// and with rulesets that handle no filesystem right at all.
	landlockScopeSignalABI = 6
	// landlockRulePathBeneath is LANDLOCK_RULE_PATH_BENEATH (linux/landlock.h).
	landlockRulePathBeneath = 1
	// scopedExecEnv marks a process StartScoped started as its helper: on
	// seeing it, this package's init restricts the process and execs the
	// real command in its place.
	scopedExecEnv = "CORE_AGENT_CHILDENV_SCOPED_EXEC"
	// selfExe is the running binary as the kernel knows it, valid even if
	// the file on disk has since been replaced.
	selfExe = "/proc/self/exe"
	// scopedExecFailed is the helper's exit status when it can't restrict
	// itself or exec the command (126, as a shell uses for "can't execute").
	scopedExecFailed = 126
	// atSecure is the auxv key the kernel sets to 1 for a secure exec:
	// a setuid or setgid binary, or one with file capabilities.
	atSecure = 23
)

func init() {
	// Both marks: the agent itself, started by mistake with the marker in
	// its environment, runs as itself rather than exec'ing its arguments.
	if os.Getenv(scopedExecEnv) == "1" && len(os.Args) > 0 && os.Args[0] == selfExe {
		scopedExecMain()
	}
}

// landlockABI is the kernel's Landlock ABI version, or an error when
// Landlock isn't available.
func landlockABI() (int, error) {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0, errno
	}
	return int(v), nil
}

// landlockUnsupported reports whether a Landlock version query's error
// means the system has no usable Landlock: the syscall is unknown (ENOSYS),
// Landlock is built but disabled (EOPNOTSUPP), or a seccomp policy refuses
// it (EPERM). Any other error isn't a "no", so the caller fails closed.
func landlockUnsupported(err error) bool {
	return errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EPERM)
}

// startScoped starts cmd through a helper: this binary, run again with
// scopedExecEnv set, which restricts itself in init and then execs cmd's
// program with cmd's arguments, in the same process. So the domain is
// entered by the process that becomes the child and by no thread of this
// one: a thread of the agent in the child's domain would let the child
// reach the agent through /proc/<pid>/task/<tid>.
func startScoped(cmd *exec.Cmd) error {
	abi, err := landlockABI()
	if err != nil {
		if landlockUnsupported(err) {
			return ErrScopeUnsupported
		}
		return fmt.Errorf("childenv: landlock version query: %w", err)
	}
	if abi < landlockReferABI {
		return ErrScopeUnsupported
	}
	if cmd.Err != nil {
		return cmd.Err
	}
	if cmd.Path == "" {
		// As exec.Cmd.Start does, rather than starting the helper with nothing to run.
		return errors.New("exec: no command")
	}
	args := cmd.Args
	if len(args) == 0 {
		// As exec.Cmd does: no Args means Path alone.
		args = []string{cmd.Path}
	}
	env := cmd.Env
	if env == nil {
		// What exec.Cmd would use, including the PWD it adds for a
		// non-empty Dir: setting Env here turns that addition off.
		env = os.Environ()
		if cmd.Dir != "" {
			pwd, err := filepath.Abs(cmd.Dir)
			if err != nil {
				return err // as exec.Cmd.Start would
			}
			env = append(withoutVar(env, "PWD"), "PWD="+pwd)
		}
	}
	cmd.Args = append([]string{selfExe, cmd.Path}, args...)
	cmd.Path = selfExe
	cmd.Env = append(withoutVar(env, scopedExecEnv), scopedExecEnv+"=1")
	return cmd.Start()
}

// scopedExecMain is the helper: os.Args is [helper, path, argv0, args...].
// It never returns.
func scopedExecMain() {
	// Init runs on the main thread; keep exec on the thread that is
	// restricted, since execve keeps only the calling thread.
	runtime.LockOSThread()
	fail := func(what string, err error) {
		fmt.Fprintf(os.Stderr, "childenv: scoped exec: %s: %v\n", what, err)
		os.Exit(scopedExecFailed)
	}
	if len(os.Args) < 3 {
		fail("usage", fmt.Errorf("want a program and its argv, got %q", os.Args))
	}
	// The marker is only an environment variable, so anyone who can run
	// this binary can set it. That grants nothing to an ordinary binary,
	// whose caller could run the program directly. For a setuid, setgid or
	// file-capability binary it would: no_new_privs stops gaining
	// privileges, not keeping them, so the program would run with the
	// binary's. Refuse a secure exec outright.
	auxv, _ := os.ReadFile("/proc/self/auxv")
	if secureExec(auxv, os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid()) {
		fail("refused", fmt.Errorf("this binary runs with privileges its caller lacks"))
	}
	abi, err := landlockABI()
	if err != nil {
		fail("landlock", err)
	}
	if err := restrictThread(abi); err != nil {
		fail("restrict", err)
	}
	// Running the command its parent asked for is the helper's whole job;
	// what it may run was decided before StartScoped.
	err = syscall.Exec(os.Args[1], os.Args[2:], withoutVar(os.Environ(), scopedExecEnv)) // #nosec G204 G702
	fail("exec "+os.Args[1], err)
}

// secureExec reports whether the process runs with privileges its caller
// lacks: the kernel flagged the exec secure (AT_SECURE in auxv, which covers
// setuid, setgid and file capabilities), or the real and effective ids
// differ. An auxv it can't read counts as secure, so the helper refuses
// rather than guesses.
func secureExec(auxv []byte, uid, euid, gid, egid int) bool {
	if uid != euid || gid != egid {
		return true
	}
	word := int(unsafe.Sizeof(uintptr(0)))
	if len(auxv) == 0 || len(auxv)%(2*word) != 0 {
		return true
	}
	for i := 0; i+2*word <= len(auxv); i += 2 * word {
		key, val := auxvWord(auxv[i:], word), auxvWord(auxv[i+word:], word)
		if key == atSecure {
			return val != 0
		}
		if key == 0 {
			break
		}
	}
	return true
}

// auxvWord reads one native-sized auxv word.
func auxvWord(b []byte, word int) uint64 {
	if word == 4 {
		return uint64(binary.NativeEndian.Uint32(b))
	}
	return binary.NativeEndian.Uint64(b)
}

// withoutVar is env without any entry for name.
func withoutVar(env []string, name string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// restrictCalls counts restrictThread calls in this process, so a test can
// check that the agent itself never enters a child's domain: only the
// helper process may call it.
var restrictCalls atomic.Int32

// restrictThread puts the calling thread in a new Landlock domain. Being
// in any domain is what scopes ptrace-gated access, so the ruleset limits
// as little as it can: on ABI 6+ it handles no filesystem right, only
// signals; on ABI 2 to 5, which need at least one handled right, it handles
// renaming and linking across directories (REFER) and allows it everywhere.
// (Handling any right without allowing REFER would deny cross-directory
// rename and link.) A domain that handles any filesystem right also denies
// mount, pivot_root and move_mount, so at ABI 2 to 5 the child can't mount.
func restrictThread(abi int) error {
	restrictCalls.Add(1)
	var attr unix.LandlockRulesetAttr
	if abi >= landlockScopeSignalABI {
		attr.Scoped = unix.LANDLOCK_SCOPE_SIGNAL
	} else {
		attr.Handled_access_fs = unix.LANDLOCK_ACCESS_FS_REFER
	}
	// The struct's later fields are zero for an older ABI, which the
	// kernel accepts at the larger size.
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	defer func() { _ = unix.Close(int(fd)) }()
	if attr.Handled_access_fs != 0 {
		if err := allowEverywhere(int(fd), attr.Handled_access_fs); err != nil {
			return err
		}
	}
	// Required for an unprivileged landlock_restrict_self.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("PR_SET_NO_NEW_PRIVS: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

// allowEverywhere adds a rule allowing access beneath "/" to ruleset fd.
// The kernel's landlock_path_beneath_attr is packed (12 bytes); x/sys's
// struct has the same field offsets, and the kernel reads only those bytes.
func allowEverywhere(ruleset int, access uint64) error {
	root, err := unix.Open("/", unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /: %w", err)
	}
	defer func() { _ = unix.Close(root) }()
	rule := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(root)} // #nosec G115 -- an fd fits in int32
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), landlockRulePathBeneath, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_add_rule: %w", errno)
	}
	return nil
}
