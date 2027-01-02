package domain

import "time"

// BatchIntakeItemID identifies one durable item of a submitted batch plan.
type BatchIntakeItemID string

// BatchIntakeStatus is the durable lifecycle of one batch item.
type BatchIntakeStatus string

const (
	// BatchIntakePending is waiting to be claimed for dispatch.
	BatchIntakePending BatchIntakeStatus = "pending"
	// BatchIntakeClaimed is leased for dispatch and not yet resolved.
	BatchIntakeClaimed BatchIntakeStatus = "claimed"
	// BatchIntakeDone resolved successfully with its confirmed session.
	BatchIntakeDone BatchIntakeStatus = "done"
	// BatchIntakeFailed resolved terminally without a session.
	BatchIntakeFailed BatchIntakeStatus = "failed"
)

// BatchIntakePlanFacts is the owner-approved plan scope persisted together
// with one intake row by the already authorized submission. Rows without
// facts (legacy or forged) are refused with legacy_missing_scope instead of
// trusting a late API request.
type BatchIntakePlanFacts struct {
	Repository     string           `json:"repository"`
	Revision       string           `json:"revision"`
	Harness        string           `json:"harness"`
	Provider       string           `json:"provider"`
	Account        string           `json:"account"`
	AllowedHosts   []string         `json:"allowedHosts"`
	Needs          []TaskDependency `json:"needs"`
	SpawnIssue     string           `json:"spawnIssue"`
	Worktree       string           `json:"worktree"`
	Heavy          bool             `json:"heavy"`
	UnknownOutcome bool             `json:"unknownOutcome"`
}

// BatchIntakeItem is one durable item of an accepted batch spawn plan.
// BatchID is the stable group identity handed back to the submitting client;
// SpawnClientRequestID makes re-submission of the same plan idempotent.
type BatchIntakeItem struct {
	ID                   BatchIntakeItemID     `json:"id"`
	BatchID              string                `json:"batchId"`
	ProjectID            ProjectID             `json:"projectId"`
	SpawnClientRequestID string                `json:"spawnClientRequestId"`
	Prompt               string                `json:"prompt"`
	SessionID            *SessionID            `json:"sessionId,omitempty"`
	Status               BatchIntakeStatus     `json:"status"`
	AttemptCount         int64                 `json:"attemptCount"`
	ClaimedAt            *time.Time            `json:"claimedAt,omitempty"`
	LeaseExpiresAt       *time.Time            `json:"leaseExpiresAt,omitempty"`
	FinishedAt           *time.Time            `json:"finishedAt,omitempty"`
	ErrorMessage         string                `json:"errorMessage,omitempty"`
	CreatedAt            time.Time             `json:"createdAt"`
	UpdatedAt            time.Time             `json:"updatedAt"`
	Plan                 *BatchIntakePlanFacts `json:"plan,omitempty"`
}

// BatchIntakeRollup is the read-time per-status count of one batch.
type BatchIntakeRollup struct {
	Pending int64 `json:"pending"`
	Claimed int64 `json:"claimed"`
	Done    int64 `json:"done"`
	Failed  int64 `json:"failed"`
}
