package domain

import (
	"strings"
	"time"
)

// These ID types are distinct string types so they can't be swapped at a call
// site by accident.
type (
	// SessionID identifies a session.
	SessionID string
	// ProjectID identifies a project.
	ProjectID string
	// IssueID identifies a tracker issue.
	IssueID string
)

// SessionKind distinguishes a worker session from an orchestrator session.
type SessionKind string

// Session kinds.
const (
	KindWorker       SessionKind = "worker"
	KindOrchestrator SessionKind = "orchestrator"
)

// ConversationCheckpointState records which main-turn boundaries AO has
// durably observed for the hook-derived replay checkpoint. The legacy value is
// intentionally distinct: rows written before owner/event scoping may still be
// enforced by an ordinary switch, but only those text dimensions may be waived
// by explicit provider-history consent.
type ConversationCheckpointState string

// Conversation checkpoint states, from unscoped legacy data through a fully
// observed main-turn boundary.
const (
	ConversationCheckpointLegacy ConversationCheckpointState = "legacy"
	ConversationCheckpointEmpty  ConversationCheckpointState = "empty"
	// ConversationCheckpointCoordination records an AO-authored turn boundary.
	// It carries across a prompt-submit/Stop pair so provider coordination can
	// never be promoted into replay evidence, even when Stop omits the prompt.
	ConversationCheckpointCoordination ConversationCheckpointState = "coordination"
	ConversationCheckpointPrompt       ConversationCheckpointState = "prompt"
	ConversationCheckpointComplete     ConversationCheckpointState = "complete"
)

// Trusted reports whether the checkpoint was collected by the scoped
// main-turn state machine rather than inherited from pre-provenance storage.
func (s ConversationCheckpointState) Trusted() bool {
	return s == ConversationCheckpointPrompt || s == ConversationCheckpointComplete
}

// ConversationCheckpointOrigin classifies the main-turn boundary reported by
// a provider hook. Empty preserves compatibility with older hook clients.
type ConversationCheckpointOrigin string

// Conversation checkpoint origins distinguish compatibility traffic, real
// human turns, and AO-authored coordination turns.
const (
	ConversationCheckpointOriginUnknown      ConversationCheckpointOrigin = ""
	ConversationCheckpointOriginHuman        ConversationCheckpointOrigin = "human"
	ConversationCheckpointOriginCoordination ConversationCheckpointOrigin = "coordination"
)

// Valid reports whether an activity request carries a supported origin.
func (o ConversationCheckpointOrigin) Valid() bool {
	return o == ConversationCheckpointOriginUnknown ||
		o == ConversationCheckpointOriginHuman ||
		o == ConversationCheckpointOriginCoordination
}

// SessionOutputType is the durable summary of what kind of output a session
// currently owns.
type SessionOutputType string

// Session output types. PRAndArtifact is a distinct value rather than two
// independent flags: the output-kind set is small and expected to stay that
// way, so an explicit enumerated combination is simpler to persist, validate,
// and read than a bitmask or a join table.
const (
	SessionOutputNone          SessionOutputType = "none"
	SessionOutputPR            SessionOutputType = "pr"
	SessionOutputArtifact      SessionOutputType = "artifact"
	SessionOutputPRAndArtifact SessionOutputType = "pr_artifact"
)

// RequestedOutput is the deliverable a spawn asks for. Empty is the ordinary
// task flow; it does not change derived status or the Kanban column.
type RequestedOutput string

// RequestedOutputArtifact asks the agent to deliver a file in the session's
// artifact directory instead of a pull request.
const RequestedOutputArtifact RequestedOutput = "artifact"

// Valid reports whether k is empty or a known output kind.
func (k RequestedOutput) Valid() bool {
	return k == "" || k == RequestedOutputArtifact
}

// HasPR reports whether a session's output includes a claimed/observed PR.
func (t SessionOutputType) HasPR() bool {
	return t == SessionOutputPR || t == SessionOutputPRAndArtifact
}

// HasArtifact reports whether a session's output includes at least one
// artifact file.
func (t SessionOutputType) HasArtifact() bool {
	return t == SessionOutputArtifact || t == SessionOutputPRAndArtifact
}

// SessionArtifactKind is the UI-facing kind of one file artifact.
type SessionArtifactKind string

// Session artifact kinds.
const (
	SessionArtifactHTML     SessionArtifactKind = "html"
	SessionArtifactMarkdown SessionArtifactKind = "markdown"
	SessionArtifactGeneric  SessionArtifactKind = "file"
)

// SessionArtifactFile is one session-owned file discovered inside artifact_dir.
type SessionArtifactFile struct {
	Path      string              `json:"path"`
	Name      string              `json:"name"`
	Kind      SessionArtifactKind `json:"kind" enum:"html,markdown,file"`
	Size      int64               `json:"size"`
	UpdatedAt time.Time           `json:"updatedAt"`
}

// SessionArtifactVersion is one immutable snapshot of a session artifact file.
// Its content is the blob named by SHA256 in the session's version store;
// ModTime is the file's observed modification time when it was captured.
type SessionArtifactVersion struct {
	SessionID   SessionID
	Path        string
	Version     int64
	SHA256      string
	Size        int64
	ContentType string
	ModTime     time.Time
	CreatedAt   time.Time
	// Source is who wrote the version: the agent, or the user through an
	// artifact save or restore.
	Source ArtifactVersionSource
	// Harness is the agent that was running the session when the version was
	// recorded; empty for a version recorded before this was kept.
	Harness AgentHarness
	// RestoredFrom is the version number whose content a restore wrote back;
	// zero for a version that is not a restore.
	RestoredFrom int64
}

// ArtifactVersionSource names who wrote an artifact version.
type ArtifactVersionSource string

const (
	// ArtifactVersionSourceAgent marks a version the session's agent wrote.
	ArtifactVersionSourceAgent ArtifactVersionSource = "agent"
	// ArtifactVersionSourceUser marks a version saved or restored in the app.
	ArtifactVersionSourceUser ArtifactVersionSource = "user"
)

// SessionMetadata is the typed, off-status metadata for a session: operational
// handles and seed inputs used by Session Manager and reaper.
type SessionMetadata struct {
	// Permissions pins the resolved launch policy independently of future project defaults.
	Permissions PermissionMode `json:"permissions,omitempty"`

	// TaskRole records the spawn-time task role (implementation default, qa)
	// durably. ports.SpawnConfig.TaskRole is not persisted anywhere else, and
	// issue duplicate admission needs to tell a QA session row from a
	// development holder after a restart. Spawn-fixed: no UPDATE path changes it.
	TaskRole TaskRole `json:"-"`

	Branch            string `json:"branch,omitempty"`
	WorkspacePath     string `json:"workspacePath,omitempty"`
	WorkspaceRepoPath string `json:"workspaceRepoPath,omitempty"`
	DiffBaseSHA       string `json:"diffBaseSha,omitempty"`
	DiffBaseRef       string `json:"diffBaseRef,omitempty"`
	RuntimeHandleID   string `json:"runtimeHandleId,omitempty"`
	RuntimeLaunchID   string `json:"runtimeLaunchId,omitempty"`
	// RuntimeReleasedLaunchID is the launch whose terminal AO destroyed on
	// purpose while keeping the session (an agent exit), or found already gone
	// at startup. Its runtime's death is then not a crash. It names one launch,
	// so a new launch is never covered.
	RuntimeReleasedLaunchID string `json:"-"`
	AgentSessionID          string `json:"agentSessionId,omitempty"`
	// AgentSessionIDLaunchID identifies the terminal runtime generation proven to
	// own AgentSessionID. Usually that proof comes from a provider hook. A
	// coordinated Chat-to-TUI handoff may also establish it by launching the
	// target with the exact structured provider id transferred from Chat.
	AgentSessionIDLaunchID   string    `json:"-"`
	NativeIdentityObservedAt time.Time `json:"-"`
	Prompt                   string    `json:"prompt,omitempty"`
	// LatestUserPrompt is the latest real user-authored task direction observed
	// for this AO session. Internal AO coordination messages (for example an
	// agent-switch handoff request) must not replace it.
	LatestUserPrompt string `json:"latestUserPrompt,omitempty"`
	// LatestUserPromptAt is when LatestUserPrompt was submitted. It is kept as a
	// separate durable fact because SessionRecord.UpdatedAt also changes for
	// lifecycle, SCM, preview, and preference updates.
	LatestUserPromptAt time.Time `json:"-"`
	// LatestInteractionAt records deliberate direction independently of human authorship.
	LatestInteractionAt time.Time `json:"-"`
	// LatestAssistantUpdate is the latest user-facing assistant update observed
	// before any internal agent-switch coordination turn.
	LatestAssistantUpdate   string    `json:"latestAssistantUpdate,omitempty"`
	LatestAssistantUpdateAt time.Time `json:"-"`
	// ConversationCheckpointState and its owner provenance are internal replay
	// safety facts. They survive daemon restart but are not part of the session
	// presentation model.
	ConversationCheckpointState      ConversationCheckpointState `json:"-"`
	ConversationCheckpointGeneration string                      `json:"-"`
	ConversationCheckpointNativeID   string                      `json:"-"`
	ConversationCheckpointTurnID     string                      `json:"-"`
	NativeCheckpointEvidence         string                      `json:"-"`
	// ConversationCheckpointUnsettled records a scoped Stop that could not be
	// correlated with a prompt boundary. Without a provider turn identity there
	// is no collision-safe way to prove native replay crossed that boundary, so a
	// Chat handoff must fail closed until a newer canonical prompt supersedes it.
	ConversationCheckpointUnsettled bool `json:"-"`
	// NativeTranscriptPath is the read-only transcript path for the currently
	// active native agent session when its provider exposes one. Retained
	// provider-specific paths also live on AgentNativeSession records.
	NativeTranscriptPath string `json:"nativeTranscriptPath,omitempty"`
	// TurnFailure is the sanitized record of the current terminal turn's
	// unclassified failure (fork issue #498): the fact that the turn ended on
	// an error plus one read-only diagnostic outcome. Cleared by a later turn
	// boundary; never carries raw provider text.
	TurnFailure *TurnFailure `json:"turnFailure,omitempty"`
	// ClaudeActivityFacts records parent-turn and subagent hook facts for the
	// current runtime launch. It is internal native evidence, not display status.
	ClaudeActivityFacts string `json:"-"`
	// CodexActivityFacts records parent-turn and native child hook facts for the
	// current runtime launch. It is internal evidence, not display status.
	CodexActivityFacts string `json:"-"`
	// ProviderConversationID is the opaque handle a Chat driver needs to resume
	// this session's provider conversation after a restart (a Codex thread id
	// today). Normally empty for TUI sessions. It remains a distinct field from
	// AgentSessionID because most harnesses do not prove those protocol identities
	// interchangeable; the interface-transition coordinator copies one value into
	// both only after the adapter explicitly declares that equivalence.
	ProviderConversationID string `json:"providerConversationId,omitempty"`
	// ControllerGeneration is rotated each time a Chat controller is started for
	// this session. Events carrying an older generation are rejected, so a
	// controller that is dying cannot mutate the session that replaced it. Not
	// the same fence as RuntimeLaunchID, which covers terminal runtimes.
	ControllerGeneration string `json:"controllerGeneration,omitempty"`
	// PreviewURL is the browser preview target the desktop app opens for this
	// session. Set via `ao preview` (POST /sessions/{id}/preview); persisted so
	// it survives a daemon restart. Empty means no preview has been requested.
	PreviewURL string `json:"previewUrl,omitempty"`
	// PreviewRevision is a monotonic counter bumped on every `ao preview` call,
	// even when PreviewURL is unchanged. The desktop browser panel keys
	// navigation on it so a repeated `ao preview <same-url>` still refreshes.
	PreviewRevision int64 `json:"previewRevision,omitempty"`
	// Model is the agent model this session resolved to at spawn time, including
	// any per-spawn --model override. Empty means the agent's default model.
	Model string `json:"model,omitempty"`
	// Effort is the reasoning level resolved with Model at spawn time. Empty
	// means the provider default, including an explicit task-level reset. The
	// resolved value is pinned so project-default changes cannot alter resume.
	Effort string `json:"effort,omitempty"`
	// ArtifactDir is the session-owned artifact directory under AO's data dir.
	// It is outside the git workspace and is never exposed directly on the API.
	ArtifactDir string `json:"-"`
	// BrowserCapabilityVerifier is a one-way verifier for the random browser
	// capability held by this session's worker process. The bearer token itself
	// is never persisted, so reading the database cannot grant access to another
	// session. Keeping the verifier durable lets a surviving worker authenticate
	// after the desktop app or daemon restarts.
	BrowserCapabilityVerifier string `json:"-"`
	// ProviderBaseURL and ProviderModel are the gateway identity this session's
	// agent process was launched with (ANTHROPIC_BASE_URL / ANTHROPIC_MODEL as
	// resolved at launch). Written on every spawn/resume so a later gateway
	// switch can detect which running sessions would relaunch on a different
	// provider (issue #6096). Internal lifecycle facts, not user-visible state.
	ProviderBaseURL string `json:"-"`
	ProviderModel   string `json:"-"`
}

// PreviewPollSession avoids loading prompts and history for preview polling.
type PreviewPollSession struct {
	ID              SessionID
	WorkspacePath   string
	PreviewURL      string
	PreviewRevision int64
}

// SessionRecord is the persistence shape. It intentionally stores only durable
// facts: identity, agent harness, activity_state, is_terminated, and operational
// metadata. The user-facing Status is derived from these facts plus PR facts.
type SessionRecord struct {
	ID        SessionID `json:"id"`
	ProjectID ProjectID `json:"projectId,omitempty"`
	// AutomationRunID is the optional durable origin for an unattended spawn.
	// It is internal lifecycle data, not part of the session API read model.
	AutomationRunID *AutomationRunID `json:"-"`
	// AutomationLaunchCompleted is set atomically with the final lifecycle
	// commit. A seed carrying AutomationRunID alone is not proof that its
	// workspace/controller launch completed.
	AutomationLaunchCompleted bool `json:"-"`
	// ClientRequestID binds one manual task creation attempt to its durable row.
	// A retry may return this row only after ClientRequestCommitted is set.
	ClientRequestID        string       `json:"-"`
	ClientRequestHash      string       `json:"-"`
	ClientRequestCommitted bool         `json:"-"`
	IssueID                IssueID      `json:"issueId,omitempty"`
	Kind                   SessionKind  `json:"kind"`
	Harness                AgentHarness `json:"harness,omitempty"`
	// ReviewerHarness is this session's preferred reviewer. Empty delegates to
	// the project configuration.
	ReviewerHarness   ReviewerHarness `json:"reviewerHarness,omitempty" enum:"claude-code,codex,opencode-v2,pi,agy"`
	ReviewerConfig    AgentConfig     `json:"reviewerConfig,omitempty"`
	AutoReviewEnabled bool            `json:"autoReviewEnabled"`
	DisplayName       string          `json:"displayName,omitempty"`
	// Mode is the session's currently committed conversation controller. Every
	// send, restore, kill, and reaper decision dispatches from it. Only the
	// durable interface-transition coordinator may change it; the daemon default
	// never changes an existing session. Rows written before Chat mode existed
	// read back as SessionModeTUI.
	Mode     SessionMode `json:"mode" enum:"chat,tui"`
	Activity Activity    `json:"activity"`
	// FirstSignalAt is when the FIRST agent hook callback arrived for the
	// current spawn/restore: raw signal receipt, independent of the derived
	// activity state. Zero means no hook has ever reported, which deriveStatus
	// surfaces as StatusNoSignal after a grace period. Internal fact, not part
	// of the API read model.
	FirstSignalAt time.Time `json:"-"`
	IsTerminated  bool      `json:"isTerminated"`
	// HibernatedAt records that the idle Chat controller was stopped while the
	// session and conversation remain resumable. Nil means no recorded hibernation.
	HibernatedAt *time.Time `json:"hibernatedAt,omitempty"`
	// StaleBinary is set while the session's current launch still runs a
	// harness release an update has since replaced. It is derived when the row
	// is read: any later launch starts on the installed release and reads as
	// current without a write.
	StaleBinary *SessionStaleBinary `json:"staleBinary,omitempty"`
	// TerminateOnPRMerge is a user-controlled lifecycle policy. When enabled,
	// completing the session's PR set through a merge tears down the session.
	TerminateOnPRMerge bool `json:"terminateOnPrMerge"`
	AutoInjectReview   bool `json:"autoInjectReview"`
	AutoInjectCI       bool `json:"autoInjectCI"`
	// ReviewOnly marks a session spawned to review a pull request without the
	// right to mutate code. Its launch and every restore run with file-editing
	// and push tools denied, auto-review on, and review auto-inject off: review
	// findings are collected in the session's review record, never routed back
	// as a fix loop. Set at spawn; no update path can change it.
	ReviewOnly bool              `json:"reviewOnly,omitempty"`
	OutputType SessionOutputType `json:"outputType" enum:"none,pr,artifact,pr_artifact"`
	// RequestedOutput is the deliverable requested at spawn. It is fixed after
	// insertion so restore and agent switching rebuild the same worker prompt.
	RequestedOutput RequestedOutput `json:"requestedOutput,omitempty" enum:"artifact"`
	Metadata        SessionMetadata `json:"-"`
	// CleanupGeneration is a monotonic counter bumped each time the session is
	// un-terminated (spawn/restore). The terminal-resource reconciler stamps its
	// durable cleanup facts with the generation they were written for so a
	// finalize started under an earlier terminal episode cannot satisfy a later
	// one. Internal fact, not part of the API read model.
	CleanupGeneration int64      `json:"-"`
	Revision          int64      `json:"-"` // Database-owned row revision, independent of event timestamps.
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
	IsPinned          bool       `json:"isPinned"`
	PinnedAt          *time.Time `json:"pinnedAt,omitempty"`
	// IsTaskPreparation marks a hidden row that only reserves identity and a
	// speculative worktree for the New Task dialog. Claiming it clears the flag
	// before the session becomes visible; cancellation and startup reconciliation
	// delete it after reclaiming the worktree.
	IsTaskPreparation bool `json:"-"`
	// ProvisionState is how far a Chat spawn has got. A Chat spawn answers the
	// API as soon as the row and its conversation exist, so a session can be
	// visible — and receive queued messages — before its worktree and controller
	// do. Sessions written before asynchronous spawn existed read back as
	// SessionProvisionReady.
	ProvisionState SessionProvisionState `json:"provisionState,omitempty" enum:"provisioning,ready,failed"`
	// ProvisionError explains a failed start in the user's terms. It is kept on
	// the row rather than discarded with it, because the user is already looking
	// at the session by the time the start can fail.
	ProvisionError string `json:"provisionError,omitempty"`
	// ProvisionSteps is the checklist an asynchronous Chat start works through,
	// in order. It is written only by that background start, at each stage
	// boundary, and kept after the start settles. A step still running when the
	// session reads ProvisionState failed is the step that failed.
	ProvisionSteps []SessionProvisionStep `json:"provisionSteps,omitempty"`
	// ProvisionAttempts is the launch-retry supervisor's visible state: how many
	// automatic attempts have run against the retry limit, what the last failure
	// was, and when the next automatic attempt fires. Nil while no automatic
	// retry is in play. Written only by the supervisor's narrow setter.
	ProvisionAttempts *SessionProvisionAttempts `json:"provisionAttempts,omitempty"`
	// BranchNaming is set while a task's generated branch name is on the way:
	// from the start of naming until the background rename settles. Clients keep
	// the temporary branch private meanwhile. Written only by its narrow setter.
	BranchNaming bool `json:"branchNaming,omitempty"`
	// TemporaryBranch is the branch a task started on before its generated name
	// replaced it. The session keeps owning refs under it, and full-row writes
	// never put it back. Written only by the rename.
	TemporaryBranch string `json:"-"`
}

// SessionStaleBinary describes a launch left on a replaced harness release.
type SessionStaleBinary struct {
	// Version is the release now installed, which the session moves to.
	Version string `json:"version" description:"Harness release now installed; the session moves to it on its next launch."`
	// Since is when an update first left this launch on an older release.
	Since time.Time `json:"since"`
	// SwitchFailedAt is set when an automatic move to Version failed. The
	// session keeps its queued messages and waits for the user to resume it.
	SwitchFailedAt *time.Time `json:"switchFailedAt,omitempty"`
}

// SessionWaitReason says why an update that runs when sessions are idle is
// still waiting for a session.
type SessionWaitReason string

const (
	// SessionWaitWorking means the agent is taking a turn.
	SessionWaitWorking SessionWaitReason = "working"
	// SessionWaitCommand means the agent runs a command, such as a dev server.
	SessionWaitCommand SessionWaitReason = "command"
	// SessionWaitApproval means the agent waits for the user's answer.
	SessionWaitApproval SessionWaitReason = "approval"
	// SessionWaitStarting means the session is still starting.
	SessionWaitStarting SessionWaitReason = "starting"
	// SessionWaitReviewer means a reviewer runs the harness.
	SessionWaitReviewer SessionWaitReason = "reviewer"
	// SessionWaitResume means a terminal could not be started again on its own
	// conversation, so it is not stopped for the update; it waits until it ends.
	SessionWaitResume SessionWaitReason = "resume"
)

// SessionWait is one session an update waits for.
type SessionWait struct {
	SessionID SessionID         `json:"sessionId"`
	Reason    SessionWaitReason `json:"reason" enum:"working,command,approval,starting,reviewer,resume"`
}

// SessionProvisionStepID names one stage of an asynchronous Chat start.
type SessionProvisionStepID string

// Start-up stages, in the order a start runs them. A start includes only the
// stages it will actually run: a prepared worktree skips the fetch, and setup
// appears only when the project has post-create commands.
const (
	SessionProvisionStepFetch    SessionProvisionStepID = "fetch"
	SessionProvisionStepWorktree SessionProvisionStepID = "worktree"
	SessionProvisionStepSetup    SessionProvisionStepID = "setup"
	SessionProvisionStepAgent    SessionProvisionStepID = "agent"
)

// SessionProvisionStepStatus is how far one start-up stage has got.
type SessionProvisionStepStatus string

// Start-up stage statuses.
const (
	SessionProvisionStepPending SessionProvisionStepStatus = "pending"
	SessionProvisionStepRunning SessionProvisionStepStatus = "running"
	SessionProvisionStepDone    SessionProvisionStepStatus = "done"
)

// SessionProvisionStep is one row of a start's checklist.
type SessionProvisionStep struct {
	ID        SessionProvisionStepID     `json:"id" enum:"fetch,worktree,setup,agent"`
	Status    SessionProvisionStepStatus `json:"status" enum:"pending,running,done"`
	StartedAt *time.Time                 `json:"startedAt,omitempty"`
	EndedAt   *time.Time                 `json:"endedAt,omitempty"`
}

// SessionProvisionAttempts is the launch-retry supervisor's visible state:
// automatic start attempts measured against their limit, the last failure, and
// when the next automatic attempt fires. Clients render it as "attempt N of M"
// with the error and the countdown, so a transient launch failure no longer
// reads as a dead session.
type SessionProvisionAttempts struct {
	// SourceLaunchID fences an interrupted reservation from a completed PTY
	// restart whose replacement exited before acknowledging the launch.
	SourceLaunchID string `json:"sourceLaunchId,omitempty"`
	// Attempts is how many automatic attempts have been made in this episode.
	Attempts int `json:"attempts"`
	// Limit is the episode's attempt budget; the session is left for manual
	// Resume once Attempts reaches it.
	Limit int `json:"limit"`
	// LastError is the most recent failure's message, in the user's terms.
	LastError string `json:"lastError,omitempty"`
	// NextRetryAt is when the next automatic attempt fires, while one is
	// scheduled; nil while an attempt runs or the episode has closed.
	NextRetryAt *time.Time `json:"nextRetryAt,omitempty"`
	// Done closes the episode: the supervisor will not re-arm it, whatever the
	// attempt count reads. Set when the budget ran out or the failure cannot
	// succeed on a retry; absent while an episode is scheduled or running, so
	// a daemon that died mid-attempt can be picked up again.
	Done bool `json:"done,omitempty"`
	// ArchiveRequested is durable intent to stop automatic launch retries. It
	// does not certify that the runtime or workspace has been torn down; a
	// failed archive may be retried explicitly or the session resumed manually.
	ArchiveRequested bool `json:"archiveRequested,omitempty"`
}

// AcceptedCoordinationID returns the delivery witnessed by the current
// launch's checkpoint, or an empty string when there is no such evidence.
func (s SessionRecord) AcceptedCoordinationID() string {
	if s.Metadata.RuntimeLaunchID != "" &&
		s.Metadata.ConversationCheckpointState == ConversationCheckpointCoordination &&
		s.Metadata.ConversationCheckpointGeneration == s.Metadata.RuntimeLaunchID {
		return s.Metadata.ConversationCheckpointTurnID
	}
	return ""
}

// EligibleForChatHibernation is the cheap durable-fact filter. The chat service
// still checks live provider work and view leases under its controller gate.
func (s SessionRecord) EligibleForChatHibernation() bool {
	return NormalizeSessionMode(s.Mode) == SessionModeChat &&
		s.Kind != KindOrchestrator &&
		!s.IsTerminated && !s.IsTaskPreparation && s.ProvisionState.WithDefault() == SessionProvisionReady &&
		s.HibernatedAt == nil && s.Activity.State == ActivityIdle &&
		!s.Activity.LastActivityAt.IsZero() &&
		strings.TrimSpace(s.Metadata.ProviderConversationID) != ""
}

// SessionProvisionState is a session's start-up progress.
type SessionProvisionState string

// TaskPreparationToken identifies one speculative task workspace. It is opaque
// outside the session manager even though the current implementation reserves a
// session id as its value.
type TaskPreparationToken string

const (
	// SessionProvisionProvisioning means the row and its conversation exist; the
	// worktree, the agent controller, or both do not yet. Messages sent now are
	// queued and dispatched by the controller when it arrives.
	SessionProvisionProvisioning SessionProvisionState = "provisioning"
	// SessionProvisionReady means the session owns everything a spawn creates. This is
	// the zero value's meaning, so rows predating asynchronous spawn are ready.
	SessionProvisionReady SessionProvisionState = "ready"
	// SessionProvisionFailed means the start did not complete. The row, its
	// conversation, and anything queued into it survive so the user can retry.
	SessionProvisionFailed SessionProvisionState = "failed"
)

// WithDefault resolves the zero value to ready.
func (s SessionProvisionState) WithDefault() SessionProvisionState {
	if s == "" {
		return SessionProvisionReady
	}
	return s
}

// IsProvisioning reports whether the session is still being built.
func (s SessionProvisionState) IsProvisioning() bool {
	return s == SessionProvisionProvisioning
}

// IsStandalone reports whether the session has no registered project owner.
func (s SessionRecord) IsStandalone() bool { return s.ProjectID == "" }

// ManualClaudeLaunchPrefix marks daemon-issued, keyboard-only generations.
const ManualClaudeLaunchPrefix = "manual-claude-"

// IsManualClaude is a delivery restriction, never proof of runtime ownership.
func (s SessionRecord) IsManualClaude() bool {
	return strings.HasPrefix(s.Metadata.RuntimeLaunchID, ManualClaudeLaunchPrefix)
}

// RuntimeReleased reports that AO ended the current terminal launch on purpose
// and kept the session stopped. That launch's runtime is gone by design, so its
// death is not a crash; a resume starts a new launch, which this never covers.
func (s SessionRecord) RuntimeReleased() bool {
	launch := s.Metadata.RuntimeLaunchID
	return s.Activity.State == ActivityExited && launch != "" && s.Metadata.RuntimeReleasedLaunchID == launch
}

// SessionControllerOwner is the durable identity of the process/controller
// currently allowed to act for a session. Narrow lifecycle writes compare this
// snapshot before updating so stale launch work cannot mutate a replacement.
type SessionControllerOwner struct {
	Harness                AgentHarness
	Mode                   SessionMode
	IsTerminated           bool
	RuntimeLaunchID        string
	AgentSessionID         string
	AgentSessionIDLaunchID string
	ProviderConversationID string
	ControllerGeneration   string
}

// ControllerOwner returns the fields that fence process/controller ownership.
func (r SessionRecord) ControllerOwner() SessionControllerOwner {
	return SessionControllerOwner{
		Harness:                r.Harness,
		Mode:                   NormalizeSessionMode(r.Mode),
		IsTerminated:           r.IsTerminated,
		RuntimeLaunchID:        r.Metadata.RuntimeLaunchID,
		AgentSessionID:         r.Metadata.AgentSessionID,
		AgentSessionIDLaunchID: r.Metadata.AgentSessionIDLaunchID,
		ProviderConversationID: r.Metadata.ProviderConversationID,
		ControllerGeneration:   r.Metadata.ControllerGeneration,
	}
}

// LaunchClaimed reports whether a start has committed to this row, or is still
// running: the rollback of an earlier failed start must then leave it alone.
func (r SessionRecord) LaunchClaimed() bool {
	return r.ProvisionState.IsProvisioning() ||
		r.Metadata.RuntimeHandleID != "" || r.Metadata.RuntimeLaunchID != "" ||
		r.Metadata.ProviderConversationID != "" || r.Metadata.ControllerGeneration != ""
}

// WatchedCI describes checks for one explicitly watched Actions run.
type WatchedCI struct {
	URL     string    `json:"url"`
	PRURL   string    `json:"prUrl"`
	HeadSHA string    `json:"headSha"`
	Name    string    `json:"name"`
	Since   time.Time `json:"since"`
	State   string    `json:"state" enum:"pending,passing,failing,cancelled"`
}

// QAWait identifies a required acceptance pass running against a current PR head.
type QAWait struct {
	PRURL       string    `json:"prUrl"`
	RunID       string    `json:"runId"`
	QASessionID SessionID `json:"qaSessionId"`
	PRNumber    int       `json:"prNumber"`
	StartedAt   time.Time `json:"startedAt"`
}

// Session is the read-model returned across the API boundary: a SessionRecord
// plus derived display facts. None of Status, SCMStatus, or KanbanColumn is
// persisted.
type Session struct {
	WorkerWaits []WorkerWait `json:"workerWaits,omitempty"`
	SessionRecord
	WatchedCI         *WatchedCI `json:"watchedCI,omitempty"`
	StackMergeGateURL string     `json:"stackMergeGateUrl,omitempty"`
	QAWaitUnavailable bool       `json:"qaWaitUnavailable,omitempty"`
	QAWait            *QAWait    `json:"qaWait,omitempty"`
	// WorkspaceCleanup is a durable teardown fact for the current generation.
	WorkspaceCleanup WorkspaceDisposition `json:"workspaceCleanup,omitempty" enum:"pending,removed,preserved_dirty,failed,not_applicable"`
	// StatusReadiness describes startup verification, never a persisted status.
	// Clients must withhold activity labels until ready; unavailable permits retry.
	StatusReadiness string `json:"statusReadiness" enum:"checking,ready,unavailable"`
	// ChatProviderPreserved is a live-controller observation, never stored.
	// False also covers recovery/unknown ownership; callers must not infer safety.
	ChatProviderPreserved bool `json:"chatProviderPreserved"`
	// LastTurnError is the latest failed Chat turn's provider error, derived at read time.
	// Any newer non-withdrawn turn clears it. An unreadable turn is unknown, not success.
	LastTurnError string        `json:"lastTurnError,omitempty" description:"Error of the session's latest Chat turn when that turn failed; absent once a newer turn starts. Best effort: also absent when the turn could not be read, so its absence does not prove the latest turn succeeded."`
	Status        SessionStatus `json:"status" enum:"working,pr_open,draft,ci_failed,waiting_for_ci,review_pending,merge_blocked,changes_requested,commented,approved,mergeable,merged,needs_input,exited,idle,terminated,no_signal,unknown_error"`
	SCMStatus     SessionStatus `json:"scmStatus,omitempty" enum:"pr_open,draft,ci_failed,review_pending,merge_blocked,changes_requested,commented,approved,mergeable,merged"`
	// QuotaResetState describes the reset clock for a current usage-limit stop.
	// Elapsed time alone never confirms capacity or starts a new turn.
	QuotaResetState string `json:"quotaResetState,omitempty" enum:"unknown,scheduled,elapsed_unconfirmed"`
	// KanbanColumn is where the session sits in its delivery lifecycle and
	// which loop is turning it: an AO-driven one (validating) or the
	// review-feedback loop whose next turn is a person's (needs_review). It is
	// derived independently of Status and, like it, is never persisted.
	KanbanColumn KanbanColumn `json:"kanbanColumn" enum:"building,validating,needs_review,ready,archive"`
	// DisplayStatus is the short phrase to render inside that column: the most
	// important current fact about the session at the stage it sits in. It is
	// derived after the column, from the facts that column reads, and ships in
	// renderable form so clients print it without a mapping table of their own.
	DisplayStatus DisplayStatus `json:"displayStatus" enum:"Working,Blocked,Exited,No signal,Interrupted,Awaiting PR,Fixing CI failures,Addressing comments,Needs review,Review scheduled,Reviewing,Review failed,Review pending,Draft,Waiting for CI,CI failing,Commented,Changes requested,Needs human review,Mergeable,Approved,Merged,Closed without merge,Terminated"`
	// TurnStalled reports whether the session's in-progress turn has gone
	// quiet: the activity state is active, but no sign of life — a
	// conversation write, a hook fact, or an activity transition — has been
	// observed for the stall threshold (AO_TURN_STALL_AFTER, default 10
	// minutes). Derived at read time and never persisted; it only informs
	// display and never mutates the activity state.
	TurnStalled bool `json:"turnStalled"`
	// TurnSilentForMs is how long the current turn has shown no signs of life,
	// in milliseconds. Zero when the turn is live, not active, or unknown.
	TurnSilentForMs int64 `json:"turnSilentForMs,omitempty"`
	// TurnToolInflightName names the tool call currently in flight: a
	// pre-tool-use hook whose matching post has not arrived. A turn blocked on
	// that call is working, not silent, so TurnStalled stays false while it
	// runs and the UI shows this call's elapsed time instead of the "no signs
	// of life" warning (#344). Read-time derived, never persisted.
	TurnToolInflightName string `json:"turnToolInflightName,omitempty"`
	// TurnToolInflightForMs is how long that call has been executing, in
	// milliseconds. Zero when no call is in flight.
	TurnToolInflightForMs int64                 `json:"turnToolInflightForMs,omitempty"`
	TerminalHandleID      string                `json:"terminalHandleId,omitempty"`
	ArtifactFiles         []SessionArtifactFile `json:"-"`
	ActiveAgentSwitch     *AgentSwitch          `json:"-"`
	// PRs are the session's attributed pull requests (one session can own many).
	// They feed status derivation and are surfaced on the API read model. Not
	// serialized here: the HTTP boundary maps them to the curated wire shape.
	PRs []PRFacts `json:"-"`
}

// LastEventAt is when something a person would notice last happened to the
// session: an activity-state transition (started, finished, waiting, exited),
// a PR lifecycle change, a CI result change, or a review submission. Mobile
// orders its workers list by it.
//
// It is derived at read time from durable fact timestamps and never stored.
// Deliberately not UpdatedAt: that advances on metadata writes and PR polls,
// so a busy session would keep floating to the top without anything changing.
func (s Session) LastEventAt() time.Time {
	latest := s.CreatedAt
	consider := func(t time.Time) {
		if t.After(latest) {
			latest = t
		}
	}
	consider(s.Activity.LastActivityAt)
	for _, pr := range s.PRs {
		consider(pr.StateChangedAt)
		consider(pr.CIChangedAt)
		consider(pr.LastReviewAt)
	}
	return latest
}
