package contract

import "time"

// ActivityState is the latest observed state of an agent.
type ActivityState string

// ActivityState values reported by an agent runtime.
const (
	ActivityActive       ActivityState = "active"
	ActivityIdle         ActivityState = "idle"
	ActivityWaitingInput ActivityState = "waiting_input"
	ActivityBlocked      ActivityState = "blocked"
	ActivityExited       ActivityState = "exited"
)

// SessionStatus is the derived display status of a session.
type SessionStatus string

// SessionStatus values shown by AO clients.
const (
	StatusWorking          SessionStatus = "working"
	StatusPROpen           SessionStatus = "pr_open"
	StatusDraft            SessionStatus = "draft"
	StatusCIFailed         SessionStatus = "ci_failed"
	StatusReviewPending    SessionStatus = "review_pending"
	StatusChangesRequested SessionStatus = "changes_requested"
	// StatusCommented marks a pull request with an unresolved comment
	// thread from a review that did not formally request changes (e.g. a
	// GitHub COMMENTED review). It is distinct from StatusChangesRequested,
	// which is reserved for a formal provider decision.
	StatusCommented SessionStatus = "commented"
	StatusApproved  SessionStatus = "approved"
	StatusMergeable SessionStatus = "mergeable"
	// StatusMergeBlocked marks an open PR whose merge is gated: a required
	// review has not been submitted, or the provider itself reports the merge
	// as blocked. It exists so no surface paints such a PR with the ready tone
	// -- the provider reports `mergeable` (no conflicts) for these PRs too, so
	// mergeability alone must never read as "ready to merge" (issue #272).
	StatusMergeBlocked SessionStatus = "merge_blocked"
	StatusMerged       SessionStatus = "merged"
	StatusNeedsInput   SessionStatus = "needs_input"
	StatusExited       SessionStatus = "exited"
	StatusIdle         SessionStatus = "idle"
	// StatusWaitingCI marks a session whose worker ended its turn while a
	// watched exact-head check is still pending: neither active coding
	// activity nor unassigned idle. It is a waiting state, so it never
	// replaces actionable review facts — failing CI, a changes request, or
	// unresolved comments still show their own statuses.
	StatusWaitingCI  SessionStatus = "waiting_for_ci"
	StatusTerminated SessionStatus = "terminated"
	StatusNoSignal   SessionStatus = "no_signal"
	// StatusUnknownError marks a confirmed terminal-turn failure no classifier
	// recognized (fork issue #498): shown instead of a clean idle until a
	// later turn clears it.
	StatusUnknownError SessionStatus = "unknown_error"
)

// SessionFacts are the durable-agnostic facts used to derive session status.
type SessionFacts struct {
	Activity       ActivityState
	LastActivityAt time.Time
	HasSignal      bool
	SignalExpected bool
	IsTerminated   bool
	// TurnFailureAt is when the current turn's unclassified failure was
	// recorded, zero when there is none. Visible only while no later activity
	// signal has moved the session past it (fork issue #498).
	TurnFailureAt time.Time
}

// CIState is the aggregate CI state of a pull request.
type CIState string

// CIState values aggregate all checks for a pull request.
const (
	CIUnknown CIState = "unknown"
	CIPending CIState = "pending"
	CIPassing CIState = "passing"
	CIFailing CIState = "failing"
	// CINone is a terminal verdict from a successful provider fetch: the head
	// commit has no check runs and no status contexts, so nothing is loading.
	CINone CIState = "none"
)

// ReviewDecision is the aggregate human-review verdict on a pull request.
type ReviewDecision string

// ReviewDecision values aggregate human review state.
const (
	ReviewNone           ReviewDecision = "none"
	ReviewApproved       ReviewDecision = "approved"
	ReviewChangesRequest ReviewDecision = "changes_requested"
	ReviewRequired       ReviewDecision = "review_required"
)

// Mergeability is whether a pull request can currently be merged.
type Mergeability string

// Mergeability values describe the current pull-request merge state.
const (
	MergeUnknown     Mergeability = "unknown"
	MergeMergeable   Mergeability = "mergeable"
	MergeConflicting Mergeability = "conflicting"
	MergeBlocked     Mergeability = "blocked"
	MergeUnstable    Mergeability = "unstable"
)

// PRFacts are the pull-request facts used to derive session and stack status.
type PRFacts struct {
	URL            string
	Draft          bool
	Merged         bool
	Closed         bool
	CI             CIState
	Review         ReviewDecision
	Mergeability   Mergeability
	ReviewComments bool
	SourceBranch   string
	TargetBranch   string
	// ChangesRequestedAddressed reports the changes request was already
	// answered -- every review thread resolved, or a turn completed after the
	// review was submitted. The provider keeps decision changes_requested
	// until the reviewer re-reviews or dismisses, so the decision alone cannot
	// tell whether the user still owes this PR anything.
	ChangesRequestedAddressed bool
	// ReviewRunRunning reports that an AO review pass against this PR's
	// current head is still in flight. While it runs the merge gate is closed
	// (the PR card's prCanMerge never fires under it), so the session status
	// must not read as ready to merge either -- see issue #335.
	ReviewRunRunning bool
	// WatchingCI reports an active session watch on this PR's exact head.
	// While the head's checks are pending the session is waiting for CI, not
	// idle; actionable review facts still outrank the wait.
	WatchingCI bool
}

// StackPosition is the derived position of a pull request in its stack.
type StackPosition struct {
	Blocked       bool
	BottomOfStack bool
}

// DeriveStatus derives the display status from session and pull-request facts.
func DeriveStatus(
	session SessionFacts,
	prs []PRFacts,
	now time.Time,
	noSignalGrace time.Duration,
) SessionStatus {
	if session.IsTerminated {
		if len(openPRs(prs)) == 0 && anyMerged(prs) {
			return StatusMerged
		}
		return StatusTerminated
	}

	switch session.Activity {
	case ActivityActive:
		return StatusWorking
	case ActivityExited:
		return StatusExited
	case ActivityWaitingInput, ActivityBlocked:
		return StatusNeedsInput
	}

	if scmStatus := DeriveSCMStatus(prs); scmStatus != "" {
		return scmStatus
	}

	if silentPastGrace(session, now, noSignalGrace) {
		return StatusNoSignal
	}
	// A recorded unclassified failure stays visible until a later activity
	// signal moves past it (fork issue #498). The failing signal itself stamps
	// LastActivityAt with the failure's time, so the small window only absorbs
	// rounding; any verified later turn — or a fresh prompt — hides the stale
	// failure and the session reads idle again.
	if !session.TurnFailureAt.IsZero() &&
		!session.LastActivityAt.After(session.TurnFailureAt.Add(turnFailureFreshWindow)) {
		return StatusUnknownError
	}
	return StatusIdle
}

// turnFailureFreshWindow mirrors domain.TurnFailureFreshWindow: the contract
// keeps its own copy so neither package depends on the other.
const turnFailureFreshWindow = 2 * time.Second

// silentPastGrace reports whether a session that should be reporting hook
// activity has never reported and has been quiet longer than the grace period.
func silentPastGrace(session SessionFacts, now time.Time, noSignalGrace time.Duration) bool {
	return session.SignalExpected && !session.HasSignal &&
		now.Sub(session.LastActivityAt) > noSignalGrace
}

// DeriveSCMStatus derives stack-aware pull-request status independently of activity.
func DeriveSCMStatus(prs []PRFacts) SessionStatus {
	open := openPRs(prs)
	if len(open) > 0 {
		return aggregatePRStatus(open)
	}
	if anyMerged(prs) {
		return StatusMerged
	}
	return ""
}

// BuildStacks derives stack positions from open source and target branches.
func BuildStacks(prs []PRFacts) map[string]StackPosition {
	openSources := make(map[string]bool, len(prs))
	for _, pr := range prs {
		if !pr.Merged && !pr.Closed && pr.SourceBranch != "" {
			openSources[pr.SourceBranch] = true
		}
	}

	positions := make(map[string]StackPosition, len(prs))
	for _, pr := range prs {
		blocked := pr.TargetBranch != "" && openSources[pr.TargetBranch]
		positions[pr.URL] = StackPosition{
			Blocked:       blocked,
			BottomOfStack: !blocked,
		}
	}
	return positions
}

func openPRs(prs []PRFacts) []PRFacts {
	open := make([]PRFacts, 0, len(prs))
	for _, pr := range prs {
		if !pr.Merged && !pr.Closed {
			open = append(open, pr)
		}
	}
	return open
}

func anyMerged(prs []PRFacts) bool {
	for _, pr := range prs {
		if pr.Merged {
			return true
		}
	}
	return false
}

func aggregatePRStatus(open []PRFacts) SessionStatus {
	stacks := BuildStacks(open)
	candidates := make([]SessionStatus, 0, len(open))
	for _, pr := range open {
		status := prPipelineStatus(pr)
		if stacks[pr.URL].Blocked && !isActionableChildSignal(status) {
			continue
		}
		candidates = append(candidates, status)
	}
	if len(candidates) == 0 {
		for _, pr := range open {
			candidates = append(candidates, prPipelineStatus(pr))
		}
	}

	worst := candidates[0]
	for _, status := range candidates[1:] {
		if statusSeverity(status) < statusSeverity(worst) {
			worst = status
		}
	}
	return worst
}

func isActionableChildSignal(status SessionStatus) bool {
	switch status {
	case StatusCIFailed, StatusDraft, StatusChangesRequested, StatusCommented:
		return true
	default:
		return false
	}
}

func statusSeverity(status SessionStatus) int {
	switch status {
	case StatusCIFailed:
		return 0
	case StatusChangesRequested:
		return 1
	case StatusCommented:
		return 2
	case StatusDraft:
		return 3
	case StatusReviewPending, StatusMergeBlocked:
		return 4
	case StatusPROpen:
		return 5
	case StatusApproved:
		return 6
	case StatusMergeable:
		return 7
	case StatusWaitingCI:
		return 8
	default:
		return 9
	}
}

// prCIWaitUnblocked reports that the pipeline would show a neutral phrase for
// this PR, so the wait can speak instead. Merge conflicts need a fix, not a
// wait; everything else a person owes feedback through keeps its own phrase
// unless the draft reading already folded it away.
func prCIWaitUnblocked(pr PRFacts) bool {
	if pr.Mergeability == MergeConflicting {
		return false
	}
	if pr.Draft {
		return true
	}
	return pr.Review != ReviewChangesRequest && pr.Review != ReviewRequired &&
		!pr.ReviewComments && !pr.ReviewRunRunning
}

func prPipelineStatus(pr PRFacts) SessionStatus {
	switch {
	case pr.CI == CIFailing:
		return StatusCIFailed
	// A watched head whose checks are still pending is a waiting state, not a
	// verdict: it reads as "waiting for CI" instead of the neutral pipeline
	// statuses (draft, open, ready) that hide the wait. It yields to every
	// explicit fact phrase the pipeline would otherwise show -- failing checks,
	// a standing changes request, unresolved comments, a required review, a
	// running AO review pass, merge conflicts -- except inside the draft
	// reading, which already folds those provider facts into one phrase; there
	// the pending checks are the live fact on top of it.
	case pr.CI == CIPending && pr.WatchingCI && prCIWaitUnblocked(pr):
		return StatusWaitingCI
	case pr.Draft:
		return StatusDraft
	// Reserve StatusChangesRequested for the provider's own formal decision.
	// An unresolved comment thread (pr.ReviewComments) from a COMMENTED review
	// is real feedback, but it is not a blocking review, so it gets its own
	// status instead of being reported under the same one -- see issue #5765.
	// A changes request the worker already answered (every thread resolved, or
	// a turn completed after the review) still gates the merge -- the reviewer
	// has not re-reviewed or dismissed -- but it owes the user no red tone, so
	// it reads as the gate it is (#288), never as a fresh call to action and
	// never as ready.
	case pr.Review == ReviewChangesRequest && pr.ChangesRequestedAddressed:
		return StatusMergeBlocked
	case pr.Review == ReviewChangesRequest:
		return StatusChangesRequested
	case pr.ReviewComments:
		return StatusCommented
	// Merge gates come before bare mergeability: the provider reports
	// `mergeable` (no conflicts) even while branch protection still holds the
	// PR for a required review, so reading `mergeable` first painted gated PRs
	// ready -- see issue #272. An AO review pass still running against the
	// current head holds the gate the same way: the card refuses to merge
	// under it, so the status must never read ready either (#335).
	case pr.ReviewRunRunning:
		return StatusMergeBlocked
	case pr.Review == ReviewRequired:
		return StatusMergeBlocked
	case prMergeGateOpen(pr) && pr.Review == ReviewApproved:
		return StatusApproved
	case prMergeGateOpen(pr):
		return StatusMergeable
	case pr.Mergeability == MergeBlocked || pr.Mergeability == MergeUnstable:
		return StatusMergeBlocked
	default:
		return StatusPROpen
	}
}

// prMergeGateOpen reports whether the stored facts pass the same gate the PR
// card's Merge button uses (the renderer's prCanMerge): the provider reports
// the PR mergeable with its checks green -- or confirms the head has no
// checks at all -- and no review decision stands against it. The session
// status reuses this single rule instead of a parallel classifier, so the
// Ready-to-merge zone and the card can never disagree about one PR (#335).
// CI unknown means the checks are still being read, which the card also
// refuses to merge on; the facts must settle to passing or none first.
func prMergeGateOpen(pr PRFacts) bool {
	return pr.Mergeability == MergeMergeable &&
		(pr.CI == CIPassing || pr.CI == CINone) &&
		(pr.Review == ReviewNone || pr.Review == ReviewApproved || pr.Review == "")
}
