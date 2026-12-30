# Connect to a local Docker AO installation over SSH

Use this preview with an existing, owner-authorized OpenSSH service on the same computer. Only the SSH port may be reachable on 127.0.0.1. Keep the AO daemon private. Desktop does not start containers, install SSH, grant permissions or enroll hosts.

## Prerequisites

- The host runs AO and has this branch’s CLI. In the SSH account’s normal environment, `ao remote-host snapshot` must return that installation’s API v1 identity, projects and active sessions. A restricted account can allow just this command.
- To show a session’s terminal, the same account must also be allowed to run `ao remote-host terminal`. It takes no arguments: Desktop sends the session ID and the host ID it already verified on the first line of stdin. An account that allows only `ao remote-host snapshot` keeps the read-only page and shows the terminal as unavailable.
- Desktop needs OpenSSH at /usr/bin/ssh and /usr/bin/ssh-keygen, an existing SSH agent available through SSH_AUTH_SOCK and the independently verified key for the exact host and port in ~/.ssh/known_hosts. For nonstandard ports OpenSSH uses [127.0.0.1]:port.
- Use public-key authentication through the agent. Desktop does not prompt for passwords, load private key files, accept unknown hosts, forward the agent or run SSH config hooks. A normal terminal connection relying on an alias, jump host, custom key file or nonstandard trust file may therefore need a different setup. Do not disable host-key verification.

## Connect

On empty Home select **Connect to a remote host**. Enter **127.0.0.1**, the local SSH **Port** and **User**, then select **Connect**. No Docker ID, AO ID or Cloud registration is needed. The form and OS authentication stay separate.

Select a project to see its active session IDs. The page uses the last verified response. **Refresh** runs the fixed command again. The default SSH account can only view sessions. **Disconnect** clears the displayed data and sidebar entries. Closing Desktop clears the selection too.

## View an ordinary session

Choose **Open terminal** next to a session of the verified list. Desktop opens a second SSH connection to the same user and port and runs the fixed command `ao remote-host terminal`; nothing else is executed and no port is forwarded. On the host the CLI checks the daemon’s identity against the pinned host ID, resolves the session to its terminal through the daemon, and streams the daemon’s own terminal frames over that connection.

- The terminal is for viewing. Keystrokes, paste, mouse reports and terminal replies are dropped on the host before they reach the daemon, so the session cannot be typed into, and no new shell can be opened.
- Only the agent’s existing terminal of an active session opens. A missing, terminated or foreign session is reported in the pane and nothing is attached.
- The daemon sees Desktop as another viewer of that terminal, exactly as its own app window: the terminal is sized to the viewer while it is the only one and counts as shown on screen. Keep the pane closed when the session must not be observed.
- A dropped SSH connection reconnects with backoff while the pane is open. One terminal is shown at a time; opening another closes the first.
- Before the pane opens, Desktop reports why nothing arrived: a failed SSH connection (port, user, host key or agent) is named separately from a host whose account gave no terminal.

The first valid response over the trusted SSH channel pins the AO host ID for that user and endpoint for the Desktop process. A replacement installation at the same endpoint is rejected even after disconnect. Before restarting Desktop after a mismatch, verify the expected installation independently. Unreachable hosts, rejected authentication and invalid responses never fall back to a local project or another host.

## Open Claude Code manually on an isolated QA host

The host operator must explicitly enable both sides of this action. Start the isolated daemon with `AO_HOST_ROLE=qa_only`. In the restricted SSH account's forced command, set `AO_QA_CLAUDE_WORKER` to the exact worker ID for both existing commands. Keep the SSH command allowlist, host key checks and forwarding restrictions intact. Never accept this setting from a connecting client. Only grant it to a user trusted to control Claude Code in that worker's workspace.

1. Connect or refresh. Choose **Open Claude Code** beside the selected Claude Code TUI worker. The action can start a fresh process for a confirmed exited worker or attach to a live manual process. It cannot replace a live task, restore an archived worker or open a shell.
2. The worker starts with no task. Use the keyboard in Claude Code's own onboarding screens. The window does not initiate a browser login. After signing in, type directly in the same terminal. This manual launch stays under keyboard control. AO does not inject queued tasks or replay the prior prompt.
3. Use **Back** and reopen the same worker to reconnect. If the process ends or the host reports another generation, refresh before requesting another start. Errors appear in the terminal pane and the host's daemon log.

The CLI uses the same SSH relay and terminal frames. The daemon checks the pinned host, worker and launch generation on a loopback-only mux connection. The ordinary viewer cannot open a manual launch. No shell ID or command is supplied by Desktop.
