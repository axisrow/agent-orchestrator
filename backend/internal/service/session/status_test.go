package session

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

var statusNow = time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

// statusRec builds a session whose agent HAS delivered a hook signal; the
// no-signal cases below zero FirstSignalAt explicitly.
func statusRec(activity domain.ActivityState, terminated bool) domain.SessionRecord {
	return domain.SessionRecord{
		Activity:      domain.Activity{State: activity, LastActivityAt: statusNow},
		FirstSignalAt: statusNow,
		IsTerminated:  terminated,
	}
}

// silentRec builds a live session that has never delivered a hook signal,
// seeded (spawned/restored) `age` before the derivation time.
func silentRec(age time.Duration) domain.SessionRecord {
	return domain.SessionRecord{
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: statusNow.Add(-age)},
	}
}

// restoredRec builds the row MarkSpawned leaves behind a restart: idle re-seeded
// at the restore instant and FirstSignalAt cleared, so each generation must
// re-prove its hook pipeline. receiptAt is when the restored runtime's
// metadata-only identity receipt (e.g. Claude's SessionStart) was last observed;
// the zero time means no receipt has arrived since the restore.
func restoredRec(age time.Duration, receiptAt time.Time) domain.SessionRecord {
	rec := silentRec(age)
	rec.Metadata.NativeIdentityObservedAt = receiptAt
	return rec
}

// chatRec marks a record as a Chat-mode session, whose activity reaches AO
// through its own controller rather than an agent hook pipeline.
func chatRec(rec domain.SessionRecord) domain.SessionRecord {
	rec.Mode = domain.SessionModeChat
	return rec
}

func statusPR(facts domain.PRFacts) []domain.PRFacts { return []domain.PRFacts{facts} }

func TestServiceDerivesStatusFromSessionFactsAndPR(t *testing.T) {
	tests := []struct {
		name string
		rec  domain.SessionRecord
		pr   []domain.PRFacts
		// hookless marks a harness with no activity pipeline (signalCapable
		// false): silence is its permanent normal state, never no_signal.
		hookless bool
		want     domain.SessionStatus
	}{
		{"terminated", statusRec(domain.ActivityExited, true), nil, false, domain.StatusTerminated},
		{"merged-pr", statusRec(domain.ActivityIdle, true), statusPR(domain.PRFacts{Merged: true}), false, domain.StatusMerged},
		{"needs-input", statusRec(domain.ActivityWaitingInput, false), statusPR(domain.PRFacts{CI: domain.CIFailing}), false, domain.StatusNeedsInput},
		{"needs-input-blocked", statusRec(domain.ActivityBlocked, false), statusPR(domain.PRFacts{CI: domain.CIFailing}), false, domain.StatusNeedsInput},
		{"exited", statusRec(domain.ActivityExited, false), statusPR(domain.PRFacts{Mergeability: domain.MergeMergeable}), false, domain.StatusExited},
		{"ci-failed", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{CI: domain.CIFailing}), false, domain.StatusCIFailed},
		{"draft", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{Draft: true}), false, domain.StatusDraft},
		{"changes-requested", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{Review: domain.ReviewChangesRequest}), false, domain.StatusChangesRequested},
		{"mergeable", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable}), false, domain.StatusMergeable},
		// Approval alone is not readiness: the status gate mirrors the PR card's
		// prCanMerge, which also wants the provider mergeable with checks green.
		{"approved", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{Review: domain.ReviewApproved}), false, domain.StatusPROpen},
		{"approved-and-mergeable", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable, Review: domain.ReviewApproved}), false, domain.StatusApproved},
		{"merge-blocked-approved", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{Mergeability: domain.MergeBlocked, Review: domain.ReviewApproved}), false, domain.StatusMergeBlocked},
		{"merge-blocked-no-review", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{Mergeability: domain.MergeBlocked}), false, domain.StatusMergeBlocked},
		{"review-pending", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{Review: domain.ReviewRequired}), false, domain.StatusMergeBlocked},
		{"pr-open", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{}), false, domain.StatusPROpen},
		{"working", statusRec(domain.ActivityActive, false), nil, false, domain.StatusWorking},
		{"idle", statusRec(domain.ActivityIdle, false), nil, false, domain.StatusIdle},

		// A live session whose hook-capable agent never signaled is no_signal
		// once the grace passes — never a confident idle.
		{"no-signal-after-grace", silentRec(noSignalGrace + time.Second), nil, false, domain.StatusNoSignal},
		// A restored session that finished its work will not prompt: the
		// metadata-only SessionStart identity receipt its runtime sent after the
		// restore is liveness proof on its own, so silence past the grace stays
		// honest idle instead of a sticky false no_signal (#209).
		{
			"restored-idle-receipt-proves-liveness",
			restoredRec(2*noSignalGrace, statusNow.Add(-noSignalGrace)),
			nil, false, domain.StatusIdle,
		},
		// A receipt from an earlier generation predates the restore stamp and
		// proves nothing about the current runtime: hook-silence stays no_signal.
		{
			"restored-idle-stale-receipt-stays-no-signal",
			restoredRec(2*noSignalGrace, statusNow.Add(-3*noSignalGrace)),
			nil, false, domain.StatusNoSignal,
		},
		// A prompt delivered to a hung runtime is not liveness either: only a
		// received signal or receipt proves the pipeline, so the watchdog for a
		// runtime gone quiet after a prompt keeps firing as before (#209).
		{
			"prompted-but-hook-silent-stays-no-signal",
			func() domain.SessionRecord {
				rec := silentRec(2 * noSignalGrace)
				rec.Metadata.LatestUserPromptAt = statusNow.Add(-noSignalGrace)
				return rec
			}(),
			nil, false, domain.StatusNoSignal,
		},
		// A hook-less harness can never signal: its silence stays idle forever
		// instead of degrading into a false "needs you".
		{"hookless-silent-stays-idle", silentRec(2 * noSignalGrace), nil, true, domain.StatusIdle},
		// A chat session's silence is not evidence of anything. AO owns the
		// provider connection, so a lost controller arrives as exited; an idle
		// chat session is simply waiting on the user and must not read as broken.
		{"chat-silent-stays-idle", chatRec(silentRec(4 * noSignalGrace)), nil, false, domain.StatusIdle},
		// Right after spawn the agent legitimately hasn't called back yet.
		{"silent-within-grace-is-idle", silentRec(10 * time.Second), nil, false, domain.StatusIdle},
		{"silent-at-grace-boundary-is-idle", silentRec(noSignalGrace), nil, false, domain.StatusIdle},
		// Termination and PR facts outrank the missing-signal downgrade.
		{
			"no-signal-terminated-wins",
			domain.SessionRecord{Activity: domain.Activity{State: domain.ActivityExited, LastActivityAt: statusNow.Add(-2 * noSignalGrace)}, IsTerminated: true},
			nil,
			false,
			domain.StatusTerminated,
		},
		{"no-signal-pr-wins", silentRec(2 * noSignalGrace), statusPR(domain.PRFacts{}), false, domain.StatusPROpen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveStatus(tt.rec, tt.pr, nil, statusNow, !tt.hookless); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestDeriveStatusActivityPrecedence(t *testing.T) {
	tests := []struct {
		name     string
		activity domain.ActivityState
		prs      []domain.PRFacts
		want     domain.SessionStatus
	}{
		{"active-without-pr", domain.ActivityActive, nil, domain.StatusWorking},
		{"active-with-open-pr", domain.ActivityActive, statusPR(domain.PRFacts{}), domain.StatusWorking},
		{"active-with-draft-pr", domain.ActivityActive, statusPR(domain.PRFacts{Draft: true}), domain.StatusWorking},
		{"active-with-review-pending", domain.ActivityActive, statusPR(domain.PRFacts{Review: domain.ReviewRequired}), domain.StatusWorking},
		{"active-with-ci-failure", domain.ActivityActive, statusPR(domain.PRFacts{CI: domain.CIFailing}), domain.StatusWorking},
		{"active-with-changes-requested", domain.ActivityActive, statusPR(domain.PRFacts{Review: domain.ReviewChangesRequest}), domain.StatusWorking},
		{"active-with-approved-pr", domain.ActivityActive, statusPR(domain.PRFacts{Review: domain.ReviewApproved}), domain.StatusWorking},
		{"active-with-mergeable-pr", domain.ActivityActive, statusPR(domain.PRFacts{Mergeability: domain.MergeMergeable}), domain.StatusWorking},
		{"active-with-merged-pr", domain.ActivityActive, statusPR(domain.PRFacts{Merged: true}), domain.StatusWorking},
		{"exited-without-pr", domain.ActivityExited, nil, domain.StatusExited},
		{"exited-with-open-pr", domain.ActivityExited, statusPR(domain.PRFacts{}), domain.StatusExited},
		{"exited-with-merged-pr", domain.ActivityExited, statusPR(domain.PRFacts{Merged: true}), domain.StatusExited},
		{"waiting-with-pr", domain.ActivityWaitingInput, statusPR(domain.PRFacts{Mergeability: domain.MergeMergeable}), domain.StatusNeedsInput},
		{"blocked-with-pr", domain.ActivityBlocked, statusPR(domain.PRFacts{Mergeability: domain.MergeMergeable}), domain.StatusNeedsInput},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveStatus(statusRec(tt.activity, false), tt.prs, nil, statusNow, true); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

// A turn stopped by a quota error is a pause on the user, not a finished turn
// (fork issue #528). The state reaches the store through the limit StopFailure
// hook (#475) or through the terminal backstop, and here it must outrank the
// PR's own status: a background CI run finishing on the PR is not a new model
// turn, and only a real new turn of the same session lifts the stop.
func TestDeriveStatusQuotaStopOutranksPRUntilNewTurn(t *testing.T) {
	stopped := statusRec(domain.ActivityWaitingInput, false)
	tests := []struct {
		name string
		rec  domain.SessionRecord
		pr   []domain.PRFacts
		want domain.SessionStatus
	}{
		{"stopped worker, CI still running on the PR", stopped, statusPR(domain.PRFacts{CI: domain.CIPending}), domain.StatusNeedsInput},
		{"stopped worker, CI finished in the background", stopped, statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable}), domain.StatusNeedsInput},
		{"real new turn started", statusRec(domain.ActivityActive, false), statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable}), domain.StatusWorking},
		{"new turn finished, PR status is honest again", statusRec(domain.ActivityIdle, false), statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable}), domain.StatusMergeable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveStatus(tt.rec, tt.pr, nil, statusNow, true); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

// A refused turn (fork issue #496) is a pause on the user, never an unknown
// error: while it waits the status is needs_input with the cause on the
// record, and a recognized refusal that lands on idle still reads idle. An
// unrecognized 429 keeps the unclassified-failure status of fork issue #498.
func TestDeriveStatusRefusedTurnIsNoUnknownError(t *testing.T) {
	failedAt := statusNow.Add(-time.Second)
	for _, tc := range []struct {
		reason string
		want   domain.SessionStatus
	}{
		{domain.TurnRefusalRateLimit, domain.StatusIdle},
		{domain.TurnRefusalUsageLimit, domain.StatusIdle},
		{domain.TurnRefusalModelUnavailable, domain.StatusIdle},
		{domain.TurnRefusalUnknown, domain.StatusUnknownError},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			rec := statusRec(domain.ActivityIdle, false)
			rec.Metadata.TurnFailure = &domain.TurnFailure{At: failedAt, Code: 429, Reason: tc.reason}
			if got := deriveStatus(rec, nil, nil, statusNow, true); got != tc.want {
				t.Fatalf("status for the refusal on idle = %q, want %q", got, tc.want)
			}
			rec.Activity.State = domain.ActivityWaitingInput
			if got := deriveStatus(rec, nil, nil, statusNow, true); got != domain.StatusNeedsInput {
				t.Fatalf("status for the waiting refusal = %q, want needs_input", got)
			}
		})
	}
}

func TestDeriveSCMStatusRemainsAvailableWhileAgentIsActive(t *testing.T) {
	tests := []struct {
		name string
		prs  []domain.PRFacts
		want domain.SessionStatus
	}{
		{"without-pr", nil, ""},
		{"open", statusPR(domain.PRFacts{}), domain.StatusPROpen},
		{"draft", statusPR(domain.PRFacts{Draft: true}), domain.StatusDraft},
		{"ci-failed", statusPR(domain.PRFacts{CI: domain.CIFailing}), domain.StatusCIFailed},
		{"changes-requested", statusPR(domain.PRFacts{Review: domain.ReviewChangesRequest}), domain.StatusChangesRequested},
		{"review-pending", statusPR(domain.PRFacts{Review: domain.ReviewRequired}), domain.StatusMergeBlocked},
		{"approved", statusPR(domain.PRFacts{Review: domain.ReviewApproved}), domain.StatusPROpen},
		{"mergeable", statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable}), domain.StatusMergeable},
		{"merge-blocked", statusPR(domain.PRFacts{Mergeability: domain.MergeBlocked}), domain.StatusMergeBlocked},
		{"merged", statusPR(domain.PRFacts{Merged: true}), domain.StatusMerged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveSCMStatus(tt.prs, nil); got != tt.want {
				t.Fatalf("deriveSCMStatus() = %q, want %q", got, tt.want)
			}
			if tt.want != "" {
				if got := deriveStatus(statusRec(domain.ActivityActive, false), tt.prs, nil, statusNow, true); got != domain.StatusWorking {
					t.Fatalf("deriveStatus(active) = %q, want working", got)
				}
			}
		})
	}
}

// A blocked stacked child cannot merge until its parent does, so its readiness
// signals are suppressed, but its problem signals (failing CI, draft,
// requested-changes/unresolved-comments) must still surface for the session.
func TestAggregateStackedChildSignals(t *testing.T) {
	parent := domain.PRFacts{URL: "parent", SourceBranch: "feat", CI: domain.CIPassing, Mergeability: domain.MergeMergeable}
	child := func(f domain.PRFacts) domain.PRFacts {
		f.URL = "child"
		f.SourceBranch = "feat/child"
		f.TargetBranch = "feat"
		return f
	}
	tests := []struct {
		name string
		prs  []domain.PRFacts
		want domain.SessionStatus
	}{
		{"blocked-child-ci-failing-surfaces", []domain.PRFacts{parent, child(domain.PRFacts{CI: domain.CIFailing})}, domain.StatusCIFailed},
		{"blocked-child-draft-surfaces", []domain.PRFacts{parent, child(domain.PRFacts{Draft: true})}, domain.StatusDraft},
		{"blocked-child-changes-requested-surfaces", []domain.PRFacts{parent, child(domain.PRFacts{Review: domain.ReviewChangesRequest})}, domain.StatusChangesRequested},
		{"blocked-child-unresolved-comments-surfaces", []domain.PRFacts{parent, child(domain.PRFacts{ReviewComments: true})}, domain.StatusCommented},
		// A blocked child's readiness signals stay hidden: only the parent's
		// mergeable state drives the session.
		{"blocked-child-mergeable-suppressed", []domain.PRFacts{parent, child(domain.PRFacts{Mergeability: domain.MergeMergeable})}, domain.StatusMergeable},
		{"blocked-child-approved-suppressed", []domain.PRFacts{parent, child(domain.PRFacts{Review: domain.ReviewApproved})}, domain.StatusMergeable},
		// Degenerate set where every open PR is blocked and none is actionable:
		// fall back to the raw aggregate so the session never goes dark.
		{
			"all-blocked-no-actionable-falls-back",
			[]domain.PRFacts{
				{URL: "a", SourceBranch: "feat/a", TargetBranch: "feat/b", CI: domain.CIPassing, Mergeability: domain.MergeMergeable},
				{URL: "b", SourceBranch: "feat/b", TargetBranch: "feat/a", CI: domain.CIPassing, Mergeability: domain.MergeMergeable},
			},
			domain.StatusMergeable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveStatus(statusRec(domain.ActivityIdle, false), tt.prs, nil, statusNow, true); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

// While an AO review pass is still running against a PR's current head, the
// merge gate is closed: neither the status nor the SCM status may ever read
// ready to merge, whatever the provider facts say (#335).
func TestDeriveStatusNeverMergeZoneWhileAOReviewRuns(t *testing.T) {
	prURL := "https://github.com/acme/app/pull/7"
	prs := statusPR(domain.PRFacts{URL: prURL, CI: domain.CIPassing, Mergeability: domain.MergeMergeable})
	running := []domain.CurrentHeadReviewRun{{PRURL: prURL, Status: domain.ReviewRunRunning}}

	if got := deriveStatus(statusRec(domain.ActivityIdle, false), prs, running, statusNow, true); got != domain.StatusMergeBlocked {
		t.Fatalf("deriveStatus(running review) = %q, want %q", got, domain.StatusMergeBlocked)
	}
	if got := deriveSCMStatus(prs, running); got != domain.StatusMergeBlocked {
		t.Fatalf("deriveSCMStatus(running review) = %q, want %q", got, domain.StatusMergeBlocked)
	}

	// A run on another PR must not gate this one.
	other := []domain.CurrentHeadReviewRun{{PRURL: "https://github.com/acme/app/pull/9", Status: domain.ReviewRunRunning}}
	if got := deriveStatus(statusRec(domain.ActivityIdle, false), prs, other, statusNow, true); got != domain.StatusMergeable {
		t.Fatalf("deriveStatus(other review running) = %q, want %q", got, domain.StatusMergeable)
	}

	// The completed pass releases the gate: facts unchanged, zone opens.
	done := []domain.CurrentHeadReviewRun{{PRURL: prURL, Status: domain.ReviewRunComplete}}
	if got := deriveStatus(statusRec(domain.ActivityIdle, false), prs, done, statusNow, true); got != domain.StatusMergeable {
		t.Fatalf("deriveStatus(completed review) = %q, want %q", got, domain.StatusMergeable)
	}
}

// Without an injected capability predicate the service must never claim
// no_signal; with one, capability follows the predicate per harness.
func TestHarnessSignalsCapabilityGate(t *testing.T) {
	if (&Service{}).harnessSignals(domain.HarnessCodex) {
		t.Fatal("zero-value Service reports signal-capable; want incapable (never no_signal)")
	}
	s := NewWithDeps(Deps{SignalCapable: func(h domain.AgentHarness) bool { return h == domain.HarnessCodex }})
	if !s.harnessSignals(domain.HarnessCodex) {
		t.Fatal("harnessSignals(codex) = false with codex-capable predicate")
	}
	if s.harnessSignals(domain.AgentHarness("amp")) {
		t.Fatal("harnessSignals(amp) = true with codex-only predicate")
	}
}

// The addressed fact must survive the domain-to-contract mapping: a store row
// that says the changes request was answered turns the derived status into the
// neutral merge gate, in both the status and the kanban derivations (#288).
func TestDeriveStatusMapsAddressedChangesRequest(t *testing.T) {
	pr := statusPR(domain.PRFacts{
		Review:                    domain.ReviewChangesRequest,
		Mergeability:              domain.MergeBlocked,
		ExternalChangesRequested:  true,
		ChangesRequestedAddressed: true,
	})

	if got := deriveStatus(statusRec(domain.ActivityIdle, false), pr, nil, statusNow, true); got != domain.StatusMergeBlocked {
		t.Fatalf("deriveStatus(addressed changes request) = %q, want %q", got, domain.StatusMergeBlocked)
	}
	if got := deriveSCMStatus(pr, nil); got != domain.StatusMergeBlocked {
		t.Fatalf("deriveSCMStatus(addressed changes request) = %q, want %q", got, domain.StatusMergeBlocked)
	}

	presentation, _ := deriveKanbanPresentation(statusRec(domain.ActivityIdle, false), pr, nil, false, statusNow, true)
	if presentation.Column != domain.KanbanNeedsReview {
		t.Fatalf("kanban column = %q, want %q", presentation.Column, domain.KanbanNeedsReview)
	}
	if presentation.DisplayStatus != contract.DisplayNeedsHumanReview {
		t.Fatalf("display status = %q, want %q", presentation.DisplayStatus, contract.DisplayNeedsHumanReview)
	}
}

func TestSessionQuotaResetState(t *testing.T) {
	rec := statusRec(domain.ActivityWaitingInput, false)
	rec.Harness = domain.HarnessClaudeCode
	reset := statusNow.Add(time.Hour)
	failure := domain.TurnFailure{At: statusNow, Source: domain.TurnFailureSourceHook, Code: 429, ProviderCode: 1308, Reason: domain.TurnRefusalUsageLimit, ResetAt: &reset, Status: domain.TurnDiagIdentified}
	rec.Metadata.TurnFailure = &failure
	now := statusNow
	svc := Service{clock: func() time.Time { return now }}
	read := func(want string) domain.Session {
		t.Helper()
		got := svc.toSessionWithFacts(t.Context(), rec, statusPR(domain.PRFacts{CI: domain.CIPassing, Mergeability: domain.MergeMergeable}), nil, false, "", nil, false)
		if got.QuotaResetState != want {
			t.Errorf("quotaResetState=%q want %q", got.QuotaResetState, want)
		}
		return got
	}
	read("scheduled")
	for _, at := range []time.Time{reset, reset.Add(time.Hour)} {
		now = at
		got := read("elapsed_unconfirmed")
		f := got.Metadata.TurnFailure
		if got.Status != domain.StatusNeedsInput || got.SCMStatus != domain.StatusMergeable ||
			f == nil || f.ProviderCode != 1308 || f.Reason != domain.TurnRefusalUsageLimit ||
			f.ResetAt == nil || !f.ResetAt.Equal(reset) {
			t.Errorf("worker=%s PR=%s failure=%+v", got.Status, got.SCMStatus, got.Metadata.TurnFailure)
		}
	}
	invalid := statusNow.Add(-time.Hour)
	failure.ResetAt = &invalid
	read("unknown")
	failure.Source = domain.TurnFailureSourceScreen
	failure.ResetAt = nil
	read("unknown")
	failure.Reason = domain.TurnRefusalRateLimit
	read("")
	failure.Reason = domain.TurnRefusalUsageLimit
	rec.IsTerminated = true
	read("")
	rec.IsTerminated = false
	rec.Activity.State = domain.ActivityActive
	rec.Metadata.TurnFailure = nil
	if got := read(""); got.Status != domain.StatusWorking {
		t.Errorf("new turn=%s", got.Status)
	}
}
