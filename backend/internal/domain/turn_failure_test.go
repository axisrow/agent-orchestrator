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
