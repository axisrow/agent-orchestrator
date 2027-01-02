package domain

import (
	"encoding/hex"
	"strings"
	"time"
)

// IncomingPRDecisionWindow runs continuously from provider opening.
const IncomingPRDecisionWindow = 24 * time.Hour

// IncomingPRReport is the latest trusted triage evidence for one PR. The
// caller supplies the binding and disposition explicitly. Never infer a
// decision from free text, a worker's done claim or a passed check.
type IncomingPRReport struct {
	URL, HeadSHA              string
	State                     ReportState
	CreatedAt                 time.Time
	Reason, Owner, NextAction string
	Decision                  string // "hold" or "reject" on an explicit checkpoint
}

// IncomingPRStatus keeps observed resolution separate from the decision clock.
// A zero Deadline means the opening time is unknown. This read model grants
// no permission to review, dispatch or merge.
type IncomingPRStatus struct {
	State      PRState
	Age        time.Duration
	Deadline   time.Time
	Overdue    bool
	ResolvedAt time.Time
	Report     IncomingPRReport
}

// IncomingPRAt evaluates the observer snapshot at now. Only the original
// provider opening anchors the clock, even after a reopen or head change.
func (pr PullRequest) IncomingPRAt(now time.Time, report IncomingPRReport) IncomingPRStatus {
	s := IncomingPRStatus{State: PRStateOpen}
	switch {
	case pr.Merged:
		s.State, s.ResolvedAt = PRStateMerged, pr.MergedAtProvider
	case pr.Closed:
		s.State, s.ResolvedAt = PRStateClosed, pr.ClosedAtProvider
	case pr.Draft:
		s.State = PRStateDraft
	}

	opened := pr.CreatedAtProvider
	if opened.IsZero() || opened.After(now) {
		s.ResolvedAt = time.Time{}
		return s
	}
	s.Age = now.Sub(opened)
	if pr.Merged || pr.Closed {
		if s.ResolvedAt.Before(opened) || s.ResolvedAt.After(now) {
			s.ResolvedAt = time.Time{}
		}
	} else if report.appliesTo(pr, now) {
		s.Report = report
	}

	budget := TimeBudget{StartedAt: opened, Budget: IncomingPRDecisionWindow}
	if s.Report.State == ReportCheckpoint {
		budget.FinishedAt = s.Report.CreatedAt
	}
	clock := budget.At(now)
	s.Deadline = clock.Deadline
	s.Overdue = clock.Overdue && !pr.Merged && !pr.Closed
	return s
}

func (r IncomingPRReport) appliesTo(pr PullRequest, now time.Time) bool {
	if strings.TrimSpace(pr.URL) == "" || r.URL != pr.URL ||
		r.HeadSHA != pr.HeadSHA || (len(pr.HeadSHA) != 40 && len(pr.HeadSHA) != 64) ||
		r.CreatedAt.Before(pr.CreatedAtProvider) || r.CreatedAt.Before(pr.StateChangedAt) || r.CreatedAt.After(now) ||
		strings.TrimSpace(r.Reason) == "" || strings.TrimSpace(r.Owner) == "" || strings.TrimSpace(r.NextAction) == "" {
		return false
	}
	if _, err := hex.DecodeString(pr.HeadSHA); err != nil {
		return false
	}
	switch r.State {
	case ReportCheckpoint:
		return r.Decision == "hold" || r.Decision == "reject"
	case ReportWaiting, ReportNeedsInput, ReportBlocked:
		return r.Decision == ""
	default:
		return false
	}
}
