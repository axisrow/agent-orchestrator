package ports

import (
	"context"
	"errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// ErrSessionNotFound reports an observation for an unknown session id.
var ErrSessionNotFound = errors.New("session not found")

// ErrActivityProjectionContention means no signal projection committed after
// retrying concurrent session writes. The same hook payload may be retried.
var ErrActivityProjectionContention = errors.New("activity projection contention")

// SpawnConfig is the request to start a new session: which project/issue, which
// agent harness, and the branch/prompt the agent launches with.
type SpawnConfig struct {
	// ManualClaude is reserved for the explicitly authorized loopback QA task route.
	// It creates a promptless, keyboard-only generation using the normal spawn lifecycle.
	ManualClaude bool
	ProjectID    domain.ProjectID
	IssueID      domain.IssueID
	// AutomationRunID makes one scheduled occurrence idempotent across daemon
	// restarts. Ordinary interactive spawns leave this unset.
	AutomationRunID *domain.AutomationRunID
	// ClientRequestID and hash identify one optional interactive create request.
	ClientRequestID   string
	ClientRequestHash string
	// ParentSessionID identifies the AO orchestrator that requested this worker
	// through `ao spawn`. The daemon validates this reference and derives any
	// inherited settings itself; callers never supply an inherited policy.
	ParentSessionID domain.SessionID
	// TrackerProvider is the issue-tracker provider hint from the CLI's
	// --tracker-provider flag (defaults to "github"). It is used as a fallback
	// when the project's SCM origin cannot be classified by the configured
	// SCM provider. When the SCM origin resolves successfully, the resolved
	// provider takes precedence over this hint.
	TrackerProvider domain.TrackerProvider
	// IssueContext is optional pre-fetched tracker context for the task prompt.
	// Standing rules stay in SystemPrompt; issue facts belong to the user task.
	IssueContext string
	Kind         domain.SessionKind
	Harness      domain.AgentHarness
	Branch       string
	Prompt       string
	// AgentConfig overrides the resolved project/role agent config for this
	// single spawn. Empty fields keep the project defaults.
	AgentConfig AgentConfig
	// EffortOverride preserves the distinction between an omitted task override
	// and an explicit empty value meaning provider default.
	EffortOverride bool
	// AgentConfigResolved means AgentConfig already contains the fully merged
	// project/role/task settings and may intentionally clear inherited values.
	AgentConfigResolved bool
	// AgentAccountID is the provider account the agent runs under. Empty uses
	// the provider's default account.
	AgentAccountID string

	// RequestedMode is the caller's explicit session mode, or empty to let the
	// daemon resolve its default. It is validated and persisted before any
	// controller launches. A later explicit interface transition may replace that
	// controller while preserving the AO session. An unsupported explicit request
	// fails the spawn rather than falling back to the other mode.
	RequestedMode domain.SessionMode

	// RequestedOutput is the deliverable the caller asks for. Empty is the ordinary
	// task flow; artifact adds an artifact-delivery section to the worker prompt.
	RequestedOutput domain.RequestedOutput

	// ReviewOnly spawns a session that reviews a pull request without the right
	// to mutate code. It pins the session's launch policy: file-editing and push
	// tools are denied on every launch and restore, auto-review turns on, and
	// review auto-inject stays off so findings never route back as a fix loop.
	ReviewOnly bool

	// AutoReviewOff keeps automatic PR review off for the session, even when it
	// is review-only or the project turns it on by default. The QA worker uses
	// it: a QA pass must never start a code review.
	AutoReviewOff bool

	// QATargetSHA is supplied only by the QA launcher, never by public spawn requests.
	QATargetSHA string

	// DisplayName is the user-facing sidebar label. Empty falls back to the
	// session id in the read model (e.g. orchestrator sessions).
	DisplayName string
	// NameFromPrompt generates task and workspace names before launch.
	NameFromPrompt bool
	// KeepDisplayName preserves an explicit CLI/API title while naming its workspace.
	KeepDisplayName bool
	// Attachments are files pasted or dropped into the task brief. They are
	// written into the session worktree and referenced by path in the prompt so
	// the agent can read them (CLI agents receive the prompt as text and cannot
	// consume inline binary data). Any file type is accepted except for
	// explicitly blocked types (e.g., SVG for security reasons).
	Attachments []SpawnAttachment

	// Async asks for a Chat spawn that answers as soon as the session row and
	// its conversation exist, leaving the worktree and the agent controller to
	// finish in the background. Only a caller with a UI to return to should set
	// it: `ao spawn` and the tests rely on a returned session being fully live.
	// Ignored for TUI mode. Orchestrator callers serialize project-scoped
	// starts and reuse the published session while its controller is starting.
	Async bool
	// TaskPreparation is the opaque speculative-worktree token returned while
	// the desktop's New Task dialog is open. It is a hint: an absent or expired
	// token falls back to ordinary workspace creation.
	TaskPreparation domain.TaskPreparationToken

	// Claim reserves a pull request for the new session. The daemon refuses the
	// spawn before anything is created when a review-only session holds the PR,
	// or when its owner is active and the request does not allow a takeover.
	Claim *SpawnClaim

	// TargetHostID is the host identity the submitting client expects to
	// reach (the stable h_... id from GET /api/v1/identity). A daemon whose
	// identity differs refuses the spawn before anything is created, so a task
	// addressed to one AO install can never land on another. Empty skips the
	// check and keeps the previous behavior.
	TargetHostID string

	// TaskRole states what kind of work this is: implementation (default) or
	// an explicitly assigned QA task. A QA-only host refuses implementation
	// spawns before any session, workspace or agent exists. There is no
	// fallback: a refused spawn is refused, never re-routed to another host.
	TaskRole domain.TaskRole

	// Admit runs once the session row exists and before any workspace, prompt
	// or agent is built. An error fails the spawn and removes the seed row.
	Admit func(ctx context.Context, rec domain.SessionRecord) error
}

// SpawnClaim is a spawn's PR reservation. PR and NoTakeover are the request;
// URL, TakenOverFrom and DonorTerminated report what the spawn reserved.
type SpawnClaim struct {
	PR         string
	NoTakeover bool

	URL             string
	TakenOverFrom   []domain.SessionID
	DonorTerminated bool
}

// SpawnAttachment is a single file attached to a spawn request. Data holds the
// already-decoded bytes; the manager derives the on-disk filename from the
// MIME type.
type SpawnAttachment struct {
	// Ext is the file extension (including the leading dot, e.g. ".png")
	// inferred from the attachment's declared MIME type, or ".bin" for unknown types.
	Ext  string
	Data []byte
}
