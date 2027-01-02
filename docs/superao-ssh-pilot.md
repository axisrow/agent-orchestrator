# Trusted SSH QA pilot (read-only)

The existing local Docker SSH profile at `127.0.0.1` is unchanged. For a
nonlocal IPv4 address or ASCII DNS hostname the Desktop form selects an
pilot profile (Auto by default). It uses the existing OpenSSH agent and trusted
`known_hosts` entry for that exact address and port; it does not add keys,
enable forwarding, use an SSH configuration hook, or request a new credential.

Auto sends one fixed `"./.local/bin/superao-qa" remote-host snapshot` request
after the same host-key and public-key checks. This requires the SSH login
directory to be the account home and the existing pilot wrapper to resolve
there (including `.cmd` extension resolution on Windows). No PATH-based AO
lookup or guessed-profile retry is attempted. The host CLI adds only
`osFamily` (`unix` or `windows`) to the v1 snapshot. Desktop verifies the
family and host identity, then checks the exact concrete wrapper again before
registering the concrete profile, identity and positive Auto family pin
through the existing catalog transaction. Auto itself is never a transport
profile. A saved Auto entry requires the same coarse family on every ordinary
refresh/reconnect, including after Desktop or daemon restart; missing or changed
family is refused. Explicitly manual saved entries without a pin remain
compatible with older wrappers and are not silently upgraded. Selecting Auto
explicitly may strengthen the same manual entry after fresh verification; an
existing Auto pin cannot be downgraded by a manual read (forget and explicitly
register again if appropriate). Existing version-1 catalog rows without
`autoOSFamily` remain readable as manual entries; an older daemon that does not
confirm the durable pin cannot complete Auto registration and may refuse to
read a catalog containing the new field rather than silently drop it.
An incompatible login shell or failed discovery requires explicit manual OS
selection for a new/manual entry. Native portable wrapper behavior depends on
the provisioned host.

The explicit Unix profile commands remain the literal
`~/.local/bin/superao-qa remote-host snapshot` and
`~/.local/bin/superao-qa remote-host terminal`. The host operator provisions
that wrapper separately, pointing to the intended isolated daemon's binary,
data directory, run file and loopback port. The wrapper must refuse other
operations and arguments and must not fall back to another AO installation.
For a Windows OpenSSH host with the default command shell, select Windows
explicitly if Auto is unsupported. The corresponding fixed commands are
`cmd.exe /d /c call "%USERPROFILE%\.local\bin\superao-qa.cmd" remote-host snapshot`
and the same literal wrapper with `terminal`. The operator must provision
this ordinary-user wrapper separately, fixing its AO binary, data directory,
run file and loopback port to the intended QA daemon. It must refuse other
operations and arguments, and must fail closed if the selected installation
or daemon is missing. It must preserve stdin/stdout for terminal relay.
No Windows shell, script or path is accepted from the renderer.

For example, the host operator can install this wrapper as
`%USERPROFILE%\.local\bin\superao-qa.cmd` for the non-administrator SSH
account. Set the first path and port to the already installed, running QA
instance (not the user's regular AO). This is an example, not an installer:

```bat
@echo off
setlocal
set "PILOT_HOME=C:\path\to\isolated-qa-home"
set "AO_PORT=17948"
set "AO_DATA_DIR=%PILOT_HOME%\data"
set "AO_RUN_FILE=%PILOT_HOME%\running.json"
set "AO_TELEMETRY_EVENTS=off"
set "AO_TELEMETRY_METRICS=off"
set "AO_TELEMETRY_REMOTE=off"
if not "%~1"=="remote-host" exit /b 64
if not "%3"=="" exit /b 64
if not "%4"=="" exit /b 64
if not exist "%PILOT_HOME%\.local\bin\ao.cmd" exit /b 78
if not exist "%AO_RUN_FILE%" exit /b 78
if "%~2"=="snapshot" goto snapshot
if "%~2"=="terminal" goto terminal
exit /b 64
:snapshot
call "%PILOT_HOME%\.local\bin\ao.cmd" remote-host snapshot
exit /b %ERRORLEVEL%
:terminal
call "%PILOT_HOME%\.local\bin\ao.cmd" remote-host terminal
exit /b %ERRORLEVEL%
```

The wrapper does not replace account-level SSH authorization; it is a
fixed Desktop dispatch target. Do not expose the daemon's loopback port.

Desktop cannot supply a command or path, and never tries the local `ao`
profile after a pilot refusal. The verified AO host identity remains pinned
for this Desktop process, including reconnects and changes between remote
OS profiles for the same SSH address, port and user.

The nonlocal pilot never advertises or invokes the endpoint, task creation or manual worker
capabilities, even if a snapshot supplies them. The viewer relays only
terminal open, resize, close and system ping; it strips arbitrary frame
metadata and does not send input. The host's existing terminal relay keeps
its own identity and read-only checks.

This does not deploy the wrapper, create an SSH tunnel or public daemon
listener, share credentials, register hosts across CLI and Desktop, or
accept a live agent. Shared host discovery remains #749 follow-up; broader
host routing and connection work remain #684 and #710.

## Optional standalone QA shell viewer (#789)

This is a distinct, view-only opt-in for an isolated daemon running with
`AO_HOST_ROLE=qa_only`. It never exposes the ordinary shell-terminal list.
Create an unscoped PowerShell fixture locally through the existing
`POST /api/v1/shell-terminals` on that daemon, using `shell: "powershell"`
(or the installed `pwsh` selector) and `startOnAttach: false`. Use the actual
returned opaque `handleId`. Do not select an auth terminal, project/session
shell or a terminal containing credentials or personal output. Set
`AO_QA_SHELL_HANDLE` in the trusted wrapper to that exact handle; leave it
unset to disable shell viewing. The wrapper's command allowlist is unchanged.
The daemon independently verifies the durable record is a nontransient,
unscoped user shell and the native child has actually started and remains live.
The pilot does not attach tmux panes: attaching a tmux viewer can affect its
grid. Only the native PTY host's zero-grid replay is allowed.

Prepare a harmless deterministic output marker on the isolated fixture
locally; it must not contain credentials or private paths. The verified snapshot
contains only a host-and-handle-derived opaque alias (not the runtime handle,
working directory or title). The Desktop lists one QA shell, opens its existing
mux as a passive observer, and accepts no input or grid changes, even when
no primary viewer remains. Existing primary grid notifications may be rendered
without resizing the runtime. Refresh and reconnect use
the same alias; changing the wrapper handle invalidates an old selection.
The internal loopback-only projection and mux are disabled on working hosts
and cannot be reached through the authenticated LAN listener. A denied or
unavailable fixture does not prevent the regular host snapshot.

To accept on Windows: confirm the ordinary QA account and isolated host role,
create the fixture locally, opt in only its exact handle in the fixed wrapper,
connect the Mac Desktop over the pre-existing SSH trust, refresh and view the
marker, then disconnect/reconnect and confirm the same shell. Confirm an old
alias, foreign id, wrong host, transient auth and not-started/dead child are
refused and that input is disabled. Remove the opt-in and close only the
fixture locally after testing. No model or account used; interactive commands
and launching agent sessions are outside this scope.
