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

## Go CLI

The Go command `ao quota list --json` reads the daemon's active session
list and rendered screens using the same two snapshots as `ao session audit`.
It prefers the current `turnFailure` and never reads transcript files.
A later successful turn clears that fact. A terminal without usable
evidence is reported as unverified. The command never sends input.

With event telemetry enabled, the daemon records a new Claude HTTP 429
as `ao.session.claude_quota` in local SQLite through the existing best-effort
sink. A duplicate delivery does not add another record. The event includes
the AO session ID, time, HTTP status, provider code and validated reason.
It excludes request IDs and provider text and is blocked from remote export.
A terminal-only observation does not create an event.
