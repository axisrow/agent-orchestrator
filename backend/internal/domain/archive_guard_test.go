package domain

import (
	"testing"
	"time"
)

var archiveNow = time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)

const (
	archivePRURL      = "https://github.com/acme/widgets/pull/9"
	archiveOtherPRURL = "https://github.com/acme/widgets/pull/10"
	archiveHead       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	archiveBranch     = "worker-branch"
)

// archiveIdleWorker is the positive control: a worker that read idle ten
// minutes ago, with a complete pull-request lookup.
func archiveIdleWorker(prs ...ArchivePR) ArchiveFacts {
	if len(prs) == 0 {
		prs = []ArchivePR{archiveMerged(archivePRURL)}
	}
	return ArchiveFacts{
		ID: "worker-1", Kind: KindWorker, Activity: ActivityIdle,
		LastActivityAt: archiveNow.Add(-10 * time.Minute), Status: StatusIdle, StatusReadiness: "ready",
		ProvisionState: SessionProvisionReady, LastUserPromptAt: archiveNow.Add(-time.Hour), ObservedAt: archiveNow,
		PRsComplete: true, PRs: prs, Workspace: &ArchiveWorkspace{HeadSHA: archiveHead, Branch: archiveBranch, OriginRepository: "github://github.com/acme/widgets", VerifiedPRURL: archivePRURL},
	}
}

func archiveMerged(url string) ArchivePR {
	return ArchivePR{URL: url, State: PRStateMerged, HeadSHA: archiveHead, SourceBranch: archiveBranch, StateChangedAt: archiveNow.Add(-time.Minute)}
}

func archiveSet(prs ...ArchivePR) func(*ArchiveFacts) {
	return func(f *ArchiveFacts) { f.PRs = prs }
}

// A worker is eligible only when it is confirmed idle and no associated pull
// request is open. Anything else, including anything unknown or incomplete,
// is a skip with its reason (fork issue #532).
func TestDecideArchive(t *testing.T) {
	merged := archiveMerged(archivePRURL)
	closed := ArchivePR{URL: archivePRURL, State: PRStateClosed}
	open := ArchivePR{URL: archivePRURL, State: PRStateOpen}
	draft := ArchivePR{URL: archivePRURL, State: PRStateDraft}
	otherClosed := ArchivePR{URL: archiveOtherPRURL, State: PRStateClosed}
	otherDraft := ArchivePR{URL: archiveOtherPRURL, State: PRStateDraft}
	cases := []struct {
		name   string
		change func(*ArchiveFacts)
		want   ArchiveReason
	}{
		{"idle, no pull request", archiveSet(), ArchiveResultUnverified},
		{"idle, pull request merged", func(f *ArchiveFacts) { f.PRs, f.Status = []ArchivePR{merged}, StatusMerged }, ArchiveEligible},
		{"idle, pull request closed", archiveSet(closed), ArchiveResultUnverified},
		{"dirty worktree", func(f *ArchiveFacts) { f.Workspace.Dirty = true }, ArchiveDirtyWorktree},
		{"workspace origin unverified", func(f *ArchiveFacts) { f.Workspace.OriginRepository = "" }, ArchiveWorkspaceUnknown},
		{"merged PR identity unverified", func(f *ArchiveFacts) { f.Workspace.VerifiedPRURL = "" }, ArchiveResultUnverified},
		{"workspace read failed", func(f *ArchiveFacts) { f.Workspace = nil }, ArchiveWorkspaceUnknown},
		{"new local commit after merge", func(f *ArchiveFacts) { f.Workspace.HeadSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" }, ArchiveResultUnverified},
		{"foreign repository merged PR shares branch and head", archiveSet(archiveMerged("https://github.com/other/widgets/pull/9")), ArchiveResultUnverified},
		{"other source branch", func(f *ArchiveFacts) { f.Workspace.Branch = "other" }, ArchiveResultUnverified},
		{"old merged PR", func(f *ArchiveFacts) { f.PRs[0].StateChangedAt = archiveNow.Add(-2 * time.Hour) }, ArchiveResultUnverified},
		{"idle exactly for the settle", func(f *ArchiveFacts) { f.LastActivityAt = archiveNow.Add(-ArchiveIdleSettle) }, ArchiveEligible},
		{"snapshot exactly at the max age", func(f *ArchiveFacts) { f.ObservedAt = archiveNow.Add(-ArchiveSnapshotMaxAge) }, ArchiveEligible},
		{"idle with an open pull request", func(f *ArchiveFacts) { f.PRs, f.Status = []ArchivePR{open}, StatusPROpen }, ArchiveOpenPR},
		// A provider reports a reopened pull request as open, so it blocks
		// here like any other open one.
		{"idle with a reopened pull request", archiveSet(open), ArchiveOpenPR},
		{"idle with a draft pull request", archiveSet(draft), ArchiveDraftPR},
		{"idle with one open of several pull requests", archiveSet(merged, otherClosed, open), ArchiveOpenPR},
		{"idle with a draft behind a merged pull request", archiveSet(merged, otherDraft), ArchiveDraftPR},
		{"idle with a pull request of unknown state", archiveSet(ArchivePR{URL: archivePRURL}), ArchivePRStateUnknown},
		{"idle with a reported pull request AO does not track", archiveSet(merged, ArchivePR{URL: archiveOtherPRURL}), ArchivePRStateUnknown},
		{"pull-request lookup failed", func(f *ArchiveFacts) { f.PRs, f.PRsComplete = nil, false }, ArchivePRsIncomplete},
		{"working with no pull request", func(f *ArchiveFacts) { f.Activity, f.Status = ActivityActive, StatusWorking }, ArchiveActive},
		{"working with an open pull request", func(f *ArchiveFacts) {
			f.Activity, f.Status, f.PRs = ActivityActive, StatusWorking, []ArchivePR{open}
		}, ArchiveActive},
		{"waiting for input with no pull request", func(f *ArchiveFacts) {
			f.Activity, f.Status = ActivityWaitingInput, StatusNeedsInput
		}, ArchiveWaiting},
		{"blocked on a decision with no pull request", func(f *ArchiveFacts) {
			f.Activity, f.Status = ActivityBlocked, StatusNeedsInput
		}, ArchiveWaiting},
		{"agent exited", func(f *ArchiveFacts) { f.Activity, f.Status = ActivityExited, StatusExited }, ArchiveExited},
		{"never reported a signal", func(f *ArchiveFacts) { f.Status = StatusNoSignal }, ArchiveNoSignal},
		{"turn ended on an unclassified error", func(f *ArchiveFacts) { f.Status = StatusUnknownError }, ArchiveTurnFailed},
		{"status still being verified", func(f *ArchiveFacts) { f.StatusReadiness = "checking" }, ArchiveStatusUnverified},
		{"status unavailable", func(f *ArchiveFacts) { f.StatusReadiness = "unavailable" }, ArchiveStatusUnverified},
		{"idle contradicted by its status", func(f *ArchiveFacts) { f.Status = StatusWorking }, ArchiveUnknown},
		{"unknown status", func(f *ArchiveFacts) { f.Status = "paused" }, ArchiveUnknown},
		{"unknown activity", func(f *ArchiveFacts) { f.Activity = "paused" }, ArchiveUnknown},
		{"no readiness", func(f *ArchiveFacts) { f.StatusReadiness = "" }, ArchiveUnknown},
		{"no observation time", func(f *ArchiveFacts) { f.ObservedAt = time.Time{} }, ArchiveUnknown},
		{"no last activity", func(f *ArchiveFacts) { f.LastActivityAt = time.Time{} }, ArchiveUnknown},
		{"no session id", func(f *ArchiveFacts) { f.ID = "" }, ArchiveUnknown},
		{"started with an empty prompt", func(f *ArchiveFacts) { f.LastUserPromptAt = time.Time{} }, ArchiveNoPrompt},
		{"idle for less than the settle", func(f *ArchiveFacts) {
			f.LastActivityAt = archiveNow.Add(-ArchiveIdleSettle + time.Second)
		}, ArchiveNotSettled},
		{"stale snapshot", func(f *ArchiveFacts) { f.ObservedAt = archiveNow.Add(-ArchiveSnapshotMaxAge - time.Second) }, ArchiveSnapshotStale},
		{"snapshot from the future", func(f *ArchiveFacts) { f.ObservedAt = archiveNow.Add(time.Second) }, ArchiveSnapshotStale},
		{"already terminated", func(f *ArchiveFacts) { f.IsTerminated = true }, ArchiveAlreadyTerminated},
		{"still provisioning", func(f *ArchiveFacts) { f.ProvisionState = SessionProvisionProvisioning }, ArchiveProvisioning},
		{"start failed", func(f *ArchiveFacts) { f.ProvisionState = SessionProvisionFailed }, ArchiveProvisioning},
		{"orchestrator", func(f *ArchiveFacts) { f.Kind = KindOrchestrator }, ArchiveNotWorker},
	}
	for _, tc := range cases {
		facts := archiveIdleWorker()
		tc.change(&facts)
		if got := DecideArchive(facts, archiveNow); got.Reason != tc.want {
			t.Errorf("%s: reason = %q (%s), want %q", tc.name, got.Reason, got.Detail, tc.want)
		}
	}
}

// A candidate is decided again on a read taken right before the operation.
// Either condition failing, or any change since the candidate list, rejects it.
func TestRecheckArchive(t *testing.T) {
	merged := archiveMerged(archivePRURL)
	open := ArchivePR{URL: archivePRURL, State: PRStateOpen}
	draft := ArchivePR{URL: archivePRURL, State: PRStateDraft}
	otherMerged := archiveMerged(archiveOtherPRURL)
	cases := []struct {
		name      string
		candidate func(*ArchiveFacts)
		fresh     func(*ArchiveFacts)
		want      ArchiveReason
	}{
		{"unchanged worker", func(*ArchiveFacts) {}, func(*ArchiveFacts) {}, ArchiveEligible},
		{"pull requests listed in another order", archiveSet(merged, otherMerged), archiveSet(otherMerged, merged), ArchiveEligible},
		{"recheck returned another worker", func(*ArchiveFacts) {}, func(f *ArchiveFacts) { f.ID = "worker-2" }, ArchiveChanged},
		{"workspace origin changed", func(*ArchiveFacts) {}, func(f *ArchiveFacts) { f.Workspace.OriginRepository = "github://github.com/other/widgets" }, ArchiveChanged},
		{"worktree became dirty", func(*ArchiveFacts) {}, func(f *ArchiveFacts) { f.Workspace.Dirty = true }, ArchiveDirtyWorktree},
		{"workspace disappeared", func(*ArchiveFacts) {}, func(f *ArchiveFacts) { f.Workspace = nil }, ArchiveWorkspaceUnknown},
		{"worker started working", func(*ArchiveFacts) {}, func(f *ArchiveFacts) {
			f.Activity, f.Status = ActivityActive, StatusWorking
		}, ArchiveActive},
		{"worker started and finished again", func(*ArchiveFacts) {}, func(f *ArchiveFacts) {
			f.LastActivityAt = archiveNow.Add(-time.Minute)
		}, ArchiveNotSettled},
		{"worker now waits for input", func(*ArchiveFacts) {}, func(f *ArchiveFacts) {
			f.Activity, f.Status = ActivityWaitingInput, StatusNeedsInput
		}, ArchiveWaiting},
		{"pull request reopened", archiveSet(merged), archiveSet(open), ArchiveOpenPR},
		{"pull request opened after the candidate list", func(*ArchiveFacts) {}, archiveSet(open), ArchiveOpenPR},
		{"pull request turned draft", archiveSet(merged), archiveSet(draft), ArchiveDraftPR},
		{"pull request reported, not yet tracked", func(*ArchiveFacts) {}, archiveSet(ArchivePR{URL: archiveOtherPRURL}), ArchivePRStateUnknown},
		{"pull-request lookup failed on the recheck", func(*ArchiveFacts) {}, func(f *ArchiveFacts) {
			f.PRs, f.PRsComplete = nil, false
		}, ArchivePRsIncomplete},
		{"status became unverified", func(*ArchiveFacts) {}, func(f *ArchiveFacts) { f.StatusReadiness = "unavailable" }, ArchiveStatusUnverified},
		{"worker terminated meanwhile", func(*ArchiveFacts) {}, func(f *ArchiveFacts) { f.IsTerminated = true }, ArchiveAlreadyTerminated},
		{"recheck read is stale", func(*ArchiveFacts) {}, func(f *ArchiveFacts) {
			f.ObservedAt = archiveNow.Add(-ArchiveSnapshotMaxAge - time.Second)
		}, ArchiveSnapshotStale},
		{"another pull request merged meanwhile", archiveSet(merged), archiveSet(merged, otherMerged), ArchiveChanged},
		{"candidate was never eligible", archiveSet(open), archiveSet(merged), ArchiveOpenPR},
	}
	for _, tc := range cases {
		candidate, fresh := archiveIdleWorker(), archiveIdleWorker()
		tc.candidate(&candidate)
		tc.fresh(&fresh)
		if got := RecheckArchive(candidate, fresh, archiveNow); got.Reason != tc.want {
			t.Errorf("%s: reason = %q (%s), want %q", tc.name, got.Reason, got.Detail, tc.want)
		}
	}
}

func TestRecheckArchiveNamesTheReopenedPullRequest(t *testing.T) {
	candidate := archiveIdleWorker(archiveMerged(archivePRURL))
	fresh := archiveIdleWorker(ArchivePR{URL: archivePRURL, State: PRStateOpen})

	if got := RecheckArchive(candidate, fresh, archiveNow); got.Reason != ArchiveOpenPR || got.Detail != archivePRURL {
		t.Fatalf("decision = %+v, want the reopened pull request named as open", got)
	}
}
