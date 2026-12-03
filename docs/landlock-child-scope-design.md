# Landlock-scoped bash children

**Status:** proposed; implemented behind `safety.sandbox.scope_children` (off by default). Part of [#651](https://github.com/go-steer/core-agent/issues/651).

## Problem

The bash tool runs model-chosen commands as the agent's own user. What keeps those commands from inspecting the agent today is `childenv.Protect`, which clears the agent's dumpable flag. With the flag cleared, a same-uid process without `CAP_SYS_PTRACE` can't ptrace-attach to the agent or open its `/proc/<pid>/mem`, `environ`, or `fd` links. `PtraceWarning` covers the case where the children hold `CAP_SYS_PTRACE`.

That is one lock, and it rests on one bit of process state. It's cleared only when a withheld credential is set (`HoldsCredential`). The kernel resets it on some credential changes, and how a given runtime honours it is the runtime's business. A second lock on the same paths, independent of that flag for the command and its descendants, narrows the effect of a mistake in any of those for them.

## Design

`childenv.StartScoped(cmd)` starts a child in a [Landlock](https://docs.kernel.org/userspace-api/landlock.html) domain of its own:

- **The domain.** Being in any Landlock domain is what matters: Landlock lets a process use ptrace-gated access only on processes in the same or a nested domain. The agent is outside the child's, so the child and its descendants can't ptrace-attach to the agent, read its `/proc/<pid>/mem` or `environ`, follow its `/proc/<pid>/fd` links, or (ABI 6+) signal it, whatever the agent's dumpable flag. That is all the scope covers: files in `/proc/<pid>` that aren't ptrace-gated (`cmdline`, `status`, `stat`), sockets, and what other processes will do for the command are outside it (see "What the scope doesn't cover" below). The ruleset limits the child's file operations as little as Landlock allows. On ABI 6+ it handles no filesystem right and sets only `LANDLOCK_SCOPE_SIGNAL`. On ABI 2 to 5, where a ruleset must handle some filesystem right, it handles `LANDLOCK_ACCESS_FS_REFER` and allows it beneath `/`, since a domain that handles any right without allowing `REFER` denies cross-directory rename and hard link (`EXDEV`). ABI 1 can't allow those, so it counts as unsupported. A domain that handles any filesystem right also denies `mount`, `pivot_root` and `move_mount`, so at ABI 2 to 5 the child can't mount. Everything the child starts inherits the domain, and processes inside it can still reach each other, so job control and the command's own tools work as before within the command.
- **How the child gets there: a helper, so the agent never enters the domain.** `StartScoped` points the command at `/proc/self/exe` (the agent's own binary, valid even if the file on disk has since been replaced) with the real program and argv after it, and adds a marker to its environment. In the new process, `childenv`'s `init` sees the marker, puts the process in a fresh Landlock domain (`no_new_privs`, then `landlock_restrict_self`), removes the marker and `execve`s the real program in the same process. Only the process that becomes the child is ever in the domain. Restricting a thread of the agent and forking the child from it would also work, but it leaves that agent thread in the child's domain from the child's exec until the thread ends. In that window the child could reach the agent through `/proc/<pid>/task/<tid>`, which shares the agent's fds and memory. If the helper can't restrict itself or exec the program, the child exits 126 and says why on its stderr. The marker is only an environment variable, so the helper refuses a secure exec (`AT_SECURE` in its auxv, or differing real and effective ids): in a setuid, setgid or file-capability binary it would otherwise let any caller run a program with the binary's privileges, since `no_new_privs` stops gaining privileges, not keeping them.
- **The switch.** `safety.sandbox.scope_children` (bool, default false). It travels with the sandbox's other settings into `permissions.Sandbox`, so `permissions.Options.Sandbox`, `Gate.SetSandbox` and a session's gate all carry it. The bash tool asks `Gate.ScopeBashChildren(ctx, requested)`, where `requested` is its own config's setting. Either source asking is enough, so a gate built without the config's sandbox can't silently drop the request, and `mode: "off"` (`--no-sandbox`) in either source turns it off. When the answer is yes, the tool calls `childenv.StartScoped` then `cmd.Wait`, in place of `cmd.Run`.
- **No Landlock.** On non-Linux, or a kernel without Landlock ABI 2 (before 5.19, or Landlock not in the active LSM list), `StartScoped` returns `ErrScopeUnsupported` without starting the command. The bash tool then warns once and runs it unscoped. Any other failure to scope fails the command rather than running it unscoped: the helper's ruleset or `restrict_self` failing exits 126 with a reason, and a failure to start the helper is returned by `StartScoped`.

## Settled decisions (do not relitigate)

1. **A per-child domain, not the agent restricting itself.** Children in the agent's own domain could still reach the agent; the agent has to stay outside the domain its children are in.
2. **A re-exec helper, not a restricted thread of the agent.** A restricted thread can't fork the child without sharing the child's domain until the thread ends, and the child is already running by then. The helper costs one start of the agent's binary per scoped command and an `init` hook in `childenv`, which any binary that imports the package already carries.
3. **Warn, don't refuse, without Landlock.** The same posture as `Protect` and `PtraceWarning`: the setting adds a lock where the system has one. A strict mode can come later if someone needs it.
4. **Off by default for now.** It changes what bash commands can do to the agent (signals included, on ABI 6+). The default can flip once it has been run.

## Costs and limits

- **What the scope doesn't cover.** It scopes ptrace-gated access and, on ABI 6+, signals, for the command and its descendants, and nothing else: it doesn't restrict sockets, files, or other processes. So anything the command can reach that acts on its behalf is outside it, and against those paths `Protect`, and whatever guards each endpoint, is the only lock. Examples, not a complete list:
  - same-uid processes that run code for the command: a per-user service manager (`systemd-run --user`), a terminal multiplexer's server (tmux, screen), cron or at, `ssh` to the same host;
  - the agent's own unscoped children that run code a command can write: `git` (repository hooks such as `post-checkout` on `git worktree add`, and config such as `core.fsmonitor`), operator-configured hooks that run workspace scripts, MCP stdio servers started from the workspace, and binaries found on a `PATH` directory the command can write;
  - the agent's own endpoints: its attach socket, whose default authentication accepts any same-uid client, and any A2A or HTTP listener;
  - privileged daemons the command can reach, such as a Docker or Podman socket.

  The scope narrows direct access to the agent; it doesn't close every path to it.

- **Secure-exec binaries.** An agent binary with file capabilities, or run setuid, can't use the scope: the helper refuses a secure exec (see the helper above), so every scoped command exits 126 with that reason on stderr. It fails closed rather than falling back like the "no Landlock" case, since the refusal is about the binary, not the kernel.
- **One domain per command.** Each scoped command gets a domain of its own, a sibling of the others. Job control and the command's own tools work within one command, but a later command can't `strace -p` or `gdb -p` a background process an earlier one started, and on ABI 6+ it can't signal one either (`kill` fails with `EPERM`).
- **Mounts at ABI 2 to 5.** The child can't mount there (see the domain above), so a sandbox driver that mounts fails every command when combined with `scope_children` on kernels 5.19 to 6.11: `driver: "bwrap"`, a rootless `container` runtime, or `mode: "enforce"` with the default `auto` driver selecting one. It fails closed. At ABI 6+ the two combine. Separately, `no_new_privs` keeps a setuid `bwrap` from using its privileges at every ABI.

- Each scoped command starts the agent's binary once more as the helper. Some of that binary's package `init`s may run first, unrestricted and in the helper only; the command hasn't started yet, the environment is the one the caller gave the command, and a scoped process can't ptrace the helper (or, on ABI 6+, signal it). Expect a few milliseconds per command, more for a binary with heavy `init`s.
- No strict mode yet: `ErrScopeUnsupported` runs the command unscoped with one warning. It means the kernel's Landlock version query failed with `ENOSYS`, `EOPNOTSUPP` or `EPERM` (no Landlock, Landlock disabled, or a seccomp policy that blocks it), or reported ABI 1. Any other error from that query, and every other failure to scope, fails the command.
- `no_new_privs` means a setuid program inside the scope (`sudo`, a setuid sandbox tool) runs without its privileges.
- A scoped child can still list fd numbers in `/proc/<agent>/fd` or `/proc/<agent>/task/<tid>/fd` when the agent is dumpable, since listing is plain file permission. With the agent non-dumpable, the kernel denies that too. Following the links is blocked either way.

## Out of scope

- MCP stdio servers. They're started by the MCP client's transport, which has no start hook; scoping them is a follow-up.
- Filesystem or network restriction. Landlock can express both, but that's the wider sandbox work in #651. This change uses Landlock only for its process scoping.
- `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET`, which could break tools that use abstract sockets on purpose.
- Closing the same-uid broker paths. A later change could deny `connect()` to the per-user runtime sockets (`$XDG_RUNTIME_DIR`) with Landlock's unix-socket rules where the kernel has them, and run the agent's own `git` calls with hooks and user or system config off (`-c core.hooksPath=/dev/null`, `core.fsmonitor` unset, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`) and its other helpers from fixed paths.
- Hiding the agent from a listing such as `ls /proc/<pid>/fd`. On Linux that listing is already denied for a non-dumpable process by the directory's ownership, which Landlock doesn't change.

## Testing

- `pkg/childenv`: from a dumpable parent, an unscoped child can follow and open the parent's pipe through `/proc/<ppid>/fd` (the control); a scoped child can do neither. A child started unscoped after a scoped one is unscoped again. On ABI 6+, a scoped child can't signal the parent, and the control can. The agent never restricts itself to start a scoped child (a counter in the restrict path stays at zero) while the child reports itself restricted; that test fails deterministically against a version that restricts an agent thread. The helper passes the command its argv and environment without the marker, and a command it can't exec exits 126 with a reason.
- `pkg/tools`: with `scope_children` set, a bash command can't follow the agent's `/proc/<pid>/fd/1`; with it unset, the same command can. The agent is dumpable in that test, so the scope is what makes the difference. With the wiring removed, the scoped case fails.
- Landlock tests skip when the kernel has no Landlock.
