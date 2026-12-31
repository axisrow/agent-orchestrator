package contract_test

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

var statusNow = time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

func session(activity contract.ActivityState) contract.SessionFacts {
	return contract.SessionFacts{
		Activity:       activity,
		LastActivityAt: statusNow,
		HasSignal:      true,
	}
}

func TestDeriveStatusPrecedence(t *testing.T) {
	tests := []struct {
		name    string
		session contract.SessionFacts
		prs     []contract.PRFacts
		want    contract.SessionStatus
	}{
		{"terminated", contract.SessionFacts{IsTerminated: true}, nil, contract.StatusTerminated},
		{"terminated merged", contract.SessionFacts{IsTerminated: true}, []contract.PRFacts{{Merged: true}}, contract.StatusMerged},
		{"terminated closed only", contract.SessionFacts{IsTerminated: true}, []contract.PRFacts{{Closed: true}}, contract.StatusTerminated},
		{"terminated merged with open pr", contract.SessionFacts{IsTerminated: true}, []contract.PRFacts{{Merged: true}, {Merged: false}}, contract.StatusTerminated},
		{"terminated all merged", contract.SessionFacts{IsTerminated: true}, []contract.PRFacts{{Merged: true}, {Merged: true}}, contract.StatusMerged},
		{"active before PR", session(contract.ActivityActive), []contract.PRFacts{{CI: contract.CIFailing}}, contract.StatusWorking},
		{"exited before PR", session(contract.ActivityExited), []contract.PRFacts{{Mergeability: contract.MergeMergeable}}, contract.StatusExited},
		{"waiting before PR", session(contract.ActivityWaitingInput), []contract.PRFacts{{CI: contract.CIFailing}}, contract.StatusNeedsInput},
		{"blocked before PR", session(contract.ActivityBlocked), []contract.PRFacts{{CI: contract.CIFailing}}, contract.StatusNeedsInput},
		{"PR before idle", session(contract.ActivityIdle), []contract.PRFacts{{CI: contract.CIFailing}}, contract.StatusCIFailed},
		{"idle", session(contract.ActivityIdle), nil, contract.StatusIdle},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := contract.DeriveStatus(tt.session, tt.prs, statusNow, 90*time.Second)
			if got != tt.want {
				t.Fatalf("DeriveStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeriveStatusNoSignalRules(t *testing.T) {
	const grace = 90 * time.Second
	silent := contract.SessionFacts{
		Activity:       contract.ActivityIdle,
		LastActivityAt: statusNow.Add(-2 * grace),
	}

	tests := []struct {
		name           string
		session        contract.SessionFacts
		signalExpected bool
		now            time.Time
		want           contract.SessionStatus
	}{
		{"past grace", silent, true, statusNow, contract.StatusNoSignal},
		{"signal not expected", silent, false, statusNow, contract.StatusIdle},
		{"signal received", withSignal(silent), true, statusNow, contract.StatusIdle},
		{"at boundary", silent, true, silent.LastActivityAt.Add(grace), contract.StatusIdle},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			facts := tt.session
			facts.SignalExpected = tt.signalExpected
			got := contract.DeriveStatus(facts, nil, tt.now, grace)
			if got != tt.want {
				t.Fatalf("DeriveStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

// An unclassified terminal failure (fork issue #498) replaces a clean idle
// until a later activity signal moves past it — never over needs_input or an
// open PR's status.
func TestDeriveStatusUnknownErrorRules(t *testing.T) {
	failedAt := statusNow.Add(-30 * time.Second)
	idleWithFailure := contract.SessionFacts{
		Activity:       contract.ActivityIdle,
		LastActivityAt: failedAt,
		HasSignal:      true,
		TurnFailureAt:  failedAt,
	}

	tests := []struct {
		name    string
		session contract.SessionFacts
		prs     []contract.PRFacts
		want    contract.SessionStatus
	}{
		{"fresh failure", idleWithFailure, nil, contract.StatusUnknownError},
		{"later turn cleared it", func() contract.SessionFacts {
			f := idleWithFailure
			f.LastActivityAt = failedAt.Add(time.Minute)
			return f
		}(), nil, contract.StatusIdle},
		{"later working turn", func() contract.SessionFacts {
			f := idleWithFailure
			f.Activity = contract.ActivityActive
			f.LastActivityAt = failedAt.Add(time.Minute)
			return f
		}(), nil, contract.StatusWorking},
		{"known limit pauses on the user", func() contract.SessionFacts {
			f := idleWithFailure
			f.Activity = contract.ActivityWaitingInput
			return f
		}(), nil, contract.StatusNeedsInput},
		{"open PR keeps its own status", idleWithFailure, []contract.PRFacts{{CI: contract.CIFailing}}, contract.StatusCIFailed},
		{"exited hides the stale failure", func() contract.SessionFacts {
			f := idleWithFailure
			f.Activity = contract.ActivityExited
			return f
		}(), nil, contract.StatusExited},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contract.DeriveStatus(tt.session, tt.prs, statusNow, 90*time.Second); got != tt.want {
				t.Fatalf("DeriveStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeriveSCMStatusPipelineAndWorstWins(t *testing.T) {
	tests := []struct {
		name string
		prs  []contract.PRFacts
		want contract.SessionStatus
	}{
		{"closed ignored", []contract.PRFacts{{Closed: true}}, ""},
		{"merged", []contract.PRFacts{{Merged: true}}, contract.StatusMerged},
		{"open", []contract.PRFacts{{}}, contract.StatusPROpen},
		// A required review gates the merge even when the provider reports
		// mergeable (no conflicts): gated facts must never read as ready -- see
		// issue #272.
		{"ci passing, review required, mergeable", []contract.PRFacts{{CI: contract.CIPassing, Review: contract.ReviewRequired, Mergeability: contract.MergeMergeable}}, contract.StatusMergeBlocked},
		{"review required alone", []contract.PRFacts{{Review: contract.ReviewRequired}}, contract.StatusMergeBlocked},
		{"provider merge blocker alone", []contract.PRFacts{{Mergeability: contract.MergeBlocked}}, contract.StatusMergeBlocked},
		{"provider merge blocker with approved review", []contract.PRFacts{{Mergeability: contract.MergeBlocked, Review: contract.ReviewApproved}}, contract.StatusMergeBlocked},
		// Approval alone is not readiness: the card's gate also wants the
		// provider to report mergeable with checks green, so facts that have
		// not settled read as plain open (issue #335).
		{"approved", []contract.PRFacts{{Review: contract.ReviewApproved}}, contract.StatusPROpen},
		{"approved while checks unread", []contract.PRFacts{{CI: contract.CIUnknown, Review: contract.ReviewApproved, Mergeability: contract.MergeMergeable}}, contract.StatusPROpen},
		{"approved and mergeable", []contract.PRFacts{{CI: contract.CIPassing, Review: contract.ReviewApproved, Mergeability: contract.MergeMergeable}}, contract.StatusApproved},
		{"approved and mergeable with no checks", []contract.PRFacts{{CI: contract.CINone, Review: contract.ReviewApproved, Mergeability: contract.MergeMergeable}}, contract.StatusApproved},
		{"approved on a conflicted PR", []contract.PRFacts{{Mergeability: contract.MergeConflicting, Review: contract.ReviewApproved}}, contract.StatusPROpen},
		{"mergeable with green checks", []contract.PRFacts{{CI: contract.CIPassing, Mergeability: contract.MergeMergeable}}, contract.StatusMergeable},
		{"mergeable with no checks", []contract.PRFacts{{CI: contract.CINone, Mergeability: contract.MergeMergeable}}, contract.StatusMergeable},
		{"mergeable while an AO review runs", []contract.PRFacts{{CI: contract.CIPassing, Mergeability: contract.MergeMergeable, ReviewRunRunning: true}}, contract.StatusMergeBlocked},
		{"mergeable while an AO review runs with approval", []contract.PRFacts{{CI: contract.CIPassing, Review: contract.ReviewApproved, Mergeability: contract.MergeMergeable, ReviewRunRunning: true}}, contract.StatusMergeBlocked},
		{"mergeable with an unstable provider verdict", []contract.PRFacts{{CI: contract.CIPassing, Mergeability: contract.MergeUnstable}}, contract.StatusMergeBlocked},
		{"changes requested", []contract.PRFacts{{Review: contract.ReviewChangesRequest}}, contract.StatusChangesRequested},
		// A changes request the worker already answered (every thread resolved,
		// or a turn completed after the review) still gates the merge -- the
		// reviewer has not re-reviewed or dismissed -- but it must not keep the
		// red needs-you tone (#288).
		{"answered changes request reads as the merge gate", []contract.PRFacts{{Review: contract.ReviewChangesRequest, ChangesRequestedAddressed: true, Mergeability: contract.MergeBlocked}}, contract.StatusMergeBlocked},
		{"answered changes request still gates a mergeable provider state", []contract.PRFacts{{Review: contract.ReviewChangesRequest, ChangesRequestedAddressed: true, Mergeability: contract.MergeMergeable}}, contract.StatusMergeBlocked},
		{"ci failure outranks an answered changes request", []contract.PRFacts{{Review: contract.ReviewChangesRequest, ChangesRequestedAddressed: true, CI: contract.CIFailing}}, contract.StatusCIFailed},
		{"draft outranks an answered changes request", []contract.PRFacts{{Review: contract.ReviewChangesRequest, ChangesRequestedAddressed: true, Draft: true}}, contract.StatusDraft},
		{"conflicting with an answered changes request stays gated", []contract.PRFacts{{Review: contract.ReviewChangesRequest, ChangesRequestedAddressed: true, Mergeability: contract.MergeConflicting}}, contract.StatusMergeBlocked},
		{"conflicting with an unanswered changes request keeps the decision", []contract.PRFacts{{Review: contract.ReviewChangesRequest, Mergeability: contract.MergeConflicting}}, contract.StatusChangesRequested},
		{"conflicting", []contract.PRFacts{{Mergeability: contract.MergeConflicting}}, contract.StatusPROpen},
		// A COMMENTED review's unresolved thread is not a formal changes-requested
		// decision, so it must not be reported as one -- see issue #5765.
		{"review required with unresolved comments", []contract.PRFacts{{Review: contract.ReviewRequired, ReviewComments: true}}, contract.StatusCommented},
		{"unresolved comments alone", []contract.PRFacts{{ReviewComments: true}}, contract.StatusCommented},
		{"draft", []contract.PRFacts{{Draft: true}}, contract.StatusDraft},
		{"draft while mergeable", []contract.PRFacts{{Draft: true, Mergeability: contract.MergeMergeable}}, contract.StatusDraft},
		{"CI failed", []contract.PRFacts{{CI: contract.CIFailing}}, contract.StatusCIFailed},
		{"CI failed while mergeable", []contract.PRFacts{{CI: contract.CIFailing, Mergeability: contract.MergeMergeable}}, contract.StatusCIFailed},
		{
			"worst wins",
			[]contract.PRFacts{
				{URL: "a", SourceBranch: "a", TargetBranch: "main", Mergeability: contract.MergeMergeable},
				{URL: "b", SourceBranch: "b", TargetBranch: "main", CI: contract.CIFailing},
			},
			contract.StatusCIFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contract.DeriveSCMStatus(tt.prs); got != tt.want {
				t.Fatalf("DeriveSCMStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStackRules(t *testing.T) {
	parent := contract.PRFacts{
		URL:          "parent",
		SourceBranch: "feature",
		TargetBranch: "main",
		CI:           contract.CIPassing,
		Mergeability: contract.MergeMergeable,
	}
	child := contract.PRFacts{
		URL:          "child",
		SourceBranch: "feature/child",
		TargetBranch: "feature",
	}

	positions := contract.BuildStacks([]contract.PRFacts{parent, child})
	if positions["parent"].Blocked || !positions["parent"].BottomOfStack {
		t.Fatalf("parent position = %+v", positions["parent"])
	}
	if !positions["child"].Blocked || positions["child"].BottomOfStack {
		t.Fatalf("child position = %+v", positions["child"])
	}

	if got := contract.DeriveSCMStatus([]contract.PRFacts{parent, child}); got != contract.StatusMergeable {
		t.Fatalf("blocked child readiness was not suppressed: got %q", got)
	}
	child.CI = contract.CIFailing
	if got := contract.DeriveSCMStatus([]contract.PRFacts{parent, child}); got != contract.StatusCIFailed {
		t.Fatalf("blocked child problem was suppressed: got %q", got)
	}

	parent.Merged = true
	positions = contract.BuildStacks([]contract.PRFacts{parent, child})
	if positions["child"].Blocked {
		t.Fatal("merged parent still blocks child")
	}
}

func withSignal(facts contract.SessionFacts) contract.SessionFacts {
	facts.HasSignal = true
	return facts
}

func TestWaitingForCIStatusPreservesReviewFacts(t *testing.T) {
	tests := []struct {
		name   string
		worker contract.ActivityState
		pr     contract.PRFacts
		want   contract.SessionStatus
	}{
		{
			"pending checks on a watched head wait for ci",
			contract.ActivityIdle,
			contract.PRFacts{Draft: true, CI: contract.CIPending, WatchingCI: true},
			contract.StatusWaitingCI,
		},
		{
			"an unwatched pending head keeps today's draft reading",
			contract.ActivityIdle,
			contract.PRFacts{Draft: true, CI: contract.CIPending},
			contract.StatusDraft,
		},
		{
			"a draft's folded review facts still read as the wait",
			contract.ActivityIdle,
			contract.PRFacts{Draft: true, CI: contract.CIPending, WatchingCI: true, Review: contract.ReviewChangesRequest},
			contract.StatusWaitingCI,
		},
		{
			"a standing changes request on an open PR outranks the wait",
			contract.ActivityIdle,
			contract.PRFacts{CI: contract.CIPending, WatchingCI: true, Review: contract.ReviewChangesRequest},
			contract.StatusChangesRequested,
		},
		{
			"unresolved comments outrank the wait",
			contract.ActivityIdle,
			contract.PRFacts{CI: contract.CIPending, WatchingCI: true, ReviewComments: true},
			contract.StatusCommented,
		},
		{
			"a required review outranks the wait",
			contract.ActivityIdle,
			contract.PRFacts{CI: contract.CIPending, WatchingCI: true, Review: contract.ReviewRequired},
			contract.StatusMergeBlocked,
		},
		{
			"a running AO review pass outranks the wait",
			contract.ActivityIdle,
			contract.PRFacts{CI: contract.CIPending, WatchingCI: true, ReviewRunRunning: true},
			contract.StatusMergeBlocked,
		},
		{
			"merge conflicts outrank the wait",
			contract.ActivityIdle,
			contract.PRFacts{CI: contract.CIPending, WatchingCI: true, Mergeability: contract.MergeConflicting},
			contract.StatusPROpen,
		},
		{
			"failing checks keep their own status",
			contract.ActivityIdle,
			contract.PRFacts{CI: contract.CIFailing, WatchingCI: true},
			contract.StatusCIFailed,
		},
		{
			"a green watched head is not waiting",
			contract.ActivityIdle,
			contract.PRFacts{Mergeability: contract.MergeMergeable, CI: contract.CIPassing, WatchingCI: true},
			contract.StatusMergeable,
		},
		{
			"a working worker is not waiting",
			contract.ActivityActive,
			contract.PRFacts{Draft: true, CI: contract.CIPending, WatchingCI: true},
			contract.StatusWorking,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contract.DeriveStatus(session(tt.worker), []contract.PRFacts{tt.pr}, statusNow, 90*time.Second); got != tt.want {
				t.Fatalf("DeriveStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}
