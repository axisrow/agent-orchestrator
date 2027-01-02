# ao review

Review a GitHub PR independently or manage a worker's reviewer.

AO's reviewer is an isolated reviewer agent for implementation PRs owned by an
AO worker. To review that worker's PR, use `ao review trigger`. Inside a worker,
the review commands default to the calling session (`AO_SESSION_ID`), so
`ao review trigger` reviews your own implementation PR. An orchestrator passes
the implementation worker's session id.

Without `--mode standalone`, `ao review pr` uses worker sessions. It detects whether
the PR is this project's own (canonical repo, or the author/repository owner in
the project's own accounts) and spawns accordingly — an Edit-capable claimed
worker for own PRs, or a review-only session with mutation tools denied for
foreign ones. To publish a single review without a worker, use
`ao review standalone`. Otherwise, spawning a normal review-only worker without claiming or attaching the
target PR works the same way. Do not run `ao review trigger` on a foreign PR
outside its session, create an ownership-only placeholder, or require an
implementation owner just to review the PR.

AO's review is internal. An AO approval is not a GitHub approval: it does not
satisfy required or independent-account reviews or branch protection, and it
does not authorize merging.

## Monitoring worker, reviewer and CI independently

An idle worker is not necessarily stuck. The sidebar timer measures the worker's
last activity, not the native reviewer's progress. For a PR, inspect
`ao session get <worker> --json`, `ao review ls <worker> --json` and the SCM/CI
state on the exact current head. A reviewer can be active while its worker
waits; CI can be running or awaiting a receipt at the same time. Show the
separate elapsed times, reason for waiting, responsible party and next action.
Do not start a duplicate worker or review just because one timer is old. When
both parties are idle, check whether a permission, user decision, delivery
acknowledgement, or external gate is actually outstanding.

### Proposed adaptive watchdog contract (issues #596 and #612)

This is the intended monitoring policy, not a claim that AO already implements
an adaptive p95 detector.

- **Measure progress gaps, not session age.** Use meaningful progress such as
  new commits or diffs, completed tests, distinct tool results, active reviewer
  results and exact-head CI events. Track independent timestamps for worker,
  reviewer and external gate. Token consumption, repeated tool calls and
  cosmetic UI activity alone do not prove progress.
- **Learn the normal gap.** The simplest candidate is the empirical p95 of
  recent progress gaps in successful comparable operations, stratified by
  user, project, operation/role and harness when sample sizes permit. Require
  a minimum useful sample (for example 20); fall back to a documented broader
  comparable cohort or report insufficient data. Explicit user policies and
  known deadlines take priority. Do not mix model, CI and human-wait times.
  Exclude paused, scheduled, quota Retry-After, required permission and
  unavailable-provider periods. Do not learn pathological stalls as normal.
- **Above p95 is a diagnostic signal, not a kill timeout.** A user's normal
  workflow may contain productive 12-hour jobs. Check whether meaningful
  progress continues and whether another gate is working; show elapsed gap,
  threshold, reason and responsibility. Repeated identical calls/results,
  errors or A-B-A transitions without progress corroborate a cycle. One
  diagnostic incident per signature; recheck on meaningful change or bounded
  backoff rather than notification storms.
- **Act on the cause.** Route to the existing capable owner; if that session
  cannot act, make the capability or approval blocker explicit. Never
  automatically elevate permissions, launch another worker or terminate
  solely because p95 was exceeded. For new pathological patterns, deduplicate
  an incident and verify a source-code fix with a regression test.
- **Acceptance:** productive 12-hour job; idle worker with live reviewer;
  both idle awaiting a human; above-p95 repeated failure; cold start;
  head changes; daemon restart; different users with different normal times.
  Preserve timestamps and avoid duplicate alerts. Reuse existing lifecycle
  events and loop/stall detection rather than adding a second monitoring stack.

## Syntax

```
ao review <subcommand> [args] [flags]
```

The review loop can be inspected, submitted, cancelled, or triggered again.

## Subcommands

---

### ao review standalone

```bash
ao review standalone https://github.com/acme/widgets/pull/42
ao review standalone --json
ao review standalone https://github.com/acme/widgets/pull/42 --project PROJECT_ID
```

With a full GitHub URL, this requests one independent review. The AO daemon
posts the verdict, summary, findings and both commit SHAs in one ordinary PR
conversation comment, including on your own PRs. This does not submit a formal
GitHub approval or change request. Use `ao review pr <url> --mode standalone`
for the same behavior.
Omit the URL to see saved jobs, or expand **Standalone PR reviews** in Home or Overview.
The daemon may read model and effort preferences from its local
`review-defaults.json`. To explicitly use the reviewer preferences of an already
registered active project matching the PR repository, pass `--project PROJECT_ID`
(or the optional project field in the review form). This copies model/effort only;
it does not use a project checkout, credentials, permissions, sessions, or create
a project. An explicit override is not supported for AO Mate pilot commands.
A daemon without the project-specific request route refuses rather than silently
using defaults.
AO launches its regular read-only Claude Code reviewer with the existing
Z.AI Coding Plan sign-in. No project, worker, or additional key
is required. Only request reviews for repositories authorized for this provider.
The reviewer gets the exact base-to-head diff in a private directory. Missing
patches, comparisons with 300 or more files, and diffs exceeding 256 KiB
block review. Set `AO_STANDALONE_REVIEW_CAPACITY` on the daemon to limit
concurrent jobs (default 2, maximum 32).

Standalone review requires isolation on Debian Linux amd64. Set
`AO_STANDALONE_REVIEW_SANDBOX=bwrap` on the **daemon** before startup.
It requires bubblewrap with unprivileged user namespaces, systemd socket
utilities, a native Claude Code binary and an existing paired Z.AI Coding
Plan gateway login for `https://api.z.ai/api/anthropic`. AO checks the
configuration before queuing and again at launch. A missing or unsupported
setting or an unavailable sandbox blocks the request. There is no unconfined
retry. Reviewing a worker session does not require this setting.

On macOS, open **Overview → Standalone PR reviews** and select an already
connected, trusted HTTPS host before entering the URL. Both the desktop
and host need a version of AO that reports the isolation setting. The host
must meet the Linux requirements above and have its own existing Claude
Code and GitHub access. The desktop sends the PR URL using the paired AO
connection. The selected host owns the queue, reviewer and publication.
For CLI use, run the same command on that host.

AO has no supported local sandbox for the full Claude Code process on
macOS. Without a compatible host, standalone launch stays blocked.
Disconnecting never moves a request to another host. Reconnect to the
same host to check an in-flight review before resubmitting.

The isolated reviewer has a fresh home and private PID and network
namespaces. Its two local connections carry the current run's submit and
TLS to the fixed model destination. Only the daemon publishes. The reviewer
and its descendants can see the native model credential. Use a trusted
Claude Code installation and a host approved for this provider.

The isolated launch sets Claude Code's permission mode to `default` so the
fresh profile can use AO's permission hooks without interactive auto-mode
consent. To request native reasoning effort, set `CLAUDE_CODE_EFFORT_LEVEL`
on the daemon (`low`, `medium`, `high`, `xhigh` or `max`). If unset, Claude
chooses the level. Provider support varies by model.

For a stalled review, check the daemon's reviewer auth probe, terminal
creation, sandbox progress and submit acceptance. `configured` indicates
local credentials. `relay_dials` counts outbound TCP attempts and
`relay_connected` counts successful connections. Neither verifies an API
response or the effort applied by the provider. A missing supervisor
snapshot is reported as `sandbox=unobserved`. After an exit or timeout,
`ao review standalone --json` includes the last available progress in the
job's problem description.

If sign-in is required, reconnect GitHub on the machine running AO
(`gh auth login`) or sign in to Claude Code in AO as directed, then resubmit
the URL. If GitHub denied the comment, check the account's permission to comment.
Resubmitting the same head and base reuses the saved verdict without a model
call. After an uncertain response, AO uses GitHub's GraphQL viewer to verify
the current account or bot. The author's ID and login, full comment and run
marker must match. If verification fails, the outcome remains uncertain and
resubmitting checks again without posting. Check `ao review standalone` for
the link or error.

Approval ends the job. A claim alone cannot prove which session originally
implemented the change. When routing is blocked, verify the original AO or
cloud thread and pass the displayed review and inline findings to it manually.
This command never claims a PR, starts a worker, merges, or closes an issue.

### ao review pr

By default this branches by ownership and spawns a worker. Own PR (repository matches the project's canonical repo, or the PR's
author or repository owner is in the project's own accounts): spawns a full
worker, claims the PR, and — when the project has auto-review enabled — starts
the reviewer whose inline findings loop back to the worker as fixes. Foreign PR
(everything else, including an unparsable repository): spawns a review-only
session whose launch denies Edit/Write and push tools (a mutation tool call
fails at the tool layer), claims nothing, and starts the reviewer with
auto-inject off, so the result is a published verdict on GitHub with no fix
loop. `--mode own|foreign` overrides detection. The active mode is stated in
the command output, the worker's prompt, and `ao session get`
(`review mode: review-only (foreign)`).

**Syntax:**
```
ao review pr <pr-ref> [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--project string` | Project id to spawn the review session in | `AO_PROJECT_ID`, the calling session's project, or the current registered repo |
| `--mode string` | Choose `standalone` (full URL only), `own`, or `foreign` | Detect by ownership |
| `--name string` | Display name for the spawned session | Derived from the PR title |
| `--no-takeover` | Own mode: refuse if another active session owns the PR | Takeover allowed |

**Examples:**

```bash
# The entrypoint decides: own PR → review+fix worker, foreign PR → review-only
ao review pr https://github.com/acme/widgets/pull/42
```

```bash
# Force the safe mode regardless of detection
ao review pr 42 --mode foreign
```

---

### ao review ls

List review runs for a worker session (default: the calling session). Alias: `list`.

**Syntax:**
```
ao review ls [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output reviews as JSON | - |

**Example:**

```bash
ao review ls mer-3
```

---

### ao review submit

Record a reviewer's result for a worker's PR.

**Syntax:**
```
ao review submit [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--body string` | Review body: a path to a Markdown file, or `-` to read from stdin | - |
| `--review-id string` | Id of the GitHub PR review just posted (the `.id` from the `gh api` POST that created the review) | - |
| `--reviews string` | JSON review results array or object: a path, or `-` to read from stdin | - |
| `--run string` | Review run id | Required |
| `--session string` | Worker session id (or pass it as the positional argument) | - |
| `--verdict string` | Review verdict: `approved` or `changes_requested` | Required |

If the local daemon is restarting when a result is submitted, AO retains the
parsed result in memory and retries the same idempotent request for up to 30
seconds. Validation errors return immediately. If the daemon remains unavailable,
the command reports failure and can be repeated safely; daemon idempotency
handles the case where an earlier connection dropped after committing the result.

**Examples:**

```bash
# Submit an approved review for session mer-3
ao review submit mer-3 --run review-run-1 --verdict approved
```

```bash
# Submit a changes-requested review with a body from stdin
echo "Please fix the null check on line 42." | ao review submit --session mer-3 --run review-run-1 --verdict changes_requested --body -
```

---

### ao review cancel

Cancel every running review for a worker's PR (default: the calling session). Alias: `stop`.

**Syntax:**
```
ao review cancel [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--session string` | Worker session id (or pass it positionally) | - |

**Example:**

```bash
ao review cancel mer-3
```

---

### ao review trigger

Start AO's reviewer on a worker's open PR heads (default: the calling session).
Aliases: `execute`, `restart`. Reviewer panes cannot run it.

**Syntax:**
```
ao review trigger [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--session string` | Worker session id (or pass it positionally) | The calling AO session |
| `--pr string` | Review only this session's implementation PR URL, attaching it to the session first if AO does not track it yet (never from another active session). Do not pass an external review target | Every eligible PR on the session |
| `--agent string` | Reviewer agent for this pass only (alias `--harness`) | Session reviewer, then project reviewer, then the project's default worker agent |
| `--model string` | Reviewer model for this pass only | As above |
| `--effort string` | Reviewer reasoning effort for this pass only | As above |
| `--rerun` | Review a head that already has a review again, or add a reviewer with a different agent alongside one that is still running. A project allows one reviewer per head by default (`maxReviewersPerHead`); a second reviewer is rejected unless the project raised the cap | - |
| `--no-inject` | Leave the session's review auto-inject setting unchanged | Auto-inject is turned on |

AO fetches the session's PRs fresh from the provider before deciding what is
due, so the pass covers the commit really on the PR. Right after opening a PR,
pass `--pr <url>`.

A head that is already being reviewed, or already has a review, is not reviewed
again: the command exits 1 with `REVIEW_ALREADY_RUNNING` or
`REVIEW_HEAD_ALREADY_REVIEWED` and says what to do. Push new commits, or pass
`--rerun`. The trigger re-reads the PR from the provider first; if you
just pushed and it still says already reviewed, wait a few seconds and retry. The same reviewer agent never runs twice on one head at the same time.

By default the command turns on the worker session's review auto-inject. The
reviewer posts an inline GitHub comment for each change it requires, and AO
forwards those comments to the worker like any other review comments. An
approval adds no comments, so check the verdict with `ao review ls`. If a run
shows `failed` or `cancelled`, trigger again; nothing else reports it.

A project allows one reviewer per PR head by default (`maxReviewersPerHead`).
Adding a second reviewer on the same head is a documented second-opinion
feature, but it is the owner's call: the daemon rejects the trigger with
`REVIEWER_LIMIT_REACHED` while the cap is 1, and a worker must not add one
without an explicit instruction in its task — report the rejection instead of
retrying. Raise the cap in the project settings to make second opinions
available. `ao review ls` shows how many reviewers cover each head and which
trigger source (manual, agent, auto) added each.

**Examples:**

```bash
# Inside a worker: request a review of this session's PR once it is ready
ao review trigger
```

```bash
# Orchestrator: review a worker's PR with a specific reviewer
ao review trigger mer-3 --agent codex --model gpt-5.5
```

```bash
# Add a second opinion on the same commit while the first reviewer runs
# (rejected with REVIEWER_LIMIT_REACHED unless the project raised maxReviewersPerHead)
ao review trigger --agent claude-code --rerun
```
