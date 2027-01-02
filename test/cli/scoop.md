# SuperAO Scoop fixture (#786)

**HOLD** pending native QA and a separately approved, immutable Windows x64
release in the fork. There is no bucket entry or installation command here.

Run `python3 -B test/cli/test_scoop.py -v` from the repository root. The test
generates a candidate `superao.json` in memory using a synthetic ZIP, a digest
of its bytes and a reserved `.invalid` URL. The first pre-install instruction
also throws. Nothing downloads, extracts or executes the payload.

The [Scoop manifest reference](https://github.com/ScoopInstaller/Scoop/wiki/App-Manifests)
defines the architecture-specific URL, SHA-256, pre-install script and shim.
The fixture follows [#771](https://github.com/axisrow/agent-orchestrator/pull/771)
at `cb89f8064a9491f259cb7d1ebed93336e4cbd5b5`. Its Windows ZIP retains
`resources/daemon/ao.exe`, Node and the ACP adapter together. The main branch
at `08ee047d` only builds POSIX host tarballs with tmux.

The proposed user-scoped Scoop shim forwards arguments like #771's launcher.
Running its standalone installer as well would change the existing AO host
junction and `ao.cmd`. Instead Scoop would own the version directory and
`superao` shim. The modeled launcher scopes data and run-file overrides to
the process, defaults to port 3002 and allows `serve --port` to select a free
loopback port. Its PowerShell and batch lines are checked as text only.

Before publication, require all of the following:

- Verify source stamp, native x64 daemon, ConPTY, pinned Node and genuine ACP
  runtime on the exact candidate. Check the separately approved versioned
  HTTPS asset against its independently verified SHA-256.
- In an isolated ordinary Windows Server 2022 account, verify bad-hash and
  foreign-shim refusal, install, version, isolated daemon PID, loopback
  health and readiness, JSON status and normal stop. Disable telemetry and
  avoid provider calls. Verify port isolation and paths with spaces.
- Update between two real candidates, then uninstall. Check that tasks,
  user data, existing AO, other workers and unrelated shims remain intact.
  No global PATH changes, services, scheduled tasks or elevated rights.
