# Draft PR to ready for review (#436)

Run `node --test experiments/draft-ready/card.test.mts` from the repository root with Node 24.
The test drives the proposed card action through `click()` with an in-memory provider.
The model uses the generated session PR summary shape and accepts canonical github.com PR URLs.

Only a user click requests the transition. Session completion and AO approval have no side effects.
“Ready for review” says nothing about approval, checks, or permission to merge.
On a stale observation or ambiguous outcome, refresh the card before deciding what to do next.
The preflight and response checks cannot prevent a head change during the provider write.

This experiment adds no visible button, daemon route or live transport. In a production implementation
the daemon must authorize the session and PR association, resolve the provider node ID itself,
perform the checks and mutation, and refresh SCM facts. Keep provider access out of the renderer.
