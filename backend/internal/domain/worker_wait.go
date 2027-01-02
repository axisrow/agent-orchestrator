package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// WorkerWait describes a durable interruption. ID correlates the session
// projection with its inbox entry, never with an approval capability.
type WorkerWait struct {
	ID          string            `json:"id"`
	Reason      SessionWaitReason `json:"reason" enum:"approval,user_input,instruction,quota,unknown,ci,reviewer,dependency"`
	Unblocker   string            `json:"unblocker" enum:"owner,system,reviewer,unknown"`
	Description string            `json:"description"`
	StartedAt   time.Time         `json:"startedAt"`
	State       string            `json:"state" enum:"pending,resolved"`
}

// These reasons describe what a worker needs before it can continue.
const (
	SessionWaitQuestion    SessionWaitReason = "user_input"
	SessionWaitInstruction SessionWaitReason = "instruction"
	SessionWaitQuota       SessionWaitReason = "quota"
	SessionWaitUnknown     SessionWaitReason = "unknown"
	SessionWaitCI          SessionWaitReason = "ci"
	SessionWaitDependency  SessionWaitReason = "dependency"
)

// NewWorkerWait only exposes fixed copy. Native ids, tool payloads, and
// transcript text are never safe descriptions or public correlation ids.
func NewWorkerWait(id SessionID, reason SessionWaitReason, at time.Time, operation string) WorkerWait {
	w := WorkerWait{Reason: reason, StartedAt: at.UTC(), State: "pending"}
	switch reason {
	case SessionWaitApproval:
		w.Unblocker, w.Description = "owner", "Review the pending permission request in the session."
	case SessionWaitQuestion:
		w.Unblocker, w.Description = "owner", "Answer the pending question in the session."
	case SessionWaitInstruction:
		w.Unblocker, w.Description = "owner", "Waiting for the next instruction."
	case SessionWaitQuota:
		w.Unblocker, w.Description = "system", "Waiting for confirmed provider capacity."
	case SessionWaitCI:
		w.Unblocker, w.Description = "system", "Waiting for the watched CI check."
	case SessionWaitReviewer:
		w.Unblocker, w.Description = "reviewer", "Waiting for the required QA review."
	case SessionWaitDependency:
		w.Unblocker, w.Description = "system", "Waiting for the prerequisite pull request to merge."
	default:
		w.Reason, w.Unblocker, w.Description = SessionWaitUnknown, "unknown", "Inspect the session. The blocker is unknown."
	}
	w.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%s/%s/%q", id, w.Reason, w.StartedAt.Format(time.RFC3339Nano), operation))))
	return w
}

// ActivityWait uses the persisted hook state, never a display label or age.
func (s SessionRecord) ActivityWait() (WorkerWait, bool) {
	if s.IsTerminated || s.HibernatedAt != nil || !s.Activity.State.NeedsInput() {
		return WorkerWait{}, false
	}
	reason := SessionWaitInstruction
	if s.Activity.State == ActivityBlocked {
		reason = SessionWaitApproval
	} else if failure := s.Metadata.TurnFailure; failure != nil {
		reason = SessionWaitUnknown
		if failure.Reason == TurnRefusalUsageLimit || failure.Reason == TurnRefusalRateLimit {
			reason = SessionWaitQuota
		}
	}
	return NewWorkerWait(s.ID, reason, s.Activity.LastActivityAt, s.Metadata.RuntimeLaunchID), true
}

// SourceKey is the durable inbox deduplication key.
func (w WorkerWait) SourceKey() string { return "worker-wait:" + string(w.Reason) + ":" + w.ID }

// WorkerWait reconstructs safe historical data without exposing source keys.
func (n NotificationRecord) WorkerWait() *WorkerWait {
	if n.Type != NotificationNeedsInput {
		return nil
	}
	key, ok := strings.CutPrefix(n.SourceKey, "worker-wait:")
	reason, id, found := strings.Cut(key, ":")
	if !ok || !found || len(id) != sha256.Size*2 {
		return nil
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil
	}
	w := NewWorkerWait(n.SessionID, SessionWaitReason(reason), n.CreatedAt, "")
	w.ID = id
	if n.Resolved() {
		w.State = "resolved"
	}
	return &w
}
