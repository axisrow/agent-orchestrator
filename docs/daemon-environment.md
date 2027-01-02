# Daemon environment: the GUI-launch PATH/credentials problem

Status: proposed
Scope: desktop (Electron) launch of the AO daemon on macOS (and any GUI-launched
desktop platform)

## Summary

When the desktop app is launched from Finder/Dock/Spotlight, the daemon it spawns
inherits a stunted environment (minimal `PATH`, no shell-exported credentials).
The daemon then cannot find `git`/the agent CLIs, and the agents it launches
cannot see API keys. Packaged macOS/Linux builds carry their own tmux and do
not depend on a machine installation; development and standalone daemon runs
still resolve tmux from `PATH`, and on macOS then from the Homebrew and MacPorts
install paths a minimal `PATH` omits. The same app launched from a terminal works,
because a terminal-started process inherits the shell's fully-populated
environment. The fix is to resolve the user's login-shell environment once at
startup and use it as the base for the daemon's environment.

## Problem statement

The Electron supervisor spawns the Go daemon with the environment it forwards in
`daemonEnv()` (`frontend/src/main.ts`), which is essentially `...process.env`
plus AO's telemetry defaults. The daemon, in turn, is the parent of every agent
session (it execs `tmux`, which runs `claude`/`codex`, etc.), and the agent's
`PATH` is derived from the daemon's own `PATH`
(`runtimeEnv` -> `HookPATH(m.executable, os.Getenv, ...)` in
`backend/internal/session_manager/manager.go`).

AO keeps an AO-only directory first after adding agent and Node runtime
directories, including Codex Chat provider launches, and applies the same pin
to reviewer and shell-terminal launches.
Login shells run the user's startup files after that pin, and Codex runs every
agent command through one, so the same launches also get wrappers under
`<data dir>/runtime/login-shell`. `ZDOTDIR` points zsh at files that run the
user's own `.zshenv`, `.zprofile`, `.zshrc`, `.zlogin` and `.zlogout` (from
their `ZDOTDIR`, or `$HOME`) and then put the pinned directory back first.
`BASH_ENV` does the same after a non-interactive bash reads its profile, after
running the user's own `BASH_ENV`, and a one-shot `PROMPT_COMMAND` does it
before an interactive bash's first prompt. A stale `ao` that a startup file
prepends (a legacy npm or Homebrew install, or the `scripts/daemon-build.sh`
link in `~/.local/bin`) therefore no longer wins in zsh or bash. sh, dash, ksh
and fish offer no such hook: `ao doctor`'s `ao-login-shell` check starts the
user's login shell exactly as a session does and names whichever `ao` wins.
An AppImage mounts under a new `/tmp/.mount_*` path on every launch, so a
daemon running from one pins, and gives Codex and Claude Code hooks,
`<data dir>/runtime/ao-current/ao` instead: a link it moves to its own mount at
every start, so sessions that outlive an app restart still reach the app.
When the install directory contains other executable tools, AO creates an
`ao` shim under its resolved absolute data directory instead of promoting those
sibling tools. Windows provides both command-shell and Git Bash compatible
entries in that isolated directory.

So whatever environment the daemon receives propagates to the entire stack:

```
launchd (or terminal) -> Electron main -> daemon -> tmux -> agent (claude/codex)
```

When that environment is impoverished, everything downstream breaks.

### Observed symptoms

All of these were traced to the same root cause:

- Terminal pane stuck on "Terminal disconnected - reattaching...".
- Terminal pane showing "Terminal ended ... but the session is not marked
  terminated yet."
- Sessions stuck `idle` + `is_terminated = 0` in the store, never reaped, and
  therefore not restorable (`Restore` requires `IsTerminated`, otherwise
  `ErrNotRestorable`).
- `tmux list-sessions` showing sessions as alive-but-unreachable or dead,
  depending on which socket universe was inspected.

The unifying cause: the running, GUI-launched daemon cannot execute
`/opt/homebrew/bin/tmux` (and friends), so its liveness probes error
(`ProbeFailed`, never `ProbeDead`, so the reaper never terminates the row) and
its terminal attaches cannot spawn `tmux attach`.

## Root cause: GUI apps do not inherit the shell environment

On macOS, a process's environment is inherited solely from its parent. The
parent differs by launch method:

- **Terminal launch.** The terminal starts a login/interactive shell
  (`zsh -l`). That shell sources `/etc/zprofile`, `~/.zprofile`, `~/.zshrc`,
  etc. Those files are the only thing that sets the rich environment:
  `eval "$(/opt/homebrew/bin/brew shellenv)"` adds `/opt/homebrew/bin` to
  `PATH`; `export ANTHROPIC_API_KEY=...` exports credentials. Every process
  started from that terminal inherits the result. The app works.

- **Finder/Dock/Spotlight launch.** The app is started by **launchd**, not by a
  shell. launchd hands the process a fixed, minimal environment
  (`PATH=/usr/bin:/bin:/usr/sbin:/sbin`, `HOME`, `USER`, `TMPDIR`, little else).
  No shell runs anywhere in the chain, so no rc/profile file is ever sourced.
  The homebrew `PATH` and the exported credentials simply do not exist for the
  app, and `daemonEnv()` faithfully forwards that minimal env down to the daemon.

This is deliberate on Apple's part: GUI apps are decoupled from interactive shell
configuration on purpose (it can be slow, interactive, or machine-specific). The
old `~/.MacOSX/environment.plist` escape hatch was removed years ago. This is the
single most common macOS-Electron footgun; it is why packages like `fix-path` and
`shell-env` exist.

### Why "just forward env" is correct in principle

Forwarding the environment is not the bug. The daemon and agents genuinely need:

- `PATH` to resolve `git`, `node`, and the agent CLIs (plus tmux in development
  and standalone daemon runs);
- `HOME` for config/credentials (`~/.gitconfig`, `~/.claude`, `~/.codex`, ssh
  keys);
- shell-exported credentials (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GH_TOKEN`,
  ...);
- locale/proxy (`LANG`, `LC_*`, `HTTPS_PROXY`);
- AO's own vars (telemetry, `AO_DATA_DIR`, `AO_RUN_FILE`, session ids).

The bug is the _source_ of what we forward: under a GUI launch, `process.env` is
launchd's minimal env, not the shell's. The fix is to forward a _good_ base env,
not to stop forwarding.

## Proposed solution: resolve the login-shell environment

Do not reconstruct the shell environment by hand. Run the user's login shell
once, ask it to print its environment, and adopt that as the base for
`daemonEnv()`.

### The mechanism

```
zsh -ilc 'env -0'
```

- `-l` (login): source `/etc/zprofile` and `~/.zprofile` (where the homebrew
  `PATH` line typically lives).
- `-i` (interactive): source `~/.zshrc` (where most `export` lines live).
- `-c 'env -0'`: run one command and exit. `env` dumps the environment the shell
  built after sourcing all config; `-0` separates entries with NUL bytes instead
  of newlines, so values containing newlines parse unambiguously.

The output is a faithful snapshot of "what a terminal would see." Parse it back
into key/value pairs and merge it under the existing forwarded env so explicit
overrides still win:

```
finalEnv = { ...shellEnv, ...process.env, AO_*: defaults }
```

### Worked example

GUI-launched daemon env (before):

```
PATH=/usr/bin:/bin:/usr/sbin:/sbin
HOME=/Users/<user>
```

After `zsh -ilc 'env -0'` resolution:

```
PATH=/opt/homebrew/bin:/opt/homebrew/sbin:/usr/bin:/bin:/usr/sbin:/sbin
HOME=/Users/<user>
ANTHROPIC_API_KEY=sk-ant-...
GH_TOKEN=ghp_...
LANG=en_US.UTF-8
```

The daemon can now resolve `/opt/homebrew/bin/tmux`, and agents inherit the
credentials.

### Implementation details

Place the resolution in Electron's `daemonEnv()` (`frontend/src/main.ts`), the
parent that hands env to the daemon.

- **Resolve once, cache.** Sourcing rc files can take 100ms to >1s
  (nvm/pyenv/...). Do it a single time at startup; never per-session.
- **Pick the shell robustly.** Prefer `process.env.SHELL`; under launchd it may
  be absent, so fall back to the user record
  (`dscl . -read /Users/$USER UserShell`), then `/bin/zsh`. Do not hardcode zsh;
  honor bash/fish.
- **Isolate the payload.** Interactive shells can print banners/motd/prompts to
  stdout. Bracket the real output with a sentinel and read only after it:
  `zsh -ilc 'echo __AO_ENV_START__; env -0'`.
- **No stdin, with a timeout.** Run with `</dev/null` and a ~2-3s timeout so a
  misconfigured rc that waits for input cannot hang startup.
- **Fallback on any failure.** If the probe fails, times out, or exits nonzero,
  fall back to a static base: prepend
  `/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin` and pull
  through known credential vars. A weird shell config then degrades to "tmux
  and git resolve" rather than "broken."

### Platform scope

- macOS: required (this is where the GUI/launchd split bites).
- Linux: the same class of problem exists for `.desktop`-launched apps; the same
  resolution applies.
- Windows: not applicable in the same form; a static `PATH` floor is sufficient.

This matches what `shell-env`/`fix-path` do; the logic above is the entirety of
it. We shell out once to the user's own shell and adopt its result.

## Testing

- Parser unit test: feed NUL-separated output, including a value containing a
  newline and leading banner noise before the sentinel; assert the resulting map
  is correct and the noise is dropped.
- Fallback test: simulate probe failure/timeout; assert the static PATH floor and
  credential pass-through are applied.
- Manual: launch the packaged app from Finder (not a terminal) on a machine
  without tmux on `PATH`; confirm a new session spawns and attaches through the
  bundled `resources/tmux/bin/tmux`, while `git`/agent binaries still resolve.

## Relevant code

- `frontend/src/main.ts` - `daemonEnv()` (env forwarded to the daemon), daemon
  spawn.
- `backend/internal/session_manager/manager.go` - `runtimeEnv` / `HookPATH`
  (agent `PATH` derived from the daemon's `PATH`); `spawnEnv`.
- `frontend/scripts/build-tmux.mjs` - pinned, checksum-verified static dependency
  build copied into the macOS/Linux package.
- `frontend/src/shared/bundled-tmux.ts` and `frontend/src/main.ts` - packaged
  resource resolution, durable versioned staging under the AO data directory,
  and `AO_TMUX_BINARY`/AO-owned socket injection.
- `backend/internal/tmuxbin/resolve.go` - shared tmux lookup for the runtime,
  spawn gate, `ao doctor`, and system check: `AO_TMUX_BINARY` (fail-closed),
  then the packaged `resources/tmux/bin/tmux`, then `PATH`, then on macOS
  `/opt/homebrew/bin/tmux`, `/usr/local/bin/tmux`, and `/opt/local/bin/tmux`.
- `backend/internal/observe/reaper/reaper.go`,
  `backend/internal/lifecycle/runtime.go` - liveness -> termination
  (`ProbeFailed` never terminates, so a daemon that cannot run `tmux` strands
  sessions).

## Local daemon log retention

The daemon writes its structured runtime records to
`<AO_DATA_DIR>/logs/daemon-YYYY-MM-DD.log` using UTC calendar days. It keeps
seven uncompressed days (including today), then 23 more days in gzip. At startup
and each UTC midnight it compresses eligible days and removes expired files,
including after downtime. The existing stderr stream and launcher crash log
remain in place for boot errors and raw output; the daily archive covers the
daemon's structured log after it acquires its state-directory lock.

Before opening SQLite, the daemon logs a `daemon environment` record with
its effective `home` and `path` and whether it repaired `HOME` (`home_repaired`).
These describe the daemon process before session-specific overrides. Review
local paths before sharing logs.

For coordination deliveries into terminal sessions,
`<AO_DATA_DIR>/prompt-delivery/YYYY-MM-DD.jsonl` holds 30 days of local
diagnostic records. These contain timestamps, phases, and stable fingerprints
of IDs, never prompt text or provider payloads. An attempt records intent to
write into the pane, not acceptance. An accepted event comes from the
correlated prompt hook. A stop is a separate observation: join it by session,
runtime and provider-turn fingerprints when the harness supplies those IDs;
without a matching turn ID, do not treat it as proof the delivery completed.
These files are not uploaded.

## Local terminal backend (new sessions)

On Linux and macOS, SuperAO uses tmux by default for new workers. Standalone
shells and shell capabilities requiring deferred start or native lifetime fencing
remain on the detached native PTY host. `AO_RUNTIME_BACKEND=tmux`
is the explicit equivalent. `AO_RUNTIME_BACKEND=native` opts into the detached
PTY host instead. Windows is unchanged and always uses ConPTY; an explicitly
unsupported backend or misspelled value is rejected at boot. Set the variable
in the daemon's launch environment before starting it; it is not a per-agent
setting. The startup and spawn prerequisite gates follow the selected backend.

This setting applies only to **new** worker sessions. An existing unprefixed
runtime handle always routes to its tmux session, and an existing `ptyhost-v1:`
handle always routes to its native host. Reattach and restart preserve that
backend; neither create nor restart silently falls back to another backend.
If tmux cannot start, install/repair the configured tmux executable or
explicitly select native for a subsequent daemon boot. No live session is
migrated by changing this setting.

The existing private/default tmux socket and exact session names remain the
manual SSH attach path (`tmux attach-session -t =<session-id>` on the default
socket, or `tmux -L <AO_TMUX_SOCKET_NAME> attach-session -t =<session-id>`
when configured). The existing ordinary worker read-only SSH relay continues
to attach the same worker handle through the terminal mux; it does not forward
input without an explicit grant, but its existing grid negotiation is not a
strictly passive no-resize view. The separately fenced standalone-shell passive
route remains native and rejects tmux handles. This default restoration does
not add a new passive tmux transport or alter existing input authorization.
