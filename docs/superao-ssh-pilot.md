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
Desktop cannot supply a command or path, and never tries the local `ao`
profile after a pilot refusal. The verified AO host identity remains pinned
for this Desktop process, including reconnects.

The nonlocal pilot never advertises or invokes the endpoint, task creation or manual worker
capabilities, even if a snapshot supplies them. The viewer relays only
terminal open, resize, close and system ping; it strips arbitrary frame
metadata and does not send input. The host's existing terminal relay keeps
its own identity and read-only checks.

This does not deploy the wrapper, create an SSH tunnel or public daemon
listener, share credentials, register hosts across CLI and Desktop, or
accept a live agent. Shared host discovery remains #749 follow-up; broader
host routing and connection work remain #684 and #710.
