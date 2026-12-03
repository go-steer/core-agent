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
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// scopeProbeEnv tells the re-run test binary which of its parent's fds to
// try to reach through /proc.
const scopeProbeEnv = "CHILDENV_SCOPE_PROBE_FD"

// fileOpsProbeEnv tells the re-run test binary to restrict itself at a
// given Landlock ABI's ruleset and then try file operations in a directory.
const fileOpsProbeEnv = "CHILDENV_FILEOPS_PROBE"

// TestMain lets the test binary act as a probe child.
func TestMain(m *testing.M) {
	if fd := os.Getenv(scopeProbeEnv); fd != "" {
		scopeProbe(fd)
		return
	}
	if spec := os.Getenv(fileOpsProbeEnv); spec != "" {
		fileOpsProbe(spec)
		return
	}
	os.Exit(m.Run())
}

// fileOpsProbe is "<abi>:<dir>:<parent fd>": it restricts its thread with
// that ABI's ruleset, then reports whether a hard link and a rename across
// directories work, and whether it can still follow its parent's fd link.
func fileOpsProbe(spec string) {
	var abi int
	var dir, fd string
	parts := strings.SplitN(spec, ":", 3)
	_, _ = fmt.Sscan(parts[0], &abi)
	dir, fd = parts[1], parts[2]
	runtime.LockOSThread()
	if err := restrictThread(abi); err != nil {
		fmt.Println("RESTRICT-FAILED", err)
		return
	}
	a, b := dir+"/a", dir+"/b"
	if err := os.Link(a+"/f", b+"/linked"); err == nil {
		fmt.Println("LINKED")
	} else {
		fmt.Println("LINK", err)
	}
	if err := os.Rename(a+"/g", b+"/g"); err == nil {
		fmt.Println("RENAMED")
	} else {
		fmt.Println("RENAME", err)
	}
	if _, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", os.Getppid(), fd)); err == nil {
		fmt.Println("READLINK")
	}
}

// scopeProbe reports what a child can do to its parent: follow the link to
// the parent's fd, open it for writing (the parent's pipe), and signal it.
func scopeProbe(fd string) {
	link := fmt.Sprintf("/proc/%d/fd/%s", os.Getppid(), fd)
	if _, err := os.Readlink(link); err == nil {
		fmt.Println("READLINK")
	}
	if f, err := os.OpenFile(link, os.O_WRONLY, 0); err == nil {
		_ = f.Close()
		fmt.Println("OPENED")
	}
	if err := syscall.Kill(os.Getppid(), 0); err == nil {
		fmt.Println("SIGNALLED")
	}
}

// probeParent starts the probe child, scoped or not, against the write end
// of a pipe this process holds, and returns what it reported. This process
// is left dumpable, so only the scope can stop the child.
func probeParent(t *testing.T, scoped bool) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", scopeProbeEnv, w.Fd()))
	var out strings.Builder
	cmd.Stdout = &out
	if scoped {
		err = StartScoped(cmd)
	} else {
		err = cmd.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("probe child: %v (%s)", err, out.String())
	}
	return out.String()
}

func skipWithoutLandlock(t *testing.T, minABI int) {
	t.Helper()
	abi, err := landlockABI()
	if err != nil || abi < minABI {
		t.Skipf("Landlock ABI %d+ not available (abi %d, %v)", minABI, abi, err)
	}
}

// An unscoped child of a dumpable process can reach the process's pipe
// through /proc/<pid>/fd. A scoped one can't, though the process is just as
// dumpable: the scope, not the dumpable flag, stops it.
func TestAScopedChildCannotReachItsParentsFds(t *testing.T) {
	skipWithoutLandlock(t, landlockReferABI)
	if got := probeParent(t, false); !strings.Contains(got, "OPENED") || !strings.Contains(got, "READLINK") {
		t.Fatalf("control: an unscoped child reported %q; want it to open and read the parent's fd link, or this test proves nothing", got)
	}
	got := probeParent(t, true)
	for _, reach := range []string{"OPENED", "READLINK"} {
		if strings.Contains(got, reach) {
			t.Errorf("a scoped child reported %s on its parent's fd", reach)
		}
	}
	// A child started unscoped afterwards can still reach the parent: the
	// scoped start changed nothing about this process.
	if got := probeParent(t, false); !strings.Contains(got, "OPENED") {
		t.Errorf("after a scoped start, an unscoped child reported %q; the scoped start changed this process", got)
	}
}

// Where the kernel scopes signals (Landlock ABI 6+), a scoped child can't
// signal its parent either.
func TestAScopedChildCannotSignalItsParent(t *testing.T) {
	skipWithoutLandlock(t, landlockScopeSignalABI)
	if got := probeParent(t, false); !strings.Contains(got, "SIGNALLED") {
		t.Fatalf("control: an unscoped child reported %q; want it to signal the parent", got)
	}
	if got := probeParent(t, true); strings.Contains(got, "SIGNALLED") {
		t.Errorf("a scoped child signalled its parent")
	}
}

// The agent never enters a scoped child's domain, not even for the moment
// the child starts: a thread of the agent in that domain would let the child
// reach the agent through /proc/<pid>/task/<tid>, which shares the agent's
// fds and memory. Only the helper process restricts itself, so this
// process's count of restrictions stays zero, while the child reports that
// it runs restricted (NoNewPrivs, which only the helper sets on the way in).
func TestTheAgentNeverEntersTheChildsDomain(t *testing.T) {
	skipWithoutLandlock(t, landlockReferABI)
	before := restrictCalls.Load()
	nnpBefore := mainThreadNoNewPrivs(t)
	cmd := exec.Command("/bin/grep", "NoNewPrivs", "/proc/self/status")
	var out strings.Builder
	cmd.Stdout = &out
	if err := StartScoped(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("scoped child: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "NoNewPrivs:\t1") {
		t.Errorf("the child reported %q; want it running restricted", strings.TrimSpace(out.String()))
	}
	if n := restrictCalls.Load() - before; n != 0 {
		t.Errorf("this process restricted itself %d time(s) to start a scoped child; only the helper may", n)
	}
	// The flag may be inherited (a container runtime sets it), so the
	// test is that starting a scoped child didn't change it.
	if after := mainThreadNoNewPrivs(t); after != nnpBefore {
		t.Errorf("this process's NoNewPrivs went from %q to %q", nnpBefore, after)
	}
}

// mainThreadNoNewPrivs is this process's NoNewPrivs value as /proc reports it.
func mainThreadNoNewPrivs(t *testing.T) string {
	t.Helper()
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(status), "\n") {
		if v, ok := strings.CutPrefix(l, "NoNewPrivs:"); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("no NoNewPrivs line in /proc/self/status")
	return ""
}

// The helper hands the command its own argv and environment, without the
// marker, and a command it can't exec fails with 126 and a reason.
func TestTheScopedHelperExecsTheCommandAsGiven(t *testing.T) {
	skipWithoutLandlock(t, landlockReferABI)
	cmd := exec.Command("/bin/sh", "-c", `printf '%s|%s|%s' "$0" "$1" "${CORE_AGENT_CHILDENV_SCOPED_EXEC-unset}"`, "zero", "one")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	var out strings.Builder
	cmd.Stdout = &out
	if err := StartScoped(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "zero|one|unset"; got != want {
		t.Errorf("the command saw %q; want %q", got, want)
	}
	bad := exec.Command("/nonexistent/program")
	bad.Err = nil // exec.Command's lookup doesn't fail for an absolute path
	var errOut strings.Builder
	bad.Stderr = &errOut
	if err := StartScoped(bad); err != nil {
		t.Fatal(err)
	}
	err := bad.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != scopedExecFailed || !strings.Contains(errOut.String(), "scoped exec") {
		t.Errorf("a missing program gave %v, stderr %q; want exit %d with a reason", err, errOut.String(), scopedExecFailed)
	}
}

// auxvOf builds a native-word auxv image from key/value pairs, ending with
// AT_NULL.
func auxvOf(pairs ...uint64) []byte {
	pairs = append(pairs, 0, 0)
	word := int(unsafe.Sizeof(uintptr(0)))
	b := make([]byte, word*len(pairs))
	for i, v := range pairs {
		if word == 4 {
			binary.NativeEndian.PutUint32(b[word*i:], uint32(v)) // #nosec G115 -- test values are small
		} else {
			binary.NativeEndian.PutUint64(b[word*i:], v)
		}
	}
	return b
}

// The helper refuses to run as a secure exec (setuid, setgid or file
// capabilities), where its environment marker would let any caller run a
// program with the binary's privileges; it runs for an ordinary exec.
func TestTheScopedHelperRefusesASecureExec(t *testing.T) {
	const pagesz = 6
	for _, c := range []struct {
		name                 string
		auxv                 []byte
		uid, euid, gid, egid int
		secure               bool
	}{
		{"ordinary", auxvOf(pagesz, 4096, atSecure, 0), 1000, 1000, 1000, 1000, false},
		{"AT_SECURE set", auxvOf(pagesz, 4096, atSecure, 1), 1000, 1000, 1000, 1000, true},
		{"setuid ids", auxvOf(atSecure, 0), 1000, 0, 1000, 1000, true},
		{"setgid ids", auxvOf(atSecure, 0), 1000, 1000, 1000, 0, true},
		{"root, ordinary", auxvOf(atSecure, 0), 0, 0, 0, 0, false},
		{"no AT_SECURE entry", auxvOf(pagesz, 4096), 1000, 1000, 1000, 1000, true},
		{"unreadable auxv", nil, 1000, 1000, 1000, 1000, true},
		{"truncated auxv", []byte{1, 2, 3}, 1000, 1000, 1000, 1000, true},
	} {
		if got := secureExec(c.auxv, c.uid, c.euid, c.gid, c.egid); got != c.secure {
			t.Errorf("%s: secureExec = %v, want %v", c.name, got, c.secure)
		}
	}
	// This test process is an ordinary exec, so the real auxv says so.
	auxv, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		t.Fatal(err)
	}
	if secureExec(auxv, os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid()) {
		t.Error("this ordinary test process reads as a secure exec; the helper would refuse every command")
	}
}

// The domain leaves the child's file operations alone: at each ABI's
// ruleset (handling REFER and allowing it everywhere below ABI 6, handling
// no filesystem right from ABI 6), a hard link and a rename across
// directories work, while the child still can't follow its parent's fd
// link. A ruleset that handled any right without allowing REFER would fail
// the link and the rename with EXDEV.
func TestTheScopeLeavesFileOperationsAlone(t *testing.T) {
	kernel, err := landlockABI()
	if err != nil || kernel < landlockReferABI {
		t.Skipf("Landlock ABI %d+ not available (abi %d, %v)", landlockReferABI, kernel, err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	for _, abi := range []int{landlockReferABI, landlockScopeSignalABI - 1, landlockScopeSignalABI} {
		if abi > kernel {
			continue
		}
		dir := t.TempDir()
		for _, sub := range []string{"/a", "/b"} {
			if err := os.Mkdir(dir+sub, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{"/a/f", "/a/g"} {
			if err := os.WriteFile(dir+f, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d:%s:%d", fileOpsProbeEnv, abi, dir, w.Fd()))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("abi %d probe: %v (%s)", abi, err, out)
		}
		got := string(out)
		if !strings.Contains(got, "LINKED") || !strings.Contains(got, "RENAMED") {
			t.Errorf("abi %d ruleset: cross-directory link and rename should work, got %q", abi, got)
		}
		if strings.Contains(got, "READLINK") {
			t.Errorf("abi %d ruleset: the child followed its parent's fd link", abi)
		}
	}
	// End to end through the helper, at this kernel's ABI.
	dir := t.TempDir()
	for _, sub := range []string{"/a", "/b"} {
		if err := os.Mkdir(dir+sub, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(dir+"/a/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln := exec.Command("/bin/ln", dir+"/a/f", dir+"/b/f")
	if err := StartScoped(ln); err != nil {
		t.Fatal(err)
	}
	if err := ln.Wait(); err != nil {
		t.Errorf("a scoped ln across directories failed: %v", err)
	}
}

// The agent runs as itself if it is started with the marker by mistake:
// only a process started as /proc/self/exe acts as the helper. And a
// command with no Args runs its Path alone, as exec.Cmd does.
func TestTheHelperNeedsBothMarksAndEmptyArgsRunPath(t *testing.T) {
	skipWithoutLandlock(t, landlockReferABI)
	self := exec.Command(os.Args[0], "-test.run=^$")
	self.Env = append(os.Environ(), scopedExecEnv+"=1")
	if out, err := self.CombinedOutput(); err != nil {
		t.Errorf("this binary started with only the marker didn't run as itself: %v (%s)", err, out)
	}
	bare := &exec.Cmd{Path: "/bin/true"}
	if err := StartScoped(bare); err != nil {
		t.Fatal(err)
	}
	if err := bare.Wait(); err != nil {
		t.Errorf("a command with no Args failed: %v", err)
	}
}

// Only the errors that mean "no Landlock here" let a caller run unscoped;
// any other error from the version query fails closed.
func TestOnlyANoLandlockErrorCountsAsUnsupported(t *testing.T) {
	for _, c := range []struct {
		err         error
		unsupported bool
	}{
		{unix.ENOSYS, true},
		{unix.EOPNOTSUPP, true},
		{unix.EPERM, true},
		{unix.EINVAL, false},
		{unix.ENOMEM, false},
		{unix.EFAULT, false},
	} {
		if got := landlockUnsupported(c.err); got != c.unsupported {
			t.Errorf("%v: unsupported = %v, want %v", c.err, got, c.unsupported)
		}
	}
}

// With no Env and a Dir, the command sees PWD as that directory, as an
// exec.Cmd would give it; with no Path, StartScoped returns exec.Cmd's
// error rather than starting the helper.
func TestScopedCommandsGetExecCmdsDefaults(t *testing.T) {
	skipWithoutLandlock(t, landlockReferABI)
	dir := t.TempDir()
	// env reports PWD as inherited; a shell would recompute it.
	cmd := exec.Command("/usr/bin/env")
	cmd.Dir = dir
	var out strings.Builder
	cmd.Stdout = &out
	if err := StartScoped(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains("\n"+out.String(), "\nPWD="+dir+"\n") {
		t.Errorf("the command's environment has no PWD=%s", dir)
	}
	empty := &exec.Cmd{}
	if err := StartScoped(empty); err == nil || empty.Process != nil {
		t.Errorf("StartScoped with no Path: err %v, started %v; want an error and nothing started", err, empty.Process != nil)
	}
}
