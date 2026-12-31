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

## Read the SSH snapshot journal

In the Desktop shell’s developer console, run `JSON.parse(await window.ao.sshSnapshotReport())` to inspect up to 64 completed snapshot attempts. Reading the report starts no processes or connections. Disconnecting discards an in-flight read. Restarting Desktop clears the history and changes the opaque target IDs.

Each attempt has a sequence number, a target ID scoped to the selected profile, account and endpoint, and UTC start and finish times. The direct route describes Desktop’s SSH configuration. The agent check only tests whether the socket variable is set. The key lookup checks for a local entry. The SSH duration includes the entire fixed snapshot command. A failure phase summarizes recognized diagnostics, with `unknown` for inconclusive SSH errors. Verification checks the returned snapshot and installation pin separately.

`failingSince` records the first observed failed read in a sequence and `recoveredAt` the next verified success for that target while history is retained. These observations cannot establish continuous downtime or its cause. The journal excludes raw output, target details, terminal streams and independent API probes.

## Open Claude Code manually on an isolated QA host

The host operator must explicitly enable both sides of this action. Start the isolated daemon with `AO_HOST_ROLE=qa_only`. In the restricted SSH account's forced command, set `AO_QA_CLAUDE_WORKER` to the exact worker ID for both existing commands. Keep the SSH command allowlist, host key checks and forwarding restrictions intact. Never accept this setting from a connecting client. Only grant it to a user trusted to control Claude Code in that worker's workspace.

1. Connect or refresh. Choose **Open Claude Code** beside the selected Claude Code TUI worker. The action can start a fresh process for a confirmed exited worker or attach to a live manual process. It cannot replace a live task, restore an archived worker or open a shell.
2. The worker starts with no task. Use the keyboard in Claude Code's own onboarding screens. The window does not initiate a browser login. After signing in, type directly in the same terminal. This manual launch stays under keyboard control. AO does not inject queued tasks or replay the prior prompt.
3. Use **Back** and reopen the same worker to reconnect. If the process ends or the host reports another generation, refresh before requesting another start. Errors appear in the terminal pane and the host's daemon log.

The CLI uses the same SSH relay and terminal frames. The daemon checks the pinned host, worker and launch generation on a loopback-only mux connection. The ordinary viewer cannot open a manual launch. No shell ID or command is supplied by Desktop.

## Configure a Claude Code provider

The host owner can separately grant **account administration** to an SSH user. This permission can change the destination of future model traffic and lets that user replace the host's provider credential. Keep it off for viewers. To opt in, set `AO_SSH_ENDPOINT_AGENT=claude-code` inside the trusted forced-command wrapper for the snapshot and endpoint commands. Allow exactly `ao remote-host endpoint` as an additional command for that user. Keep all existing SSH restrictions. Never accept this variable from the client. A view-only Desktop cannot use this permission.

1. Connect or refresh. Choose **Settings · Agents** on the host page or select the SSH host in Desktop's Agents settings. In **Claude Code · Account**, open **Custom base URL**. The installation ID and current destination appear above the form. A local installation has its own Account tab. The Login and Log in again buttons also offer the native login method.
2. Enter the provider URL, auth style and a new key for this host. Use HTTPS. Plain HTTP is restricted to loopback on the selected host. Omit the final `/v1`. Changing scheme, hostname or port requires entering the key again.
3. Enter up to 50 concrete model IDs or choose **Load models** to send an authenticated GET to the provider's `/v1/models` route. This is a preview. An empty catalog, 404, 405 or 403 allows manual entry. A 403 alone cannot confirm inference permissions. A 401 reports a rejected credential. An error leaves the selection intact. Select a default and optionally map each tier and the subagent default to an ID from the list.
4. Choose **Save** to commit the whole profile for future launches. Save does not contact the provider or relaunch a worker. Explicit role pins, including direct mode, project credentials and bound accounts take precedence. Existing automatic launch checks still apply. To remove the profile, choose **Use native settings** and confirm. This leaves Claude Code's own files, unrelated accounts and Gateway providers in place.

The chosen host needs an accessible OS credential store. On Linux this requires an unlocked Secret Service collection on the daemon user's session bus, including on headless installations. macOS uses Keychain and Windows uses Credential Manager. Save fails if storage is unavailable. Desktop sends a newly entered value only after the SSH relay checks the installation and harness. The daemon creates and verifies a new vault item before atomically replacing the non-secret profile. An interrupted update can leave an unused vault item. No credential travels in the response or in a terminal command.

### Claude Code settings

The profile sets `ANTHROPIC_BASE_URL` and either `ANTHROPIC_AUTH_TOKEN` (Bearer) or `ANTHROPIC_API_KEY` (x-api-key). An explicit supported session model or effort wins over the profile default. The other fields map to `ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_HAIKU_MODEL`, `ANTHROPIC_DEFAULT_SONNET_MODEL`, `ANTHROPIC_DEFAULT_OPUS_MODEL`, `CLAUDE_CODE_SUBAGENT_MODEL` and `CLAUDE_CODE_EFFORT_LEVEL`. A subagent can declare its own model. Effort support depends on the selected model and Claude Code version. See [Claude Code model configuration](https://code.claude.com/docs/en/model-config) and the [environment variable reference](https://code.claude.com/docs/en/env-vars).

Leave context and compaction blank for unknown capacity. `CLAUDE_CODE_MAX_CONTEXT_TOKENS` declares a window in tokens for compatible custom IDs. `CLAUDE_CODE_AUTO_COMPACT_WINDOW` sets a compaction limit of at least 100,000 tokens within that window. Increasing it cannot extend a model's capacity. The form caps both values at 10 million tokens. A profile containing a `[1m]` ID accepts only a matching explicit context. Check compatibility across the whole model list before sharing one declaration.

For example, the [Z.AI guide](https://docs.z.ai/devpack/latest-model) documents `https://api.z.ai/api/anthropic`, a `[1m]` model suffix and a compaction window of 1,000,000 for supported combinations. The example is documentation only. Test this feature with an inert loopback catalog and synthetic credentials.
