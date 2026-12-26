# Task intake report

This offline prototype extends the WI-1 report from the [owner's assessment](https://github.com/axisrow/agent-orchestrator/issues/548#issuecomment-7999871444).
The fork already defines flat form questions in `backend/internal/ports/chat.go`.
The probe mirrors the form fields so a caller can supply answers without a chat session.
It uses the lightweight goal/check pattern discussed for Superpowers. Spec Kit's
spec-to-tasks workflow belongs to later work. Neither requires installing a plugin
to classify a structured request.

Run from the repository root with Node and one JSON object on stdin.

```sh
node scripts/intake-report.mjs <<'JSON'
{"goal":"Build me a super app"}
JSON

node scripts/intake-report.mjs <<'JSON'
{
  "goal":"Make me a small personal calculator",
  "users":"me", "behavior":"add integers", "acceptance":"2 + 3 returns 5",
  "scale":"small", "workers":1, "externalEffects":false, "constraints":"offline",
  "research":{"fork":{"gap":"No calculator in the example project"}}
}
JSON

node --test scripts/intake-*.test.mjs
```

The caller supplies facts. The script does not infer risk from prose.
For `clarify`, add the field named in `question.schema.required` to the original
input and resubmit. Use `small` or `substantial` for scale, a positive integer
for workers and a boolean for external or irreversible effects. Other answers
are nonempty strings. A single small, reversible task produces `lightweight`
with its deliverable and check. Higher risk returns `spec_required`.
Invalid input exits 2. Every report is advisory, including after the last answer.

Reuse is evaluated independently in the order in `scripts/intake-policy.json`.
Supply either a documented `gap` or a `solution` and its `fit` for each checked
source. A missing finding pauses the search. OSS recommendations also require
the evidence fields and numeric thresholds in the policy. These conservative
defaults come from the issue discussion. Unverified or out-of-policy candidates
stay in research. The script trusts supplied evidence and performs no lookups.
Only supply `greenfieldReason` for an explicit decision to skip reuse.
Exhausting all sources alone cannot make that decision.

## Save, review and export locally

Without arguments the script remains stateless. The optional commands below
use Node 24's built-in SQLite in `$AO_DATA_DIR/intake/plans.sqlite` (default
`~/.ao/intake/plans.sqlite`), separate from the daemon database. The example
uses a new disposable directory. Each command reads one JSON object on stdin.

```sh
export AO_DATA_DIR="$(mktemp -d)"
node scripts/intake-report.mjs save <<'JSON'
{
  "id":"notes", "projectId":"example",
  "answers":{
    "goal":"Read notes", "users":"editors", "behavior":"preview local notes",
    "scale":"substantial", "workers":1, "externalEffects":false,
    "constraints":"offline", "acceptance":"Open a saved note offline",
    "research":{"fork":{"solution":"existing viewer","fit":"renders local text"}}
  },
  "spec":{
    "scope":"note preview", "nonGoals":"sync", "verification":"offline fixture",
    "milestones":[
      {"id":"preview", "deliverable":"viewer", "dependsOn":[], "expectedPRs":1,
       "budget":"30 minutes", "checkpoint":"demo", "acceptance":"preview matches text"}
    ]
  }
}
JSON
echo '{"id":"notes"}' | node scripts/intake-report.mjs status
```

Start with just an id and `answers.goal` to clarify incrementally. Send the
returned hash as `previous` on each subsequent save, approval or export.
For example, save `{"id":"notes","previous":"HASH","answers":{"users":"authors"}}`
to change the audience. Answers merge by field. Supply the complete replacement
for `research` or `spec`. Clear a prior greenfield choice with
`"greenfieldReason":null`. Every save creates a new version without approval.

Changing the project or a requirement clears the prior spec, research and
greenfield decision. Supply replacements in the same save or a later one.
Adding or editing a spec also requires resubmitting the applicable research
or greenfield reason. The tool rejects a non-goal identical to the goal,
scope, behavior or a deliverable after trimming and ignoring case. Reviewers
still need to check meaning and confirm the applicability of supplied evidence.

Status shows the latest answers, question, reuse evidence and spec. Review that
version before authorizing it. Replace HASH below with the exact reviewed hash.

```sh
echo '{"id":"notes","previous":"HASH","by":"owner"}' | node scripts/intake-report.mjs approve
echo '{"id":"notes","previous":"HASH"}' | node scripts/intake-report.mjs export
```

Approval records the supplied name and time. This local tool trusts the caller
and filesystem. It cannot authenticate the owner. Export requires a project,
complete answers and a recommendation or explicit greenfield reason. Lightweight
tasks export one item without a specification. Once a spec is required, the
current version must have a spec and explicit approval, even after risk edits.

Export returns dependency-ordered work items with a stable `clientRequestId`
per revision and item. Each `request` matches the fork's `DelegateTaskRequest`
for `POST /api/v1/orchestrators/delegate`. The JSON brief includes scope, reuse
decision and acceptance checks. Milestone IDs must be unique, dependencies
acyclic and briefs at most 16 KiB. Expected PR count is optional.

The script only emits JSON. It never submits requests, schedules dependencies
or launches workers. An external consumer must check the current revision again
before submission, wait for prerequisites and enforce budgets. Exported copies
cannot be revoked. The daemon does not enforce this local approval record.
