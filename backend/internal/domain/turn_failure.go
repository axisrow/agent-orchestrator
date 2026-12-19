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

// TurnFailure is the sanitized record of a terminal turn that ended on an
// error no known-class classifier recognized. It carries the fact of the
// failure (At, Source) separately from its cause classification: Class holds
// only a validated provider class token, Code only a reliably parsed HTTP
// status. Raw provider messages, prompts, request ids and log excerpts never
// reach this record.
type TurnFailure struct {
	At time.Time `json:"at"`
	// Source is the evidence origin: hook or transcript.
	Source string `json:"source"`
	// Class is the sanitized provider error-class token (e.g. api_error) when
	// the delivery named one, empty when the event arrived cause-less.
	Class string `json:"class,omitempty"`
	// Code is a reliably parsed provider status code, 0 when none.
	Code int `json:"code,omitempty"`
	// Status is the diagnostic outcome: identified, unknown, or unverified.
	Status string `json:"status"`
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
var turnErrorContextRe = regexp.MustCompile(`(?i)(?:status(?:\s*code)?|code|http)\D{0,3}(\d{3})`)

// turnErrorBareRe parses a rate-limit status named on its own. Only the two
// provider rate-limit codes match bare: other three-digit numbers are too
// likely to be fragments of ids or quoted log text.
var turnErrorBareRe = regexp.MustCompile(`\b(429|529)\b`)

// ParseTurnErrorStatus extracts a provider status code from a failure's own
// error details. It reads only explicit statements — a status/code/http
// prefix, or a bare provider rate-limit code — never free text, quoted error
// examples, or id fragments. 0 means nothing reliable.
func ParseTurnErrorStatus(details string) int {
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
