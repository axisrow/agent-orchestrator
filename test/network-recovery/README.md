# Terminal network recovery experiment (#561)

Run `node --test test/network-recovery/*.test.mjs` from the repository root.
The fixture models a Claude StopFailure after the clock advances from 0 to
10800 seconds. The wording is reported, the hook envelope and safety facts
are synthetic. No actual incident hook was available.

Proposed daemon boundaries:

1. At lifecycle.foldTurnFailure, preserve refusal handling and the single
   bounded diagnostic for unknowns. Derive a sanitized transport fact from
   a current failure boundary only. Never persist raw hook text. Keep this
   fact visible alongside PR status until a later verified activity event.
2. Reconcile from durable session metadata after wake or restart. Group by
   an opaque identifier for the actual provider endpoint and worker proxy
   route. Probe once per due route with a deadline and jittered backoff.
   A DNS answer alone cannot establish readiness. Persist the retry budget.
3. Re-read identity, current failure, runtime and gates under a delivery
   fence. Claim the turn durably before continuation. Use the existing
   session manager with SkipAgentRelaunch and no replay of the original
   prompt. An uncertain claim needs investigation even after restart.
   Require a correlated start before clearing the failure.

This is a single-writer offline model. JSON round trips stand in for storage,
a synchronous scripted probe stands in for bounded transport I/O, and the
test callback stands in for delivery. AO does not currently supply all the
positive eligibility evidence in this fixture. Production integration needs
that evidence, atomic claim and dispatch fencing, a verified provider-specific
probe and CLI/status projection. Do not infer safety from Idle or PR state.
