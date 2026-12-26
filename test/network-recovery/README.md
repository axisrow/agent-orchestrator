# Terminal network recovery experiment (#561)

Run `node --test test/network-recovery/*.test.mjs` from the repository root.
The fixture models a Claude StopFailure after the clock advances from 0 to
10800 seconds. The wording is reported, the hook envelope and safety facts
are synthetic. No actual incident hook was available.

The Go tests exercise the daemon polling callback, SQLite reopen, hook
sanitization, HTTP projection and CLI commands with synthetic inputs. Run
from `backend/` with Go 1.27.1:

```sh
go test ./internal/lifecycle ./internal/cli ./internal/httpd/controllers -run NetworkFailure
go test ./internal/observe/activity ./internal/adapters/agent/claudecode -run ClaudeTranscriptAPIError
go test ./internal/httpd/apispec/...
```

Recovery design and remaining adapter requirements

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

The JavaScript model simulates persistence with JSON round trips. The Go
path uses the session activity facts and the existing revision and generation
checks on SQLite updates. A provider supplied via `WithNetworkProvider`
enables a single daemon poll loop. Tests use a mock that confirms or
withholds a start. The loop stores a claim before requesting continuation.
A lost receipt or revision race after that claim requires investigation.

Without a provider, the observed Claude StopFailure wording produces a
durable `enotfound` diagnosis with `Needs attention`. There is no automatic
network request or terminal write. The CLI keeps the daemon's PR status
and reports the diagnosis separately under `turnFailure`. A production
adapter still needs an authoritative route and proof of safe continuation
at dispatch. The observer also checks the latest main-conversation Claude
assistant record of a monitored active turn. A marked API error takes
precedence over `end_turn`. Only the exact diagnosis in one text block
qualifies as ENOTFOUND. The synthetic records do not establish the exact
payload emitted by the incident runtime.
