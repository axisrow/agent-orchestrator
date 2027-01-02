package domain

import (
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// PRSubscriptionEvent names a PR change a watch can wait for.
type PRSubscriptionEvent string

// PR events a watch can fire with. PREventSuperseded is reported, never
// requested: it says the watched commit is no longer the PR's head, so the
// watch can never conclude about it.
const (
	PREventCIPassed      PRSubscriptionEvent = "ci_passed"
	PREventCIFailed      PRSubscriptionEvent = "ci_failed"
	PREventCIFinished    PRSubscriptionEvent = "ci_finished"
	PREventReviewDecided PRSubscriptionEvent = "review_decided"
	PREventSuperseded    PRSubscriptionEvent = "superseded"
)

// PRSubscriptionStatus is where a watch is between creation and delivery.
type PRSubscriptionStatus string

// Watch statuses. A fired or canceled watch is closed and never evaluated
// again.
const (
	PRSubscriptionActive   PRSubscriptionStatus = "active"
	PRSubscriptionFired    PRSubscriptionStatus = "fired"
	PRSubscriptionCanceled PRSubscriptionStatus = "canceled"
)

// Watch grace periods and limits.
const (
	// PRSubscriptionNoChecksGrace is how long a watch waits on a head the
	// provider confirms has no checks before concluding "no checks ran".
	// A freshly pushed head can report no checks for a moment before they
	// register, so an immediate conclusion would be a false one.
	PRSubscriptionNoChecksGrace = 2 * time.Minute
	// MaxActivePRSubscriptions caps the watches one session may hold.
	MaxActivePRSubscriptions = 25
	// MaxPRSubscriptionNoteChars bounds the caller's note.
	MaxPRSubscriptionNoteChars = 1000
)

// Errors returned when a watch cannot be stored.
var (
	ErrInvalidPRSubscription      = errors.New("invalid PR subscription")
	ErrPRSubscriptionLimitReached = errors.New("too many active PR subscriptions")
)

// AllPRSubscriptionEvents returns every event a caller may request.
func AllPRSubscriptionEvents() []PRSubscriptionEvent {
	return []PRSubscriptionEvent{
		PREventCIPassed,
		PREventCIFailed,
		PREventCIFinished,
		PREventReviewDecided,
	}
}

// ValidPRSubscriptionEvent reports whether a caller may request e.
func ValidPRSubscriptionEvent(e PRSubscriptionEvent) bool {
	switch e {
	case PREventCIPassed, PREventCIFailed, PREventCIFinished, PREventReviewDecided:
		return true
	}
	return false
}

// NormalizePRSubscriptionEvents cleans and deduplicates events, refusing an
// empty or unknown one.
func NormalizePRSubscriptionEvents(events []PRSubscriptionEvent) ([]PRSubscriptionEvent, error) {
	if len(events) == 0 {
		return nil, ErrInvalidPRSubscription
	}
	seen := make(map[PRSubscriptionEvent]bool, len(events))
	out := make([]PRSubscriptionEvent, 0, len(events))
	for _, raw := range events {
		e := PRSubscriptionEvent(strings.ToLower(strings.TrimSpace(string(raw))))
		if !ValidPRSubscriptionEvent(e) {
			return nil, ErrInvalidPRSubscription
		}
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	// Review watches have a stricter ownership and current-head contract.
	// Keep them separate from legacy CI watches and their status projection.
	if len(out) > 1 && seen[PREventReviewDecided] {
		return nil, ErrInvalidPRSubscription
	}
	if len(out) == 0 {
		return nil, ErrInvalidPRSubscription
	}
	return out, nil
}

// PRSubscriptionBaseline is the watch's durable evaluation bookkeeping: facts
// it must remember across polls. Today that is only the no-checks grace timer.
type PRSubscriptionBaseline struct {
	NoChecksHead string    `json:"noChecksHead,omitempty"`
	NoChecksAt   time.Time `json:"noChecksAt,omitzero"`
}

// PRSubscription is a session's one-shot watch on a pull request at one exact
// head commit. The watch fires the first subscribed event the PR reaches and
// is then closed; it never concludes about a head it was not watching.
type PRSubscription struct {
	ID           string
	SessionID    SessionID
	PRURL        string
	PRNumber     int
	Events       []PRSubscriptionEvent
	Note         string
	HeadSHA      string
	Baseline     PRSubscriptionBaseline
	Status       PRSubscriptionStatus
	FiredEvent   PRSubscriptionEvent
	FiredSummary string
	CreatedAt    time.Time
	ClosedAt     time.Time
}

// WantsEvent reports whether the watch asked for e.
func (s PRSubscription) WantsEvent(e PRSubscriptionEvent) bool {
	return slices.Contains(s.Events, e)
}

// Validate checks the watch's required fields and that ClosedAt matches its
// status.
func (s PRSubscription) Validate() error {
	if strings.TrimSpace(s.ID) == "" || s.SessionID == "" || strings.TrimSpace(s.PRURL) == "" {
		return ErrInvalidPRSubscription
	}
	if _, err := NormalizePRSubscriptionEvents(s.Events); err != nil {
		return err
	}
	if utf8.RuneCountInString(s.Note) > MaxPRSubscriptionNoteChars {
		return ErrInvalidPRSubscription
	}
	switch s.Status {
	case PRSubscriptionActive:
		if !s.ClosedAt.IsZero() {
			return ErrInvalidPRSubscription
		}
	case PRSubscriptionFired, PRSubscriptionCanceled:
		if s.ClosedAt.IsZero() {
			return ErrInvalidPRSubscription
		}
	default:
		return ErrInvalidPRSubscription
	}
	return nil
}
