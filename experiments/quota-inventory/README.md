# Offline quota inventory replay (#497)

Run from this directory with Node 22+ and synthetic input only.

```sh
node --test ao.test.mjs
./ao.mjs quota list --json <<'JSON'
{"sessions":[{"id":"demo","harness":"claude-code","screen":"⏺ API Error: Request rejected (429) · [1302][Rate limit reached for\nrequests][FAKE]\n────────\n❯ \n────────"}]}
JSON
```

The example returns one row with `reason=rate_limit`, `httpStatus=429`,
`providerCode=1302` and no reset time. The command consumes stdin only.
It neither connects to AO nor installs an `ao` command.

Each synthetic session has an ID, harness and optional rendered screen.
Use null for an unreadable screen. Optional evidence includes the daemon's
current `turnFailure` projection and a chronological `transcript` array of
synthetic Claude assistant records. The projection takes precedence unless
a later timestamped success supersedes it. Without the projection, supply
transcript records through the current turn or omit them. Terminal fallback
expects a Claude composer and a final error frame. An answer consisting
entirely of a verbatim banner can look identical to a genuine stop.

For Go integration, reuse the session snapshots in
`backend/internal/cli/session_audit.go`, the current-frame checks in
`backend/internal/stateaudit/screen.go` and the structured refusal in
`backend/internal/domain/turn_failure.go`. The existing lifecycle code
clears stored failures on later successful turns. This replay only returns
sanitized rows. It changes no daemon event storage or logging.
