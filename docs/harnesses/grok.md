# Grok Build for terminal sessions

Run `ao agent ls --json` to see the module manifest, installed CLI version, authentication and readiness. Settings → Harnesses lists Grok Build and offers installation and sign-in separately. Listing never installs or updates it. AO discovers an existing executable on PATH or in ~/.grok/bin and leaves its release channel alone.

| Environment | Existing CLI | AO-managed installation |
| --- | --- | --- |
| macOS and Linux, ARM64 or x86-64 | v1 or v2 with supported TUI flags | Stable 1.0.116, rollback pin 1.0.115 |
| Other platforms | Unsupported | Disabled |

Run `ao agent install grok` for a missing CLI. Check the asynchronous job with `ao agent install grok --status`. For an idle AO-managed installation only, use `ao agent install grok --pin 1.0.115` to roll back or `ao agent install grok --pin 1.0.116` to upgrade. Each operation downloads a fresh pinned copy and requires network access. Use `ao agent install grok --uninstall` to remove AO's launcher and active release. External installations, native settings, credentials and chat history are outside that directory. AO refuses managed changes while Grok is in use.

Sign in through the native login action in Settings. A public model list alone does not establish authentication. AO checks for the CLI's explicit account message and a successful plan query with `grok usage --json`. A CLI without usable background service support can remain unverified. Ambient XAI_API_KEY authentication is blocked. Run `ao agent ls --refresh` after signing in. Only request a task when authorized to use the account.

Select terminal mode with `--agent grok --mode tui`. AO requires sandbox support, suppresses automatic CLI updates and waits for the terminal before sending a task. A folder trust prompt blocks delivery. Restore uses the native ID captured by session hooks. Chat/ACP is unavailable in this integration.

## Provenance and verification

The Go terminal adapter and version parser are adapted from [OrchestratorInc/agent-orchestrator](https://github.com/OrchestratorInc/agent-orchestrator/tree/3fe8abb735f19c7e4d331387a40909c2ae2f8849/backend/internal/adapters/agent/grok) under Apache-2.0. The fork uses its own readiness rules, interactive sandbox options and managed installer. It does not import the upstream credential-file parser.

The installer follows the artifact names in [xAI's official installer](https://x.ai/cli/install.sh). SHA-256 values in backend/internal/service/systeminstall/grok.go were calculated from the official HTTPS artifacts. They are repository pins, not vendor signatures. To add a release, review the installer and stable channel again, verify the artifact and banner for each supported platform, and update the reviewed digests and tests together. Never substitute a mutable latest URL or fall back to a shell installer on failure.
