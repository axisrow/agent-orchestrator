package domain

import (
	"slices"
	"time"
)

const (
	// ArchiveIdleSettle is how long a worker must read idle before that reading
	// counts. It exceeds the no-signal grace and two SCM observer ticks, so a
	// fresh spawn, a worker that never reported and a turn that just ended are
	// never read as finished.
	ArchiveIdleSettle = 2 * time.Minute
	// ArchiveSnapshotMaxAge is how old a read may be when it is decided on.
	ArchiveSnapshotMaxAge = 30 * time.Second
)

// ArchiveFacts is one worker as the archive guard reads it: its session row
// and every pull request associated with it.
type ArchiveFacts struct {
	ID              string
	Kind            SessionKind
	Activity        ActivityState
	LastActivityAt  time.Time
	Status          SessionStatus
	StatusReadiness string
	IsTerminated    bool
	ProvisionState  SessionProvisionState
	// LastUserPromptAt is zero for a session started with an empty prompt.
	LastUserPromptAt time.Time
	// ObservedAt is when the session row was read; the pull requests were read
	// at or after it.
	ObservedAt time.Time
	// PRsComplete is false when the pull-request lookup failed or is partial,
	// which leaves PRs no evidence of anything.
	PRsComplete bool
	PRs         []ArchivePR
}

// ArchivePR is one pull request associated with a worker. A reopened pull
// request reads open; a state outside the four known ones is unknown.
type ArchivePR struct {
	URL   string
	State PRState
}

// ArchiveReason is why a worker is or is not eligible for archiving.
// ArchiveEligible is the only one that permits it.
type ArchiveReason string

// Archive decisions. Every reason but ArchiveEligible is a skip.
const (
	ArchiveEligible          ArchiveReason = "eligible"
	ArchiveNotWorker         ArchiveReason = "not_worker"
	ArchiveAlreadyTerminated ArchiveReason = "already_terminated"
	ArchiveProvisioning      ArchiveReason = "provisioning"
	ArchiveStatusUnverified  ArchiveReason = "status_unverified"
	ArchiveActive            ArchiveReason = "active"
	ArchiveWaiting           ArchiveReason = "waiting"
	ArchiveExited            ArchiveReason = "exited"
	ArchiveNoSignal          ArchiveReason = "no_signal"
	ArchiveTurnFailed        ArchiveReason = "turn_failed"
	ArchiveNoPrompt          ArchiveReason = "no_prompt"
	ArchiveNotSettled        ArchiveReason = "not_settled"
	ArchiveSnapshotStale     ArchiveReason = "snapshot_stale"
	ArchivePRsIncomplete     ArchiveReason = "prs_incomplete"
	ArchiveOpenPR            ArchiveReason = "open_pr"
	ArchiveDraftPR           ArchiveReason = "draft_pr"
	ArchivePRStateUnknown    ArchiveReason = "pr_state_unknown"
	ArchiveChanged           ArchiveReason = "changed"
	ArchiveUnknown           ArchiveReason = "unknown"
)

// ArchiveDecision is the guard's verdict on one worker.
type ArchiveDecision struct {
	Reason ArchiveReason
	// Detail names the fact that decided, such as an open pull request's URL.
	Detail string
}

// Eligible reports whether the decision permits archiving.
func (d ArchiveDecision) Eligible() bool { return d.Reason == ArchiveEligible }

// DecideArchive reports whether a worker may be archived on one read. It is
// eligible only when the worker is confirmed idle and no associated pull
// request is open; anything unknown, incomplete or stale is a skip.
func DecideArchive(f ArchiveFacts, now time.Time) ArchiveDecision {
	switch {
	case f.ID == "", f.Kind == "", f.Activity == "", f.Status == "", f.StatusReadiness == "",
		f.LastActivityAt.IsZero(), f.ObservedAt.IsZero():
		return ArchiveDecision{Reason: ArchiveUnknown}
	case f.Kind != KindWorker:
		return ArchiveDecision{Reason: ArchiveNotWorker, Detail: "kind=" + string(f.Kind)}
	case f.IsTerminated, f.Status == StatusTerminated:
		return ArchiveDecision{Reason: ArchiveAlreadyTerminated}
	case f.ProvisionState.WithDefault() != SessionProvisionReady:
		return ArchiveDecision{Reason: ArchiveProvisioning, Detail: "provisionState=" + string(f.ProvisionState)}
	case f.StatusReadiness != "ready":
		return ArchiveDecision{Reason: ArchiveStatusUnverified, Detail: "statusReadiness=" + f.StatusReadiness}
	case f.Activity != ActivityIdle:
		return ArchiveDecision{Reason: archiveAwayReason(f.Activity), Detail: "activity=" + string(f.Activity)}
	}
	switch f.Status {
	case StatusNoSignal:
		return ArchiveDecision{Reason: ArchiveNoSignal}
	case StatusUnknownError:
		return ArchiveDecision{Reason: ArchiveTurnFailed}
	case StatusIdle, StatusPROpen, StatusDraft, StatusCIFailed, StatusReviewPending, StatusMergeBlocked,
		StatusChangesRequested, StatusCommented, StatusApproved, StatusMergeable, StatusMerged:
	default:
		return ArchiveDecision{Reason: ArchiveUnknown, Detail: "status=" + string(f.Status)}
	}
	switch {
	case f.LastUserPromptAt.IsZero():
		return ArchiveDecision{Reason: ArchiveNoPrompt}
	case now.Sub(f.LastActivityAt) < ArchiveIdleSettle:
		return ArchiveDecision{Reason: ArchiveNotSettled, Detail: "idle for " + now.Sub(f.LastActivityAt).Round(time.Second).String()}
	case now.Sub(f.ObservedAt) < 0 || now.Sub(f.ObservedAt) > ArchiveSnapshotMaxAge:
		return ArchiveDecision{Reason: ArchiveSnapshotStale}
	case !f.PRsComplete:
		return ArchiveDecision{Reason: ArchivePRsIncomplete}
	}
	for _, pr := range f.PRs {
		switch pr.State {
		case PRStateMerged, PRStateClosed:
		case PRStateOpen:
			return ArchiveDecision{Reason: ArchiveOpenPR, Detail: pr.URL}
		case PRStateDraft:
			return ArchiveDecision{Reason: ArchiveDraftPR, Detail: pr.URL}
		default:
			return ArchiveDecision{Reason: ArchivePRStateUnknown, Detail: pr.URL}
		}
	}
	return ArchiveDecision{Reason: ArchiveEligible}
}

// RecheckArchive decides a candidate on a second read taken right before the
// operation. The candidate is rejected when the fresh read fails either
// condition or shows any change since the candidate list was produced.
func RecheckArchive(candidate, fresh ArchiveFacts, now time.Time) ArchiveDecision {
	if decision := DecideArchive(candidate, candidate.ObservedAt); !decision.Eligible() {
		return decision
	}
	decision := DecideArchive(fresh, now)
	if !decision.Eligible() {
		return decision
	}
	if !sameArchiveState(candidate, fresh) {
		return ArchiveDecision{Reason: ArchiveChanged, Detail: "state changed since the candidate list"}
	}
	return decision
}

// archiveAwayReason is why an activity state other than idle is not idle.
func archiveAwayReason(activity ActivityState) ArchiveReason {
	switch activity {
	case ActivityActive:
		return ArchiveActive
	case ActivityWaitingInput, ActivityBlocked:
		return ArchiveWaiting
	case ActivityExited:
		return ArchiveExited
	}
	return ArchiveUnknown
}

// sameArchiveState reports whether two reads show the same activity and pull
// request state, in either order.
func sameArchiveState(a, b ArchiveFacts) bool {
	return a.Kind == b.Kind && a.Activity == b.Activity && a.LastActivityAt.Equal(b.LastActivityAt) &&
		a.Status == b.Status && a.StatusReadiness == b.StatusReadiness && a.IsTerminated == b.IsTerminated &&
		a.ProvisionState == b.ProvisionState && a.LastUserPromptAt.Equal(b.LastUserPromptAt) &&
		slices.Equal(archivePRStates(a.PRs), archivePRStates(b.PRs))
}

func archivePRStates(prs []ArchivePR) []string {
	out := make([]string, len(prs))
	for i, pr := range prs {
		out[i] = pr.URL + " " + string(pr.State)
	}
	slices.Sort(out)
	return out
}
