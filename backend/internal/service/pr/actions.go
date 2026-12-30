package pr

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// ActionManager is the controller-facing contract for guarded PR mutations
// and PR identity resolution.
type ActionManager interface {
	GetIdentity(ctx context.Context, prID string) (Identity, error)
	MarkReady(ctx context.Context, request ReadyRequest) error
	Passport(ctx context.Context, prID, prURL string) (domain.PRPassport, error)
	Merge(ctx context.Context, request MergeRequest) (MergeResult, error)
	ResolveComments(ctx context.Context, prID string, commentIDs []string) (ResolveResult, error)
	// Retarget points one open pull request stacked on a merged branch at the
	// repository's default branch.
	Retarget(ctx context.Context, request RetargetRequest) (RetargetResult, error)
	// DefaultBranch reads the tracked PR repository's default branch.
	DefaultBranch(ctx context.Context, prID, prURL string) (string, error)
}

// Identity is the tracked pull request identity a caller needs to observe
// before mutating: the number, its provider URL, and the tracked head SHA.
type Identity struct {
	Number  int
	URL     string
	HeadSHA string
}

// ReadyRequest pins an explicit ready-for-review action to the displayed head.
type ReadyRequest struct {
	PRID            string
	PRURL           string
	ExpectedHeadSHA string
}

// MergeRequest identifies the tracked PR and pins the mutation to the exact
// head the user saw when they clicked Merge.
type MergeRequest struct {
	PRID            string
	PRURL           string
	ExpectedHeadSHA string
}

// MergeResult is the successful outcome of a PR merge. Retargetable lists the
// open pull requests still stacked on the merged branch, by number, so the
// card can offer pointing them at the default branch.
type MergeResult struct {
	PRNumber       int
	Method         string
	State          domain.PRState
	MergeCommitSHA string
	StateChangedAt time.Time
	Retargetable   []int
}

// RetargetRequest asks to point Child, an open pull request stacked on the
// tracked PR's head branch, at the repository's default branch.
type RetargetRequest struct {
	PRID  string
	PRURL string
	Child int
}

// RetargetResult is the successful outcome of a retarget.
type RetargetResult struct {
	Child          int
	Base           string
	StateChangedAt time.Time
}

// ResolveResult is the successful outcome of a resolve-comments operation.
type ResolveResult struct {
	Resolved int
}
