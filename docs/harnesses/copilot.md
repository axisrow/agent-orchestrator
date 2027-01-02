# GitHub Copilot CLI (optional module)

This is the terminal worker adapter for the standalone GitHub Copilot CLI,
not the older `gh copilot` extension. Like the Grok optional module, AO compiles
its adapter into the daemon, publishes a versioned module manifest, and discovers
installed binaries. It does **not** bundle or install the vendor CLI automatically.
No external plugin code or client-supplied installer commands are executed.

Use the existing Harness settings or CLI:

```sh
ao agent ls --json
ao agent install copilot
ao agent install copilot --pin 1.0.129
ao agent install copilot --uninstall
```

First install is explicit and refuses to replace an already discovered external
installation. The managed release is pinned to official
[Copilot CLI v1.0.129](https://github.com/github/copilot-cli/releases/tag/v1.0.129)
with exact platform asset size and SHA-256 from the official release.
The staged executable is checked for its CLI identity and required terminal
flags before activation. Managed install is available on macOS and glibc Linux
(amd64 and arm64). Windows and unsupported Linux variants must use an existing
compatible CLI through the [vendor's supported methods](https://docs.github.com/en/copilot/how-tos/copilot-cli/set-up-copilot-cli/install-copilot-cli).
The first version does not claim Windows managed installation or musl support.

Use the authentication terminal from Harness settings; confirm the native
folder trust prompt yourself and enter `/login`. Local credential evidence is
only `configured`, not a verified provider authorization. AO does not read the
keychain, invoke `gh auth token`, silently auto-trust a project, or automatically
perform a provider request for this module. Provider authentication and actual
model usage remain explicit user actions. No project credential override or
restricted-tool reviewer launch is claimed. Native TUI launch and exact hook
session-ID resume reuse the former AO adapter; Chat/ACP, reviewer, automated
version refresh and further platform packaging are out of scope.

Only an AO-owned inactive managed binary may be replaced or uninstalled.
Existing external binaries, user credentials/settings, and session records are
preserved. The underlying Copilot CLI is obtained directly from GitHub under
its [vendor license](https://github.com/github/copilot-cli/blob/v1.0.129/LICENSE.md).
The adapted AO terminal adapter remains Apache-2.0; donor fork commit
`646f38835a6e1ec5d05c3ff540fe6b6e4142e999` and the existing Grok module
(#665) supply the initial implementation patterns.

Native artifact installation, terminal login and exact-session resume must be
independently verified before treating the first module as production-ready.
The offline archive fixtures deliberately do not download or use a vendor
binary, account, model, or quota.
