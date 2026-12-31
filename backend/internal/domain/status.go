package domain

// SessionStatus is the single-word DISPLAY status the dashboard renders. It is
// derived from persisted session facts plus PR facts and is never stored.
type SessionStatus string

// The display statuses the dashboard renders.
const (
	StatusWorking       SessionStatus = "working"
	StatusPROpen        SessionStatus = "pr_open"
	StatusDraft         SessionStatus = "draft"
	StatusCIFailed      SessionStatus = "ci_failed"
	StatusReviewPending SessionStatus = "review_pending"
	// StatusMergeBlocked marks an open PR whose merge is gated (required review
	// not submitted, or the provider reports the merge blocked). Kept distinct
	// from StatusMergeable so gated PRs never render with the ready tone.
	StatusMergeBlocked     SessionStatus = "merge_blocked"
	StatusChangesRequested SessionStatus = "changes_requested"
	// StatusCommented marks a pull request with an unresolved comment
	// thread from a review that did not formally request changes.
	StatusCommented  SessionStatus = "commented"
	StatusApproved   SessionStatus = "approved"
	StatusMergeable  SessionStatus = "mergeable"
	StatusMerged     SessionStatus = "merged"
	StatusNeedsInput SessionStatus = "needs_input"
	StatusExited     SessionStatus = "exited"
	StatusIdle       SessionStatus = "idle"
	StatusTerminated SessionStatus = "terminated"
	// StatusNoSignal marks a live session whose agent has never delivered a
	// hook callback for the current spawn/restore: AO cannot tell whether the
	// agent is working or stuck (broken hook pipeline, blocked interactive
	// prompt). Rendered instead of a confident idle.
	StatusNoSignal SessionStatus = "no_signal"
	// StatusUnknownError marks a session whose latest terminal turn ended on
	// an error no classifier recognized (fork issue #498): a confirmed
	// failure rendered instead of a clean idle, with its one read-only
	// diagnostic recorded beside it. A verified later successful turn clears
	// it. It changes no automation semantics: the session still reads idle to
	// senders.
	StatusUnknownError SessionStatus = "unknown_error"
)
