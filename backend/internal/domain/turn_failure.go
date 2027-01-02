package domain

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Turn failure sources — who proved the terminal turn ended on an error.
const (
	// TurnFailureSourceHook is a StopFailure hook delivery: the provider told
	// AO the turn failed, naming a class it may not classify further.
	TurnFailureSourceHook = "hook"
	// TurnFailureSourceScreen is a refusal on the current rendered terminal frame.
	TurnFailureSourceScreen = "screen"
	// TurnFailureSourceTranscript is the turn journal (native transcript)
	// proving the turn's boundary record carries an error.
	TurnFailureSourceTranscript = "transcript"
)

// Turn-failure diagnostic outcomes. One bounded, read-only read of the turn
// journal produces exactly one outcome per failure; it never retries.
const (
	// TurnDiagIdentified: a status/code was reliably parsed for the failure.
	TurnDiagIdentified = "identified"
	// TurnDiagUnknown: the source was read but names no reliable code — the
	// cause needs user attention.
	TurnDiagUnknown = "unknown"
	// TurnDiagUnverified: the source could not be read (absent, unreadable, or
	// carrying no boundary record) — the failure is reported unverified rather
	// than inventing a clean or a detailed result.
	TurnDiagUnverified = "unverified"
)

// Refusal reasons: what a provider's refusal of a turn (HTTP 429) meant, read
// only from the provider's own bracketed code or its error-class token.
const (
	// TurnRefusalRateLimit: requests arrived too fast (provider code 1302).
	TurnRefusalRateLimit = "rate_limit"
	// TurnRefusalUsageLimit: a subscription window is used up (1308).
	TurnRefusalUsageLimit = "usage_limit"
	// TurnRefusalModelUnavailable: the plan does not include the model (1311).
	TurnRefusalModelUnavailable = "model_unavailable"
	// TurnRefusalUnknown: a 429 whose cause nothing recognized.
	TurnRefusalUnknown = "unknown"
)

// TurnFailure is the sanitized record of a terminal turn that ended on an
// error no known-class classifier recognized. It carries the fact of the
// failure (At, Source) separately from its cause classification: Class holds
// only a validated provider class token, Code only a reliably parsed HTTP
// status. Raw provider messages, prompts, request ids and log excerpts never
// reach this record.
type TurnFailure struct {
	At time.Time `json:"at"`
	// Source is the evidence origin: hook, transcript or screen.
	Source string `json:"source"`
	// Class is the sanitized provider error-class token (e.g. api_error) when
	// the delivery named one, empty when the event arrived cause-less.
	Class string `json:"class,omitempty"`
	// Code is a reliably parsed provider status code, 0 when none.
	Code int `json:"code,omitempty"`
	// Status is the diagnostic outcome: identified, unknown, or unverified.
	Status string `json:"status"`
	// Reason names what a refused (429) turn meant: rate_limit, usage_limit,
	// model_unavailable, or unknown. Empty on a failure that was no refusal.
	Reason string `json:"reason,omitempty"`
	// ProviderCode is the provider's own error code (e.g. 1308), 0 when none.
	ProviderCode int `json:"providerCode,omitempty"`
	// ResetAt is the reset time the provider stated explicitly and that parsed
	// to a plausible instant. Nil when it stated none or an unusable one.
	ResetAt *time.Time `json:"resetAt,omitempty"`
	// Reconcile is the one automatic decision taken for a quota-interrupted
	// turn (fork issue #678). It rides the record into the durable hook-fact
	// blob, so a duplicate tick or a daemon restart never repeats it.
	Reconcile *TurnReconcile `json:"reconcile,omitempty"`
}

// Turn-reconcile outcomes (fork issue #678).
const (
	// TurnReconcilePending is the durable intent before any dispatch. It does
	// not prove either that the prompt was sent or that the agent accepted it.
	TurnReconcilePending = "pending"
	// TurnReconcileResumed is recorded only after the agent accepted the exact
	// correlated continuation.
	TurnReconcileResumed = "resumed"
	// TurnReconcileMergedExternally: the session's PR merged elsewhere while it
	// was interrupted; the stale resume is retired.
	TurnReconcileMergedExternally = "merged_externally"
	// TurnReconcilePRClosedUnmerged: the PR closed without a merge; the work is
	// not complete and is left to the user.
	TurnReconcilePRClosedUnmerged = "pr_closed_unmerged"
	// TurnReconcileBlocked: the turn was not resumed and will not be
	// automatically; Reason says why.
	TurnReconcileBlocked = "blocked"
)

// TurnReconcile is the durable receipt of the one decision taken for a
// quota-interrupted turn. It never carries provider text.
type TurnReconcile struct {
	At time.Time `json:"at"`
	// Outcome is one of TurnReconcilePending, TurnReconcileResumed, TurnReconcileMergedExternally,
	// TurnReconcilePRClosedUnmerged, or TurnReconcileBlocked.
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// PRURL, HeadSHA and MergeCommitSHA identify the pull request an
	// external-merge receipt was read at, and the exact head that merged.
	PRURL          string `json:"prURL,omitempty"`
	HeadSHA        string `json:"headSHA,omitempty"`
	MergeCommitSHA string `json:"mergeCommitSHA,omitempty"`
	// ReviewRetiredAt is when the worker's pending review of that merged PR
	// was retired. Nil while it still is not.
	ReviewRetiredAt *time.Time `json:"reviewRetiredAt,omitempty"`
	// DeliveryID names the one resume message. AcceptedAt is when its session
	// accepted it; nil means not accepted. Attempts counts dispatch intents,
	// not proof of delivery. Retryable is set only by a proven pre-send
	// failure; an unacknowledged or crashed dispatch must never be replayed.
	DeliveryID string     `json:"deliveryID,omitempty"`
	AcceptedAt *time.Time `json:"acceptedAt,omitempty"`
	Attempts   int        `json:"attempts,omitempty"`
	Retryable  bool       `json:"retryable,omitempty"`
}

// TurnRefusal is the structured cause of a refused turn: the provider's own
// code, what it means, and the reset time it stated.
type TurnRefusal struct {
	Reason       string
	ProviderCode int
	ResetAt      *time.Time
}

// turnRefusalRe reads the provider's bracketed error "[1308][message]": the
// code and its message. The trailing request-id bracket is never captured.
var turnRefusalRe = regexp.MustCompile(`\[(\d{4})\]\[([^\[\]]*)\]`)

var directUsageLimitRe = regexp.MustCompile(`(?i)^(?:⏺\s*)?(?:api error:\s*)?http\s+429\s*/\s*\[1308\]\s*(usage limit reached\b[^\[\]]*)`)

// IsDirectUsageLimit identifies the provider's HTTP usage banner with or without
// Claude's API Error prefix. The terminal observer cannot date its reset.
func IsDirectUsageLimit(details string) bool {
	return directUsageLimitRe.MatchString(details)
}

// Match exactly one reset clause and its complete clock and optional zone.
// A partial match could silently interpret an unsupported zone as local time.
var turnResetClauseRe = regexp.MustCompile(`(?i)\bresets? at\s+`)
var turnResetRe = regexp.MustCompile(`(?i)^((?:0?[1-9]|1[0-2])(?::[0-5]\d)?\s*(?:am|pm)|(?:[01]?\d|2[0-3]):[0-5]\d)` +
	`(?:\s*\(\s*([A-Za-z0-9_+\-/ ]{1,40}?)\s*\))?\s*[.!]?\s*$`)

// turnResetMaxAhead bounds a stated reset time: a clock time names its next
// occurrence, and no limit window lasts a week.
const turnResetMaxAhead = 7 * 24 * time.Hour

// ParseTurnRefusal reads the structured cause of a refusal out of a failure's
// own error details — the text Claude Code prints, "429 · [1308][Usage limit
// reached for 5 hour. Your limit will reset at 7am][request id]". Only the
// provider code and a reset time that parsed to a plausible instant survive;
// the message and the request id never do. A code outside the known three
// keeps its number and names no reason. A class token naming a limit stands in
// when the details carry no code.
func ParseTurnRefusal(details, class string, now time.Time) TurnRefusal {
	var refusal TurnRefusal
	details = strings.Join(strings.Fields(details), " ")
	if m := directUsageLimitRe.FindStringSubmatch(details); m != nil {
		return TurnRefusal{Reason: TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: parseTurnReset(m[1], now)}
	}
	if m := turnRefusalRe.FindStringSubmatch(details); m != nil {
		refusal.ProviderCode, _ = strconv.Atoi(m[1])
		refusal.Reason = providerRefusalReason(refusal.ProviderCode)
		if refusal.Reason == TurnRefusalUsageLimit {
			refusal.ResetAt = parseTurnReset(m[2], now)
		}
	}
	if refusal.Reason == "" {
		switch SanitizeTurnFailureClass(class) {
		case TurnRefusalRateLimit:
			refusal.Reason = TurnRefusalRateLimit
		case TurnRefusalUsageLimit:
			refusal.Reason, refusal.ResetAt = TurnRefusalUsageLimit, parseTurnReset(details, now)
		}
	}
	return refusal
}

// RefusalReason returns only known reasons, including for older facts that
// carried the provider code without a reason.
func (f TurnFailure) RefusalReason() string {
	if reason := providerRefusalReason(f.ProviderCode); reason != "" {
		return reason
	}
	return TurnRefusalReason(f.Reason, f.Class, f.Code)
}

// providerRefusalReason maps the documented structured code without requiring
// a provider message or request ID.
func providerRefusalReason(code int) string {
	switch code {
	case 1302:
		return TurnRefusalRateLimit
	case 1308:
		return TurnRefusalUsageLimit
	case 1311:
		return TurnRefusalModelUnavailable
	default:
		return ""
	}
}

// TurnRefusalReason validates a delivered refusal reason against the known
// set, falls back to a class token that names a limit, and names an
// unrecognized 429 for what it is.
func TurnRefusalReason(delivered, class string, status int) string {
	switch delivered {
	case TurnRefusalRateLimit, TurnRefusalUsageLimit, TurnRefusalModelUnavailable:
		return delivered
	}
	switch class = SanitizeTurnFailureClass(class); class {
	case TurnRefusalRateLimit, TurnRefusalUsageLimit:
		return class
	}
	if status == 429 {
		return TurnRefusalUnknown
	}
	return ""
}

// TurnResetValid reports whether a stated reset time is usable: strictly after
// the failure, and inside the longest limit window.
func TurnResetValid(reset, now time.Time) bool {
	return reset.After(now) && reset.Sub(now) <= turnResetMaxAhead
}

// parseTurnReset resolves the clock time the provider stated to an instant.
// Its zone is the one it named — which must resolve, or be this machine's own
// — and the result must be a plausible future; anything else is no reset time
// rather than a guessed one.
func parseTurnReset(message string, now time.Time) *time.Time {
	parts := turnResetClauseRe.Split(message, 3)
	if len(parts) != 2 {
		return nil
	}
	m := turnResetRe.FindStringSubmatch(parts[1])
	if m == nil {
		return nil
	}
	localName, _ := now.In(time.Local).Zone()
	loc := time.Local
	if zone := m[2]; zone != "" && !strings.EqualFold(zone, localName) {
		loaded, err := time.LoadLocation(zone)
		if err != nil {
			return nil
		}
		loc = loaded
	}
	clock := strings.ToLower(strings.ReplaceAll(m[1], " ", ""))
	local := now.In(loc)
	for _, layout := range []string{"3:04pm", "3pm", "15:04"} {
		t, err := time.Parse(layout, clock)
		if err != nil {
			continue
		}
		for day := 0; day <= 1; day++ {
			date := local.AddDate(0, 0, day)
			reset := time.Date(date.Year(), date.Month(), date.Day(), t.Hour(), t.Minute(), 0, 0, loc)
			if reset.Hour() != t.Hour() || reset.Minute() != t.Minute() || repeatedClock(reset) {
				return nil
			}
			if TurnResetValid(reset, now) {
				return &reset
			}
		}
	}
	return nil
}

// repeatedClock checks whether a neighboring zone offset gives another
// instant with the same wall time. Offset changes need not be one hour.
func repeatedClock(t time.Time) bool {
	start, end := t.ZoneBounds()
	_, offset := t.Zone()
	for _, adjacent := range []time.Time{start.Add(-time.Second), end} {
		_, other := adjacent.In(t.Location()).Zone()
		if other != offset {
			_, actual := t.Add(time.Duration(offset-other) * time.Second).Zone()
			if actual == other {
				return true
			}
		}
	}
	return false
}

// SameTurn reports whether a recorded failure and an incoming delivery
// describe the same turn failure, so a duplicate event never reruns the
// diagnostic or rewrites the record.
func (f *TurnFailure) SameTurn(in *TurnFailure) bool {
	if f == nil || in == nil {
		return false
	}
	return f.Source == in.Source && f.At.Equal(in.At)
}

// turnErrorContextRe parses a status code the provider stated explicitly
// ("status 429", "HTTP 503", "code: 529").
var turnErrorContextRe = regexp.MustCompile(`(?i)(?:^|[\s(])(?:status(?:\s*code)?|code|http|request rejected)[\s:=(]{0,3}(\d{3})(?:$|[\s),:;·]|\.(?:\s|$))`)

// turnErrorBareRe parses a rate-limit status named on its own. Only the two
// provider rate-limit codes match bare: other three-digit numbers are too
// likely to be fragments of ids or quoted log text.
var turnErrorBareRe = regexp.MustCompile(`(?:^|[\s(:=])(429|529)(?:$|[\s),:;·]|\.(?:\s|$))`)

// A request identifier can itself be numeric or contain a colon and a status-like suffix.
var turnRequestIDRe = regexp.MustCompile(`(?i)\brequest[-_ ]?id\s*[:=]\s*\S+`)

// TurnFailureClassDNS is the recognized Claude API DNS failure class.
const TurnFailureClassDNS = "enotfound"

// IsClaudeDNSFailure matches only the provider's complete DNS diagnosis on a
// caller-verified API error boundary, never quoted or partial error text.
func IsClaudeDNSFailure(details string) bool {
	return strings.TrimSpace(details) == "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"
}

// ParseTurnErrorStatus extracts a provider status code from a failure's own
// error details. It reads only explicit statements — a status/code/http
// prefix, or a bare provider rate-limit code — never free text, quoted error
// examples, or id fragments. 0 means nothing reliable.
func ParseTurnErrorStatus(details string) int {
	details = turnRequestIDRe.ReplaceAllString(details, " ")
	for _, re := range []*regexp.Regexp{turnErrorContextRe, turnErrorBareRe} {
		if m := re.FindStringSubmatch(details); m != nil {
			code, err := strconv.Atoi(m[1])
			if err == nil && code >= 400 && code < 600 {
				return code
			}
		}
	}
	return 0
}

// turnFailureClassRe accepts a provider error-class token: a lowercase word
// with optional digits and underscores, at most 64 characters. Free prose is
// dropped, never mangled into a token shape — the field would otherwise leak
// provider text.
var turnFailureClassRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// SanitizeTurnFailureClass keeps a provider-supplied error-class token when it
// is already a clean token shape; anything else — free text, ids, overlong
// values — is dropped. An empty result means no usable class.
func SanitizeTurnFailureClass(class string) string {
	clean := strings.ToLower(strings.TrimSpace(class))
	if !turnFailureClassRe.MatchString(clean) {
		return ""
	}
	return clean
}

// TurnFailureFreshWindow is how long after a recorded failure a later
// activity timestamp still counts as the same reading. The failing signal
// itself stamps Activity.LastActivityAt with the failure's time, so any
// strictly later hook moves past this window and the stale failure no longer
// claims the status.
const TurnFailureFreshWindow = 2 * time.Second
