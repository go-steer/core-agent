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

package childenv

import (
	"errors"
	"os/exec"
)

// ErrScopeUnsupported is StartScoped's error on a system that can't scope
// a child: not Linux, or a kernel without Landlock ABI 2 (Linux 5.19+, with
// Landlock in the active LSM list), which the version query reports as
// ENOSYS, EOPNOTSUPP or EPERM (a seccomp policy that blocks it included).
// Any other error from the query is returned as is. The command was not
// started.
var ErrScopeUnsupported = errors.New("childenv: process scoping (Landlock) is not available on this system")

// StartScoped starts cmd in a Landlock domain of its own, a scope the agent
// process is outside of. A process inside a Landlock domain can't use
// ptrace-gated access on a process outside it: it can't ptrace-attach to the
// agent, read its /proc/<pid>/mem or environ, or follow its /proc/<pid>/fd
// links to the agent's open files and pipes. Where the kernel supports it
// (Landlock ABI 6+), it also can't signal the agent. For the command and its
// descendants this holds whatever the agent's dumpable flag, so it is a
// second lock beside Protect, not a replacement for it.
//
// That is all it covers. It doesn't restrict sockets, files or other
// processes, so anything the command can reach that acts on its behalf is
// outside the scope, and Protect (with whatever guards that endpoint) is the
// only lock there. For example: a same-uid process that runs code for the
// command (systemd-run --user, a terminal multiplexer's server, cron, ssh to
// the same host); the agent's own unscoped children that run code the
// command can write (git hooks and config, workspace hooks, MCP stdio
// servers, binaries on a command-writable PATH); the agent's own attach
// socket or other listeners; a privileged daemon such as Docker's. The scope
// narrows direct access to the agent; it doesn't close every path.
//
// The domain limits the child's file operations as little as Landlock
// allows: on ABI 6+ its ruleset handles no filesystem right; on ABI 2 to 5
// it handles only cross-directory rename and link, allowed everywhere, and a
// domain handling any filesystem right also denies mount and pivot_root, so
// a mount-namespace sandbox such as bwrap can't run inside it there.
// Everything the child starts inherits the domain, and the processes inside
// it can still reach each other. Like any process with no_new_privs, the
// child can't gain privileges through a setuid program (sudo, a setuid
// sandbox tool): such a program runs without them.
//
// The child is started through a short-lived helper, this binary run again
// (/proc/self/exe) with a marker in its environment, which this package's
// init sees: the helper restricts itself and execs cmd's program in the same
// process, with the marker removed. So no thread of the agent ever enters
// the child's domain. It costs one start of this binary per command, and
// cmd.Path and cmd.Args are rewritten to the helper's.
//
// On success cmd is started; call cmd.Wait as after cmd.Start. If the helper
// can't restrict itself or exec the program, the child exits with status 126
// and says why on its stderr. On a system without Landlock it returns
// ErrScopeUnsupported and doesn't start cmd, so the caller decides whether
// to run it unscoped.
func StartScoped(cmd *exec.Cmd) error {
	return startScoped(cmd)
}
