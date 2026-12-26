# Task intake report

This offline prototype exercises WI-1 from the [owner's assessment](https://github.com/axisrow/agent-orchestrator/issues/548#issuecomment-7999871444).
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

node --test scripts/intake-report.test.mjs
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

The caller retains inputs across runs. This probe has no durable AO state,
approval mechanism, work item conversion, or connection to the launch path.
