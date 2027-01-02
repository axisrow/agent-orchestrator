// Package qa decides when a QA acceptance pass may run against a worker's
// eligible pull-request head independently of code review and CI.
package qa

import (
	"encoding/hex"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

// Mode selects who starts a QA pass once a PR head is eligible. Any value
// other than ModeManual and ModeAuto, including the empty one, keeps QA off.
type Mode string

// QA modes.
const (
	// ModeOff disables QA for the session.
	ModeOff Mode = "off"
	// ModeManual lets a person start the pass from the PR card.
	ModeManual Mode = "manual"
	// ModeAuto lets the daemon start one pass per eligible head.
	ModeAuto Mode = "auto"
)

// Reasons a QA pass cannot start.
const (
	// QAReasonDisabled marks a session with QA off.
	QAReasonDisabled = "disabled"
	// QAReasonNotApproved is retained for compatibility with older clients.
	// The independent QA planner no longer emits it.
	QAReasonNotApproved = "not_approved"
	// QAReasonIneligible marks a PR without verified start eligibility.
	QAReasonIneligible = "ineligible"
	// QAReasonRunExists marks a head whose QA pass is running or has already
	// judged the commit.
	QAReasonRunExists = "run_exists"
)

// PRQAState is one PR's QA decision for a worker session.
type PRQAState struct {
	PRURL string `json:"prUrl"`
	// TargetSHA is the PR's current head commit.
	TargetSHA string `json:"targetSha"`
	// CanStart reports that a person may start a pass now: the head is
	// eligible and its latest pass is neither running nor a verdict.
	CanStart bool `json:"canStart"`
	// AutoStart reports that the daemon starts the pass now. It starts at most
	// one pass per head, so a pass that judged nothing is repeated by hand.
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
// shows. QA runs independently of code review and CI on an eligible exact
// current PR head; a QA result never supplies review approval or merge rights.
func Plan(mode Mode, prs []domain.PullRequest, reviews []domain.ReviewRun, runs []domain.QARun) []PRQAState {
	planned := reviewcore.Plan(prs, reviews)
	// Reuse the review planner's lifecycle/conflict refusal, but do not
	// use its verdict or running state as a QA prerequisite. A duplicated
	// observed PR identity is ambiguous, including different heads of one URL.
	heads := make(map[string]bool, len(prs))
	for _, pr := range prs {
		if _, duplicate := heads[pr.URL]; duplicate {
			heads[pr.URL] = false
			continue
		}
		heads[pr.URL] = knownHead(pr)
	}
	states := make([]PRQAState, 0, len(planned))
	for _, pr := range planned {
		state := PRQAState{
			PRURL:     pr.PRURL,
			TargetSHA: pr.TargetSHA,
			Reason:    QAReasonIneligible,
			Run:       latestQARun(runs, pr.PRURL, pr.TargetSHA, false),
			StaleRun:  latestQARun(runs, pr.PRURL, pr.TargetSHA, true),
		}
		eligible := pr.Status != reviewcore.ReviewStateIneligible && heads[pr.PRURL]
		aliasActive := activeHeadAlias(runs, pr.PRURL, pr.TargetSHA)
		switch {
		case mode != ModeManual && mode != ModeAuto:
			state.Reason = QAReasonDisabled
		case !eligible:
		case holdsHead(state.Run) || aliasActive:
			state.Reason = QAReasonRunExists
		default:
			state.CanStart, state.Reason = true, ""
		}
		state.AutoStart = mode == ModeAuto && eligible && state.Run == nil && !aliasActive
		states = append(states, state)
	}
	return states
}

// knownHead requires observed identity, a full immutable commit and a known
// non-conflicting mergeability state. Reject noncanonical case aliases so a
// persisted SHA cannot be mistaken for distinct work by exact-string keys.
// Blocked or unstable may be caused by pending review or failing CI; neither
// is an approval or a reason to serialize
// independent QA. Unknown mergeability is not evidence that conflicts are absent.
// The service remains responsible for verifying ownership and checkout identity.
func knownHead(pr domain.PullRequest) bool {
	if pr.Number <= 0 || pr.URL == "" || strings.TrimSpace(pr.URL) != pr.URL || !ValidImmutableHead(pr.HeadSHA) {
		return false
	}
	switch pr.Mergeability {
	case domain.MergeMergeable, domain.MergeBlocked, domain.MergeUnstable:
		return true
	default:
		return false
	}
}

// ValidImmutableHead checks the canonical raw Git object ID used by QA
// launch and stale-retirement decisions. It does not establish PR eligibility,
// checkout availability, ownership or provider freshness.
func ValidImmutableHead(sha string) bool {
	if (len(sha) != 40 && len(sha) != 64) || strings.ToLower(sha) != sha {
		return false
	}
	decoded, err := hex.DecodeString(sha)
	if err != nil {
		return false
	}
	for _, b := range decoded {
		if b != 0 {
			return true
		}
	}
	return false
}

// activeHeadAlias fences legacy active records for the same Git object that
// were stored with noncanonical case. They are never current verdict evidence:
// terminal legacy receipts stay stale, while a running alias blocks duplication.
func activeHeadAlias(runs []domain.QARun, prURL, targetSHA string) bool {
	for _, run := range runs {
		if run.Status == domain.ReviewRunRunning && run.PRURL == prURL &&
			run.TargetSHA != targetSHA && strings.EqualFold(run.TargetSHA, targetSHA) {
			return true
		}
	}
	return false
}

// holdsHead reports whether a pass still holds its PR head: it is running or
// it judged the commit. A pass that judged nothing releases the head for
// another attempt by hand.
func holdsHead(run *domain.QARun) bool {
	return run != nil && (run.Status == domain.ReviewRunRunning || run.Verdict.JudgesCommit())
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
