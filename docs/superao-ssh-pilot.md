# Trusted SSH QA pilot (read-only)

The existing local Docker SSH profile at `127.0.0.1` is unchanged. For a
nonlocal IPv4 address or ASCII DNS hostname the Desktop form selects an
explicit pilot profile. It uses the existing OpenSSH agent and trusted
`known_hosts` entry for that exact address and port; it does not add keys,
enable forwarding, use an SSH configuration hook, or request a new credential.

The only commands this profile can select are the literal
`~/.local/bin/superao-qa remote-host snapshot` and
`~/.local/bin/superao-qa remote-host terminal`. The host operator provisions
that wrapper separately, pointing to the intended isolated daemon's binary,
data directory, run file and loopback port. The wrapper must refuse other
operations and arguments and must not fall back to another AO installation.
For a Windows OpenSSH host with the default command shell, explicitly select
Windows in the Desktop form. The corresponding fixed commands are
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
