package domain

import (
	"strings"
	"testing"
	"time"
)

func TestParseTurnErrorStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		details string
		want    int
	}{
		// A 429 variant no known-class list covered: stated explicitly.
		{"stated status", "upstream rejected the request: status 429", 429},
		{"status code phrasing", "Status Code: 503 from provider", 503},
		{"http prefix", "HTTP 502 while calling the model", 502},
		{"code prefix", "code=529 overloaded", 529},
		{"bare rate-limit code", "request failed with 429", 429},
		// An unknown non-429 failure with no reliable statement.
		{"unknown model", "model not found: acme-large", 0},
		{"expired login", "login has expired, sign in again", 0},
		{"empty", "", 0},
		// Id fragments and quoted examples are not status codes.
		{"unbracketed ID", "API Error: Request rejected (500) · request-id: masked-429-id", 500},
		{"numeric ID", "API Error: Request rejected (500) · request-id: 429", 500},
		{"colon ID", "API Error: Request rejected (500) · request-id: masked:429", 500},
		{"ID alone", "request-id: masked:429", 0},
		{"ID only numeric", "request-id: 429", 0},
		{"429 before ID", "API Error: Request rejected (429) · request-id: 500", 429},
		{"ID with code fragment", "request-id: masked-code-429-id", 0},
		{"ID with numeric suffix", "request-id: masked-429", 0},
		{"ID before real status", "masked-429-id HTTP 529", 529},
		{"real status before ID", "API Error: Request rejected (429) · request-id: masked-529-id", 429},
		{"id fragment", "request req_50291 failed", 0},
		{"plain words", "the provider returned an error without a code", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ParseTurnErrorStatus(tc.details); got != tc.want {
				t.Fatalf("ParseTurnErrorStatus(%q) = %d, want %d", tc.details, got, tc.want)
			}
		})
	}
}

func TestSanitizeTurnFailureClass(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"api_error", "api_error"},
		{" Rate_Limit ", "rate_limit"},
		{"invalid_model", "invalid_model"},
		// Free text, ids, and overlong values are dropped, not carried.
		{"upstream said: oops", ""},
		{"req 0x91af!", ""},
		{"429_error", ""}, // must start with a letter
		{strings.Repeat("x", 300), ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := SanitizeTurnFailureClass(tc.in); got != tc.want {
			t.Fatalf("SanitizeTurnFailureClass(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTurnFailureSameTurn(t *testing.T) {
	t.Parallel()
	at := time.Unix(1000, 0).UTC()
	f := &TurnFailure{At: at, Source: TurnFailureSourceHook}
	if !f.SameTurn(&TurnFailure{At: at, Source: TurnFailureSourceHook, Status: TurnDiagIdentified}) {
		t.Fatal("same source and time must be the same turn regardless of diagnostic outcome")
	}
	if f.SameTurn(&TurnFailure{At: at.Add(time.Second), Source: TurnFailureSourceHook}) {
		t.Fatal("a different time is a different turn")
	}
	if f.SameTurn(&TurnFailure{At: at, Source: TurnFailureSourceTranscript}) {
		t.Fatal("a different source is a different fact")
	}
	var nilFailure *TurnFailure
	if nilFailure.SameTurn(f) || f.SameTurn(nil) {
		t.Fatal("nil facts are never the same turn")
	}
}

// The masked samples of fork issue #496, offline: the provider code names the
// reason, and only an explicit, resolvable reset time survives as an instant.
func TestParseTurnRefusal(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	zero := time.Time{}
	cases := []struct {
		name       string
		details    string
		class      string
		wantReason string
		wantCode   int
		wantReset  time.Time
	}{
		{"request rate limit states no reset",
			"API Error: Request rejected (429) · [1302][Rate limit reached for requests][req_91af]",
			"api_error", TurnRefusalRateLimit, 1302, zero},
		{"direct HTTP usage window",
			"HTTP 429 / [1308] Usage limit reached for 5 hour. Your limit will reset at 7am (UTC)[req_91af]",
			"api_error", TurnRefusalUsageLimit, 1308, now.Add(2 * time.Hour)},
		{"direct HTTP unsupported offset is not local time",
			"HTTP 429 / [1308] Usage limit reached. Your limit will reset at 7am (UTC+05:30)",
			"api_error", TurnRefusalUsageLimit, 1308, zero},
		{"prefixed direct HTTP usage window",
			"API Error: HTTP 429 / [1308] Usage limit reached. Your limit will reset at 7am (UTC)",
			"api_error", TurnRefusalUsageLimit, 1308, now.Add(2 * time.Hour)},
		{"quoted prefixed HTTP example", "Example: API Error: HTTP 429 / [1308] Usage limit reached", "api_error", "", 0, zero},
		{"quoted HTTP example", "Example: HTTP 429 / [1308] Usage limit reached", "api_error", "", 0, zero},
		{"usage window states its reset",
			"API Error: Request rejected (429) · [1308][Usage limit reached for 5 hour. Your limit will reset at 7am (UTC)][req_91af]",
			"api_error", TurnRefusalUsageLimit, 1308, now.Add(2 * time.Hour)},
		{"complete 24-hour reset with punctuation",
			"[1308][Your limit will reset at 07:00 (UTC).]", "api_error", TurnRefusalUsageLimit, 1308, now.Add(2 * time.Hour)},
		{"model not on plan offers no reset",
			"API Error: Request rejected (429) · [1311][Your current subscription plan does not yet include access to model-x][req_91af]",
			"api_error", TurnRefusalModelUnavailable, 1311, zero},
		{"unrecognized 429",
			"API Error: Request rejected (429)", "api_error", "", 0, zero},
		{"unseen provider code keeps its number",
			"[1301][Something else][req_91af]", "api_error", "", 1301, zero},
		{"a screen-wrapped banner parses the same",
			"[1302][Rate limit reached for\n  requests][req_91af]", "api_error", TurnRefusalRateLimit, 1302, zero},
		{"class names the limit when no code does",
			"429 usage limit", "usage_limit", TurnRefusalUsageLimit, 0, zero},
		{"an unrelated class names nothing",
			"model not found", "invalid_model", "", 0, zero},
		{"reset already past rolls to tomorrow",
			"[1308][Usage limit reached. Your limit will reset at 3am (UTC)]", "api_error", TurnRefusalUsageLimit, 1308, now.Add(22 * time.Hour)},
		{"unresolvable zone is no reset",
			"[1308][Usage limit reached. Your limit will reset at 7am (Mars/Olympus)]", "api_error", TurnRefusalUsageLimit, 1308, zero},
		{"no clock time is no reset",
			"[1308][Usage limit reached. Your limit will reset at the next billing cycle]", "api_error", TurnRefusalUsageLimit, 1308, zero},
		{"a bare count is no reset",
			"[1308][Usage limit reached. Your limit will reset at 5 hours]", "api_error", TurnRefusalUsageLimit, 1308, zero},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ParseTurnRefusal(tc.details, tc.class, now)
			if got.Reason != tc.wantReason || got.ProviderCode != tc.wantCode {
				t.Fatalf("ParseTurnRefusal(%q) = %s/%d, want %s/%d", tc.details, got.Reason, got.ProviderCode, tc.wantReason, tc.wantCode)
			}
			var reset time.Time
			if got.ResetAt != nil {
				reset = *got.ResetAt
			}
			if !reset.Equal(tc.wantReset) {
				t.Fatalf("ParseTurnRefusal(%q) reset = %v, want %v", tc.details, reset, tc.wantReset)
			}
		})
	}
}

func TestTurnRefusalRejectsPartialReset(t *testing.T) {
	now := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	for _, clock := range []string{
		"07:000 (UTC)", "07:00 (UTC+03:00)", "07:00 (UTC", "07:00 UTC+03:00",
		"07:00:15", "7amish", "07:00 or 09:00", "00am (UTC)", "07:00 (UTC) (GMT)", "07:00 or reset at 08:00 (UTC)",
	} {
		got := ParseTurnRefusal("[1308][Usage limit reached. Your limit will reset at "+clock+"]", "api_error", now)
		if got.Reason != TurnRefusalUsageLimit || got.ProviderCode != 1308 || got.ResetAt != nil {
			t.Errorf("%q: expected usage limit without reset, got %+v", clock, got)
		}
	}
}

func TestTurnRefusalResetDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		month   time.Month
		day     int
		clock   string
		wantUTC string
	}{
		{time.March, 8, "02:30", ""},
		{time.March, 8, "03:30", "07:30"},
		{time.November, 1, "01:30", ""},
		{time.November, 1, "02:30", "07:30"},
	} {
		now := time.Date(2026, tc.month, tc.day, 0, 0, 0, 0, loc)
		got := ParseTurnRefusal("[1308][Usage limit reached. Reset at "+tc.clock+" (America/New_York)]", "api_error", now)
		if got.Reason != TurnRefusalUsageLimit || (got.ResetAt == nil) != (tc.wantUTC == "") || (got.ResetAt != nil && got.ResetAt.UTC().Format("15:04") != tc.wantUTC) {
			t.Errorf("%s %s: unexpected refusal %+v", tc.month, tc.clock, got)
		}
	}
}

func TestTurnRefusalReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		delivered, class string
		status           int
		want             string
	}{
		{TurnRefusalUsageLimit, "api_error", 429, TurnRefusalUsageLimit},
		{TurnRefusalUsageLimit, "", 0, TurnRefusalUsageLimit},
		{"", "usage_limit", 0, TurnRefusalUsageLimit},
		{"", "api_error", 429, TurnRefusalUnknown},
		// A caller's own prose is never repeated back as a reason.
		{"prose from a caller", "prose too", 429, TurnRefusalUnknown},
		{"", "", 503, ""},
		{TurnRefusalRateLimit, "", 503, TurnRefusalRateLimit},
	}
	for _, tc := range cases {
		if got := TurnRefusalReason(tc.delivered, tc.class, tc.status); got != tc.want {
			t.Fatalf("TurnRefusalReason(%q, %q, %d) = %q, want %q", tc.delivered, tc.class, tc.status, got, tc.want)
		}
	}
}
