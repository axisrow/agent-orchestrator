// Package qa decides when a QA acceptance pass may run against a worker's
// approved pull-request head.
package qa

import (
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

// Mode selects who starts a QA pass once a PR head is approved.
type Mode string

// QA modes.
const (
	// ModeOff disables QA for the session.
	ModeOff Mode = "off"
	// ModeManual lets a person start the pass from the PR card.
	ModeManual Mode = "manual"
	// ModeAuto lets the daemon start one pass per approved head.
	ModeAuto Mode = "auto"
)

// Reasons a QA pass cannot start.
const (
	// QAReasonDisabled marks a session with QA off.
	QAReasonDisabled = "disabled"
	// QAReasonNotApproved marks a head without an AO approval of that commit.
	QAReasonNotApproved = "not_approved"
	// QAReasonRunExists marks a head whose QA pass is running or already has
	// a verdict.
	QAReasonRunExists = "run_exists"
)

// PRQAState is one PR's QA decision for a worker session.
type PRQAState struct {
	PRURL string `json:"prUrl"`
	// TargetSHA is the PR's current head commit.
	TargetSHA string `json:"targetSha"`
	// CanStart reports that the head is approved and holds no settled QA pass.
	CanStart bool `json:"canStart"`
	// AutoStart reports that the daemon itself starts the pass now.
	AutoStart bool `json:"autoStart"`
	// Reason says why a pass cannot start; empty when one can.
	Reason string `json:"reason"`
	// Run is the latest QA pass for TargetSHA, when one exists.
	Run *domain.QARun `json:"run,omitempty"`
	// StaleRun is the latest QA pass for an earlier commit of this PR. Its
	// verdict does not apply to TargetSHA.
	StaleRun *domain.QARun `json:"staleRun,omitempty"`
}

// Plan decides, per PR, whether a QA pass may start and what the PR card
// shows. A pass needs an actual AO approval of exactly the PR's current head:
// an approval or a QA result for an earlier commit never carries over.
func Plan(mode Mode, prs []domain.PullRequest, reviews []domain.ReviewRun, runs []domain.QARun) []PRQAState {
	planned := reviewcore.Plan(prs, reviews)
	states := make([]PRQAState, 0, len(planned))
	for _, pr := range planned {
		state := PRQAState{
			PRURL:     pr.PRURL,
			TargetSHA: pr.TargetSHA,
			Reason:    QAReasonNotApproved,
			Run:       latestQARun(runs, pr.PRURL, pr.TargetSHA, false),
			StaleRun:  latestQARun(runs, pr.PRURL, pr.TargetSHA, true),
		}
		switch {
		case mode == ModeOff:
			state.Reason = QAReasonDisabled
		case pr.Status != reviewcore.ReviewStateUpToDate:
		case holdsHead(state.Run):
			state.Reason = QAReasonRunExists
		default:
			state.CanStart, state.Reason = true, ""
		}
		state.AutoStart = mode == ModeAuto && state.CanStart
		states = append(states, state)
	}
	return states
}

// holdsHead reports whether a pass still holds its PR head: it is running or
// it reported a verdict. A failed or cancelled pass releases the head for
// another attempt.
func holdsHead(run *domain.QARun) bool {
	if run == nil {
		return false
	}
	switch run.Status {
	case domain.ReviewRunRunning, domain.ReviewRunComplete, domain.ReviewRunDelivered:
		return true
	}
	return false
}

// latestQARun picks the newest pass for one PR head, or for every other head
// of that PR when otherSHA is set.
func latestQARun(runs []domain.QARun, prURL, targetSHA string, otherSHA bool) *domain.QARun {
	var latest *domain.QARun
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA == "" || (run.TargetSHA != targetSHA) != otherSHA {
			continue
		}
		if latest == nil || run.CreatedAt.After(latest.CreatedAt) {
			copied := run
			latest = &copied
		}
	}
	return latest
}
