package session

import "context"

// CommitExists reports whether rev resolves to a commit of the checkout at
// root.
func (s *Service) CommitExists(ctx context.Context, root, rev string) bool {
	return gitCommitExists(ctx, root, rev)
}
