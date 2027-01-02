package ports

import (
	"context"
	"time"
)

// SCMMergePreviewRequest binds a fresh read-only test-merge preview to the
// requested immutable repository, provider PR identity and exact base/head.
type SCMMergePreviewRequest struct {
	PR           SCMPRRef
	RepositoryID int64
	ProviderPRID string
	HeadSHA      string
	BaseSHA      string
	TargetBranch string
	// Optional ordinary production ownership fence. Both must be supplied
	// together; previous read-only preview callers leave these zero.
	ExpectedAuthorLogin string
	ExpectedAuthorID    int64
}

// SCMMergeOwnerIdentity is the uncached provider account identity used by the
// one-shot ordinary actor. Login alone is not an immutable account ID.
type SCMMergeOwnerIdentity struct {
	Login string
	ID    int64
	Human bool
}

// SCMMergePreview is provider evidence, not merge authority or a base CAS.
type SCMMergePreview struct {
	Request       SCMMergePreviewRequest
	PreviewCommit string
	PreviewTree   string
	ObservedAt    time.Time
}

// SCMMergePreviewReader cannot mutate a pull request.
type SCMMergePreviewReader interface {
	ReadMergePreview(context.Context, SCMMergePreviewRequest) (SCMMergePreview, error)
}
