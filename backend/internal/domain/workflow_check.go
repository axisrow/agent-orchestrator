package domain

import "time"

// WorkflowCheckState is a typed evidence decision. BLOCKED means the required
// fact is unavailable or unverified; FAIL means a known requirement failed.
type WorkflowCheckState string

const (
	// WorkflowCheckPass means the required fact was verified.
	WorkflowCheckPass WorkflowCheckState = "pass"
	// WorkflowCheckFail means a known requirement failed.
	WorkflowCheckFail WorkflowCheckState = "fail"
	// WorkflowCheckBlocked means the required evidence is missing or unverified.
	WorkflowCheckBlocked WorkflowCheckState = "blocked"
)

// WorkflowCheckSubject binds all check evidence to one immutable PR identity
// and the observed head/base, not a mutable branch name.
type WorkflowCheckSubject struct {
	Provider, Host, Repository, ProviderPRID, PRURL string
	Number                                          int
	HeadSHA, BaseSHA                                string
}

// WorkflowCheckKind identifies a reusable evidence node.
type WorkflowCheckKind string

// WorkflowCheckResult is one check node's read-only decision. Evidence IDs
// are opaque references to existing receipts, never bearer credentials.
type WorkflowCheckResult struct {
	Kind        WorkflowCheckKind
	State       WorkflowCheckState
	Reason      string
	EvidenceIDs []string
}

// WorkflowCheckSet groups independent checks for the same subject. A passing
// set is evidence only: it is not permission or a merge/enqueue intent.
type WorkflowCheckSet struct {
	Subject WorkflowCheckSubject
	// CheckedAt is the local completion time of the authoritative read, not
	// an invented provider timestamp or a reusable dispatch permission.
	CheckedAt time.Time
	Checks    []WorkflowCheckResult
}
