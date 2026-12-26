# Offline calibration for #584

From a clean checkout on Linux with Bash, Git, Python 3.9+, GNU coreutils and
strace with syscall injection in /usr/bin, run one fresh fixture per invocation.

```sh
bash test/headless/benchmark.sh
bash test/headless/check.sh  # negative controls, no benchmark samples
```

The first command emits one JSON record on success. A private HOME, empty
inherited environment for the fixture, file-only Git transport and strace
socket denial cover all fixture descendants. The smoke agent only echoes stdin.
No model executable, API request or token generation is part of this workload.
Even a handled Internet socket attempt invalidates the sample. Local AF_UNIX
name service probes must also be denied. A failed tracer or 30 s timeout fails
the command. Use only these trusted fixtures, not arbitrary agent code.

The onboarding fixture creates a local bare remote and clone. The driver
creates a worktree, sends one task to the cloud smoke agent, commits its
receipt, and pushes to a new local branch. It checks the remote commit count,
SHA, receipt and unchanged main before removing the clean worktree.
Times are monotonic offsets in ns including tracing overhead. Wall time
includes fixture creation through worktree removal, excluding shell setup
and final temporary directory cleanup. Child CPU is cumulative during the
sample. RSS is the largest child peak including version probes, not total PSS.
Cold means new state, with no attempt to flush OS caches.

## Path to the daemon benchmark

This measures fixture costs only. Keep setup separate from AO latency.

- Reuse backend/e2e/harness_test.go for isolated daemon state and HTTP spawn.
  Do not enable the general AO_CHAT_E2E suite, which can spend tokens.
- backend/internal/adapters/agent/fake provides timed hooks. Its pr-push
  marker is synthetic and hook failures can be ignored. Verify persisted
  events independently.
- backend/e2e/qa_daemon_smoke_test.go has a deterministic ACP peer and
  SHA checks. Its seeded approval cannot stand in for review publication.
  backend/internal/cli/report_e2e_test.go covers report round trips.

For a separate daemon experiment allow only isolated loopback and local IPC,
retain external egress denial, and correlate issue, session, PR and head SHA
through queue, first event, CI, published verdict, QA, merge, delivery and
archive. Count acceptance only after durable delivery and archive checks.
Keep rework and report-only runs separate. No daemon, acceptance rates,
percentiles, A/B speedup or real GitHub scenario are measured here.
