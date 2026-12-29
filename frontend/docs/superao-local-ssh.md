# Read a local Docker AO installation over SSH

Use this preview with an existing, owner-authorized OpenSSH service on the same computer. Only the SSH port may be reachable on 127.0.0.1. Keep the AO daemon private. Desktop does not start containers, install SSH, grant permissions or enroll hosts.

## Prerequisites

- The host runs AO and has this branch’s CLI. In the SSH account’s normal environment, `ao remote-host snapshot` must return that installation’s API v1 identity, projects and active sessions. A restricted account can allow just this command.
- Desktop needs OpenSSH at /usr/bin/ssh and /usr/bin/ssh-keygen, an existing SSH agent available through SSH_AUTH_SOCK and the independently verified key for the exact host and port in ~/.ssh/known_hosts. For nonstandard ports OpenSSH uses [127.0.0.1]:port.
- Use public-key authentication through the agent. Desktop does not prompt for passwords, load private key files, accept unknown hosts, forward the agent or run SSH config hooks. A normal terminal connection relying on an alias, jump host, custom key file or nonstandard trust file may therefore need a different setup. Do not disable host-key verification.

## Connect

On empty Home select **Connect to a remote host**. Enter **127.0.0.1**, the local SSH **Port** and **User**, then select **Connect**. No Docker ID, AO ID or Cloud registration is needed. The form and OS authentication stay separate.

Select a project in the sidebar to see its active session IDs. This read-only page uses the last verified response. **Refresh** runs the fixed command again. No background connection, polling, command console, session launch or changes to projects are provided. Settings and language changes keep the selection. **Disconnect** clears the displayed data and sidebar entries. Closing Desktop clears the selection too.

The first valid response over the trusted SSH channel pins the AO host ID for that user and endpoint for the Desktop process. A replacement installation at the same endpoint is rejected even after disconnect. Before restarting Desktop after a mismatch, verify the expected installation independently. Unreachable hosts, rejected authentication and invalid responses never fall back to a local project or another host.
