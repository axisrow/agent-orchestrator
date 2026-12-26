# ao qa

QA acceptance passes for a worker's PR. A pass answers "can the user do what
this PR was opened for?" by walking user scenarios. It does not replace the
code review.

## Syntax

```text
ao qa list [worker-session-id] [--session <id>]
ao qa trigger [worker-session-id] [--session <id>] [--pr <url>]
ao qa submit [worker-session-id] --run <run-id> --pr <url> --sha <commit> --report <file|->
```

## Gate

A pass starts only after an actual approval of exactly the PR's current head,
and never while the review loop is still running or requesting changes. One
pass holds a PR commit at a time: a repeated trigger returns the pass that
already holds it. A push retires the pass recorded for the earlier commit and
its report is no longer accepted. A blocked, failed or cancelled pass can be
repeated by hand; the daemon never repeats a pass on its own. The commit must
also be in the worker's checkout; otherwise the gate stays closed as
`sha_unavailable`.

## Commands

- `list`: the worker's QA mode, the gate decision per PR and every recorded pass.
- `trigger`: start a pass for the current commit. When it may not start, the daemon answers `QA_GATE_CLOSED` with the reason.
- `submit`: record a QA report for one running pass. `--report` is a JSON array of scenarios, each with `action`, `expected`, `actual`, `evidence` (a screenshot path or a short log) and `outcome` (`passed`, `failed` or `blocked`). The verdict follows from the scenarios: any failed scenario fails the pass, otherwise any blocked one blocks it. The same report may be sent twice; a different one is rejected. `submit` must run from a checkout at exactly `--sha`: from another commit, or outside a checkout, it refuses before anything reaches the daemon.

Submit with `ao qa submit` only: AO records the report with its pass, PR and
commit. Never post the report to GitHub yourself.

## Modes and the QA session

- In a single-repository project connected to an AO daemon, select **QA acceptance** under **Pull requests** in project settings. The default is **Off**. Choose **Manual** or **Automatic** to set `qaMode`.
- The worker’s PR card shows the current commit, verdict, scenarios, evidence and a link to the QA session. Expand **Previous runs** to inspect reports for older commits. A stale pass cannot authorize the current head.
- QA receives the original task and the matching PR title and description as untrusted requirements. Missing or ambiguous acceptance criteria should yield `blocked`.
- Codex uses read-only Chat. If AO reports `QA_AUTH_REQUIRED`, sign in to the selected agent on the daemon host through its normal account settings, then retry from the PR card or CLI. An authentication failure has no verdict. It cannot satisfy the merge gate.
- `trigger` starts one QA worker session per pass. It is review-only: it cannot commit, push or merge, automatic code review stays off for it, and AO checks out the approved commit detached in a separate worktree before starting the agent. AO verifies the checkout on restore and submit. Keep tracked files unchanged and put build outputs in a disposable directory. QA sessions cannot spawn child workers.
- In `auto` the daemon starts one pass per approved PR head by itself.
- `list` shows the QA session of each pass. The next sweep ends a running pass whose QA session is gone or terminated (`qa_session_ended`), or was never recorded because the daemon stopped mid-launch (`launch_interrupted`). A pass with a live session is left alone, and after such an ending the repeat is by hand.

**Examples:**

```bash
ao qa list mer-1
ao qa trigger mer-1 --pr https://github.com/owner/repo/pull/42
ao qa submit mer-1 --run <run-id> --pr https://github.com/owner/repo/pull/42 --sha <commit> --report report.json
```
