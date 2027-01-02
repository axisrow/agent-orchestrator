package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/envfilter"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
)

const cancelInterruptDelay = 150 * time.Millisecond

const defaultReviewerInitialDelay = 500 * time.Millisecond

const reviewerTaskMessagePrefix = "Read and follow the AO review task in `"

// EnvRunFile points reviewer-local AO CLI calls at the live daemon run-file.
const EnvRunFile = "AO_RUN_FILE"

// EnvAOCommandWarning records a failed login-shell re-pin when the launch
// environment already has a pinned AO command.
const EnvAOCommandWarning = "AO_REVIEW_AO_COMMAND_WARNING"

// Launcher spawns, re-notifies, and probes a reviewer over a worker's worktree.
// It is the side of the engine that talks to the reviewer registry and runtime;
// the engine owns the orchestration and persistence.
type Launcher interface {
	// InterfaceMode reports the durable surface Spawn and RestoreTerminal will use.
	InterfaceMode(harness domain.ReviewerHarness) domain.ReviewerInterfaceMode
	// Preflight checks whether the reviewer for the given harness is available
	// to run (binary on PATH, etc.) without starting a runtime pane. It runs
	// only when a reviewer launch is actually required, after ReviewRun rows
	// have been created. On failure the engine's Trigger() calls failRuns() to
	// mark those rows as failed, matching the existing Spawn failure semantics.
	Preflight(ctx context.Context, harness domain.ReviewerHarness, workspacePath string, mode ...domain.ReviewerInterfaceMode) error
	// live pane (stable per worker, reused across passes) plus any native agent
	// session id known at launch time.
	Spawn(ctx context.Context, spec LaunchSpec) (LaunchResult, error)
	// RestoreTerminal launches an idle reviewer pane for a worker that already
	// has review history, without creating or starting a new review run.
	RestoreTerminal(ctx context.Context, spec LaunchSpec) (LaunchResult, error)
	// Notify asks an already-running reviewer pane to review a new commit.
	Notify(ctx context.Context, handleID string, spec LaunchSpec) error
	// Message writes free-form text into an already-running reviewer pane,
	// submitted — the same surface as typing in the desktop reviewer tab. It
	// carries no review-task semantics: it is a person's continuation request.
	Message(ctx context.Context, handleID, message string) error
	// Alive reports whether the exact reviewer process is still running.
	Alive(ctx context.Context, handleID, launchID string) (bool, error)
	// Reusable reports whether the harness accepts another review task in its
	// existing TUI. Reviewers with launch-fixed context return false.
	Reusable(harness domain.ReviewerHarness) bool
	// Cancel interrupts reviewer work while keeping its Chat or terminal alive.
	Cancel(ctx context.Context, handleID string, harness domain.ReviewerHarness) error
	// Destroy tears down a reviewer pane entirely. This is used when the owning
	// worker session itself is torn down, not for user-facing review cancellation.
	Destroy(ctx context.Context, handleID string) error
}

// LaunchSpec is the engine's request to (re)launch a reviewer for one pass.
type LaunchSpec struct {
	// Standalone is set only for an independent review of an immutable diff.
	Standalone      *StandaloneTarget
	RunID           string
	BatchID         string
	ReviewSessionID string
	LaunchID        string
	WorkerID        domain.SessionID
	ProjectID       domain.ProjectID
	ProjectEnv      map[string]string
	Harness         domain.ReviewerHarness
	AgentConfig     domain.AgentConfig
	WorkspacePath   string
	AgentSessionID  string
	// ProviderConversationID is the typed Chat driver's stable conversation id.
	// Terminal reviewers continue to use AgentSessionID.
	ProviderConversationID string
	RequireNativeHistory   bool
	PreviousRuns           []domain.ReviewRun
	PRURL                  string
	TargetSHA              string
	ReviewQueue            []ports.ReviewTask
	ReviewIndex            int
	InterfaceMode          domain.ReviewerInterfaceMode
	// DeferInitialMessage starts the reviewer without dispatching its review
	// prompt. The engine uses this while replacing a live reviewer so the old
	// process can be stopped before the replacement receives executable work.
	DeferInitialMessage bool
}

// LaunchResult is the terminal/runtime state created by a reviewer launch.
type LaunchResult struct {
	HandleID       string
	LaunchID       string
	AgentSessionID string
	// NativeResumed reports whether the launch resumed the provider-native
	// conversation instead of falling back to a fresh reviewer process.
	NativeResumed bool
}

// ReviewerChatStart is the transport-neutral typed reviewer launch request.
type ReviewerChatStart struct {
	BatchID                string
	ReviewID               string
	WorkerID               domain.SessionID
	ProjectID              domain.ProjectID
	Harness                domain.AgentHarness
	Model                  string
	Effort                 string
	DataDir                string
	WorkspacePath          string
	Env                    map[string]string
	Prompt                 string
	SystemPrompt           string
	ProviderConversationID string
}

// ReviewerChatController is the narrow bridge from the review engine to the
// typed Chat service. It deliberately excludes HTTP and renderer concerns.
type ReviewerChatController interface {
	SupportsReviewChat(domain.AgentHarness) bool
	PreflightReviewChat(context.Context, domain.AgentHarness) error
	StartReviewChat(context.Context, ReviewerChatStart) (string, error)
	RestoreReviewChat(context.Context, ReviewerChatStart) (string, error)
	SendReviewChat(context.Context, string, string, string) error
	ReviewChatAlive(string) bool
	InterruptReviewChat(context.Context, string) error
	StopReviewChat(context.Context, string) error
}

const reviewerChatHandlePrefix = "review-chat:"

// reviewerRuntime is the runtime surface the launcher needs: create a pane,
// inject a message into a running pane, and probe liveness. The tmux runtime
// satisfies it.
type reviewerRuntime interface {
	Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error)
	Destroy(ctx context.Context, handle ports.RuntimeHandle) error
	Interrupt(ctx context.Context, handle ports.RuntimeHandle) error
	SendInput(ctx context.Context, handle ports.RuntimeHandle, input string) error
	IsChildAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error)
	IsExactSupervisedProcessAlive(ctx context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error)
	HasSupervisedProcessRecord(ctx context.Context, handle ports.RuntimeHandle) (bool, error)
	SendMessage(ctx context.Context, handle ports.RuntimeHandle, message string) error
	GetOutput(ctx context.Context, handle ports.RuntimeHandle, lines int) (string, error)
}

// agentLauncher resolves a reviewer adapter from the registry and drives the
// runtime. The reviewer reuses the worker's worktree (a fresh session worktree
// would branch off the default branch and so would not contain the PR changes).
type agentLauncher struct {
	endpoints  *harnessendpoint.Store
	codexProxy agentlaunch.CodexProxy
	reviewers  ports.ReviewerResolver
	runtime    reviewerRuntime
	dataDir    string
	runFile    string
	auth       agentAuthResolver
	executable func() (string, error)
	chat       ReviewerChatController
}

type preLaunchReviewer interface {
	PreLaunch(ctx context.Context, inv ports.ReviewInvocation) error
}

type preflightReviewer interface {
	ReviewPreflight(ctx context.Context, workspacePath string) error
}

type agentAuthResolver interface {
	AuthStatus(ctx context.Context, harness domain.ReviewerHarness) (ports.AgentAuthStatus, bool, error)
}

// LauncherOption configures reviewer launcher behavior.
type LauncherOption func(*agentLauncher)

// WithEndpoints enables the host default for project reviewers only.
func WithEndpoints(endpoints *harnessendpoint.Store) LauncherOption {
	return func(l *agentLauncher) { l.endpoints = endpoints }
}

func (l *agentLauncher) applyEndpoint(ctx context.Context, spec LaunchSpec, env map[string]string) error {
	// A direct pin deliberately sets the URL to the empty string.
	if _, pinned := env["ANTHROPIC_BASE_URL"]; pinned || spec.Standalone != nil || spec.Harness != domain.ReviewerClaudeCode || !harnessendpoint.UsesHostDefault("", string(spec.ProjectID), nil, env) {
		return nil
	}
	overlay, err := l.endpoints.Env(ctx, string(spec.Harness), spec.AgentConfig.Model, spec.AgentConfig.Effort)
	if err != nil {
		return err
	}
	for k, v := range overlay {
		env[k] = v
	}
	return nil
}

// WithCodexProxy applies only to the reviewer running the Codex harness.
func WithCodexProxy(proxy agentlaunch.CodexProxy) LauncherOption {
	return func(l *agentLauncher) { l.codexProxy = proxy }
}

// WithReviewerChat enables typed reviewer conversations for supporting
// adapters. A nil controller intentionally keeps every reviewer on TUI.
func WithReviewerChat(chat ReviewerChatController) LauncherOption {
	return func(l *agentLauncher) { l.chat = chat }
}

// WithAgentAuth lets reviewer preflight reuse the agent auth catalog for the
// same harness. Reviewer-specific auth probes must not be stricter than the
// normal agent's local auth status.
func WithAgentAuth(auth agentAuthResolver) LauncherOption {
	return func(l *agentLauncher) {
		l.auth = auth
	}
}

// WithExecutable overrides os.Executable for reviewer PATH pinning. Production
// leaves this unset; tests use it to model the daemon binary that should make a
// bare `ao review submit` available inside reviewer panes.
func WithExecutable(executable func() (string, error)) LauncherOption {
	return func(l *agentLauncher) {
		l.executable = executable
	}
}

// WithRunFilePath pins reviewer-local AO CLI calls to this daemon's run-file.
// This is intentionally separate from AO_DATA_DIR: the CLI discovers the live
// daemon from AO_RUN_FILE, not from the durable data directory.
func WithRunFilePath(path string) LauncherOption {
	return func(l *agentLauncher) {
		l.runFile = path
	}
}

// NewLauncher builds the production reviewer launcher.
func NewLauncher(reviewers ports.ReviewerResolver, rt reviewerRuntime, dataDir string, opts ...LauncherOption) Launcher {
	l := &agentLauncher{reviewers: reviewers, runtime: rt, dataDir: dataDir, executable: agentlaunch.Executable}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// Preflight checks whether the reviewer for the given harness can be launched
// without starting a runtime pane. It uses the same source of truth as Spawn:
// resolve the adapter, build the real ReviewCommand, and validate the
// executable. The only difference from Spawn is that Preflight stops before
// runtime.Create().
func (l *agentLauncher) Preflight(ctx context.Context, harness domain.ReviewerHarness, workspacePath string, mode ...domain.ReviewerInterfaceMode) error {
	reviewer, ok := l.reviewers.Reviewer(harness)
	if !ok {
		return fmt.Errorf("no reviewer adapter for harness %q", harness)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Check before chat or authentication probes. Spawn also guards direct
	// callers and rechecks availability at the point of launch.
	if _, err := l.prepareSubmitCommand(); err != nil {
		return err
	}
	if profile, ok := reviewer.(ports.ReviewerChatProfile); ok && (len(mode) == 0 || mode[0] != domain.ReviewerInterfaceTUI) && l.reviewChatSupported(profile) {
		return l.chat.PreflightReviewChat(ctx, profile.ReviewChatHarness())
	}
	cmd, err := reviewer.ReviewCommand(ctx, ports.ReviewInvocation{WorkspacePath: workspacePath})
	if err != nil {
		return fmt.Errorf("reviewer command: %w", err)
	}
	if len(cmd.Argv) == 0 {
		return fmt.Errorf("reviewer produced empty command")
	}
	// Unwrap any leading env KEY=value ... prefix so the real binary is
	// validated. Mirrors launchBinary in the session manager, which already
	// skips the same prefix to validate the worker agent binary.
	bin := cmd.Argv[0]
	if filepath.Base(bin) == "env" {
		for _, arg := range cmd.Argv[1:] {
			if !strings.Contains(arg, "=") {
				bin = arg
				break
			}
		}
	}
	if _, err := exec.LookPath(bin); err != nil {
		return fmt.Errorf("reviewer binary %q not found: %w", bin, err)
	}
	authStatus, authKnown, err := l.agentAuthStatus(ctx, harness)
	// Report only the native probe outcome. In particular, configured
	// credentials are not evidence of a successful provider round-trip.
	outcome := "unknown"
	if err != nil {
		outcome = "error"
	} else if authKnown && (authStatus.HasCredential() || authStatus == ports.AgentAuthStatusUnauthorized) {
		outcome = string(authStatus)
	}
	slog.InfoContext(ctx, "reviewer auth probe", "outcome", outcome)
	if err != nil {
		return err
	}
	if authKnown && authStatus == ports.AgentAuthStatusUnauthorized {
		return fmt.Errorf("reviewer harness %q: %w", harness, ports.ErrChatAuthRequired)
	}
	if pf, ok := reviewer.(preflightReviewer); ok {
		if err := pf.ReviewPreflight(ctx, workspacePath); err != nil {
			if authKnown && authStatus == ports.AgentAuthStatusAuthorized && looksLikeAuthFailure(err) {
				return nil
			}
			return err
		}
	}
	return nil
}

func (l *agentLauncher) reviewChatSupported(profile ports.ReviewerChatProfile) bool {
	return l.chat != nil && l.chat.SupportsReviewChat(profile.ReviewChatHarness())
}

// InterfaceMode returns the reviewer's native interaction surface.
func (l *agentLauncher) InterfaceMode(harness domain.ReviewerHarness) domain.ReviewerInterfaceMode {
	reviewer, ok := l.reviewers.Reviewer(harness)
	if !ok {
		return domain.ReviewerInterfaceTUI
	}
	profile, ok := reviewer.(ports.ReviewerChatProfile)
	if ok && l.reviewChatSupported(profile) {
		return domain.ReviewerInterfaceChat
	}
	return domain.ReviewerInterfaceTUI
}

func (l *agentLauncher) agentAuthStatus(ctx context.Context, harness domain.ReviewerHarness) (ports.AgentAuthStatus, bool, error) {
	if l.auth == nil {
		return "", false, nil
	}
	status, ok, err := l.auth.AuthStatus(ctx, harness)
	if err != nil {
		return "", false, fmt.Errorf("agent auth catalog for reviewer harness %q: %w", harness, err)
	}
	return status, ok, nil
}

func looksLikeAuthFailure(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, token := range []string{"auth", "login", "logged in", "credential", "token", "api key", "unauthor"} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

// reviewerHandleID is the stable runtime handle for a worker's reviewer pane, so
// one live reviewer is reused across passes. It must go through the shared
// sanitiser: worker ids derive from project names and can contain dots, which
// runtime handle validators reject (issue #37).
func reviewerHandleID(workerID domain.SessionID) string {
	return "review-" + domain.RuntimeHandleName(string(workerID))
}

// runtimeHandlePrefix is what the direct-host runtime stores in front of the
// pane handle (runtimeselect.directHandlePrefix); legacy tmux handles are bare.
const runtimeHandlePrefix = "ptyhost-v1:"

// ReviewerHandleRefName reports whether ref names a terminal reviewer pane by
// its handle — the reviewerHandleId `ao review ls --json` prints — and returns
// the handle without its runtime host prefix. `review-<worker>` (bare) and
// `ptyhost-v1:review-<worker>` (as stored) both resolve; chat-conversation
// handles (`review-chat:<id>`) do not.
func ReviewerHandleRefName(ref string) (string, bool) {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), runtimeHandlePrefix)
	name, ok := strings.CutPrefix(ref, "review-")
	if !ok || name == "" || strings.Contains(name, ":") {
		return "", false
	}
	return name, true
}

// normalizeStoredReviewerHandle strips the runtime host prefix from a stored
// handle so a bare reference matches it.
func normalizeStoredReviewerHandle(handleID string) string {
	return strings.TrimPrefix(handleID, runtimeHandlePrefix)
}

func (l *agentLauncher) invocation(spec LaunchSpec) ports.ReviewInvocation {
	prompt, systemPrompt := reviewTexts(spec)
	return ports.ReviewInvocation{
		Standalone:      spec.Standalone != nil,
		ReviewerID:      spec.handleID(),
		RunID:           spec.RunID,
		WorkerSessionID: spec.WorkerID,
		AgentSessionID:  spec.AgentSessionID,
		PRURL:           spec.PRURL,
		TargetSHA:       spec.TargetSHA,
		ReviewQueue:     spec.ReviewQueue,
		ReviewIndex:     spec.ReviewIndex,
		Config:          spec.AgentConfig,
		ProjectEnv:      spec.ProjectEnv,
		WorkspacePath:   spec.WorkspacePath,
		DataDir:         l.dataDir,
		RunFilePath:     l.runFile,
		Prompt:          prompt,
		SystemPrompt:    systemPrompt,
	}
}

// prepareInvocation stores the full reviewer instructions outside the
// worktree, then replaces the terminal-visible prompt with a short file
// reference.
// Reviewer panes are shared by desktop, mobile, and direct runtime attaches,
// so keeping the full text out of the PTY is the only device-independent way
// to hide it.
func (l *agentLauncher) prepareInvocation(ctx context.Context, spec LaunchSpec) (ports.ReviewInvocation, error) {
	if err := ctx.Err(); err != nil {
		return ports.ReviewInvocation{}, err
	}
	inv := l.invocation(spec)
	if strings.TrimSpace(l.dataDir) == "" {
		return ports.ReviewInvocation{}, fmt.Errorf("reviewer prompt data directory is required")
	}
	if strings.TrimSpace(spec.BatchID) == "" || strings.TrimSpace(spec.RunID) == "" {
		return ports.ReviewInvocation{}, fmt.Errorf("reviewer prompt batch and run ids are required")
	}
	promptRoot := filepath.Join(l.dataDir, "prompts", string(spec.WorkerID), "reviewer")
	if spec.Standalone != nil {
		promptRoot = filepath.Join(spec.WorkspacePath, "prompts")
	}
	requestDir := filepath.Join(promptRoot, "requests", spec.BatchID, spec.RunID)
	if err := os.MkdirAll(requestDir, 0o700); err != nil {
		return ports.ReviewInvocation{}, fmt.Errorf("create reviewer prompt directory: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return ports.ReviewInvocation{}, err
	}
	taskPath := filepath.Join(requestDir, "task.md")
	if err := os.WriteFile(taskPath, []byte(strings.TrimRight(inv.Prompt, "\n")+"\n"), 0o600); err != nil {
		return ports.ReviewInvocation{}, fmt.Errorf("write reviewer task prompt: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return ports.ReviewInvocation{}, err
	}
	systemPath := filepath.Join(promptRoot, "system.md")
	systemPrompt := strings.TrimRight(inv.SystemPrompt, "\n") + "\n\n" +
		"AO stores each review task in an immutable file. Whenever AO asks you to start a review task, " +
		"read the exact file path in that request first and follow it completely.\n"
	if err := os.WriteFile(systemPath, []byte(systemPrompt), 0o600); err != nil {
		return ports.ReviewInvocation{}, fmt.Errorf("write reviewer system prompt: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return ports.ReviewInvocation{}, err
	}
	inv.Prompt = reviewerTaskMessagePrefix + filepath.ToSlash(taskPath) + "`."
	inv.SystemPrompt = ""
	inv.SystemPromptFile = systemPath
	inv.TaskPromptFile = taskPath
	inv.TaskPromptRoot = promptRoot
	return inv, nil
}

func (l *agentLauncher) prepareIdleInvocation(spec LaunchSpec) (ports.ReviewInvocation, error) {
	promptRoot := filepath.Join(l.dataDir, "prompts", string(spec.WorkerID), "reviewer")
	systemPath := filepath.Join(promptRoot, "system.md")
	systemPrompt := reviewSystemPrompt() + "\n\n" +
		"AO may restore your terminal before a new review task exists. In that state, wait for AO to send a review task file path before reviewing or submitting results.\n"
	if err := os.MkdirAll(promptRoot, 0o700); err != nil {
		return ports.ReviewInvocation{}, fmt.Errorf("create reviewer prompt directory: %w", err)
	}
	if err := os.WriteFile(systemPath, []byte(systemPrompt), 0o600); err != nil {
		return ports.ReviewInvocation{}, fmt.Errorf("write reviewer system prompt: %w", err)
	}
	prompt := fmt.Sprintf("Reviewer terminal restored for worker session %s.\n\n%s\n\nWait for AO to send the next review task file path before submitting a new review.", spec.WorkerID, previousReviewHistoryText(spec.PreviousRuns))
	return ports.ReviewInvocation{
		ReviewerID:       reviewerHandleID(spec.WorkerID),
		WorkerSessionID:  spec.WorkerID,
		AgentSessionID:   spec.AgentSessionID,
		Config:           spec.AgentConfig,
		ProjectEnv:       spec.ProjectEnv,
		WorkspacePath:    spec.WorkspacePath,
		DataDir:          l.dataDir,
		RunFilePath:      l.runFile,
		Prompt:           prompt,
		SystemPrompt:     "",
		SystemPromptFile: systemPath,
		TaskPromptRoot:   promptRoot,
	}, nil
}

func previousReviewHistoryText(runs []domain.ReviewRun) string {
	if len(runs) == 0 {
		return "No previous review runs are recorded for this worker session."
	}
	var b strings.Builder
	b.WriteString("Previous review runs for this worker session, newest first:")
	const maxRuns = 20
	for i, run := range runs {
		if i >= maxRuns {
			fmt.Fprintf(&b, "\n* ... %d older review run(s) omitted.", len(runs)-maxRuns)
			break
		}
		fmt.Fprintf(&b, "\n* %s", run.PRURL)
		if run.TargetSHA != "" {
			fmt.Fprintf(&b, " at %s", run.TargetSHA)
		}
		fmt.Fprintf(&b, " - status: %s", run.Status)
		if run.Verdict != "" {
			fmt.Fprintf(&b, ", verdict: %s", run.Verdict)
		}
		if run.GithubReviewID != "" {
			fmt.Fprintf(&b, ", GitHub review: %s", run.GithubReviewID)
		}
		body := strings.TrimSpace(run.Body)
		if body != "" {
			fmt.Fprintf(&b, "\n  Body: %s", truncateReviewHistoryBody(body))
		}
	}
	return b.String()
}

func truncateReviewHistoryBody(body string) string {
	const maxBody = 1200
	body = strings.Join(strings.Fields(body), " ")
	if len(body) <= maxBody {
		return body
	}
	return strings.TrimSpace(body[:maxBody]) + "..."
}

func (l *agentLauncher) Spawn(ctx context.Context, spec LaunchSpec) (LaunchResult, error) {
	return l.launch(ctx, spec, false)
}

func (l *agentLauncher) RestoreTerminal(ctx context.Context, spec LaunchSpec) (LaunchResult, error) {
	return l.launch(ctx, spec, true)
}

func (l *agentLauncher) launch(ctx context.Context, spec LaunchSpec, restore bool) (LaunchResult, error) {
	if err := ctx.Err(); err != nil {
		return LaunchResult{}, err
	}
	// PreLaunch can install workspace hooks and trust settings. Require submit
	// before preparing prompts or invoking either reviewer adapter.
	pin, err := l.prepareSubmitCommand()
	if err != nil {
		return LaunchResult{}, err
	}
	var inv ports.ReviewInvocation
	if restore {
		inv, err = l.prepareIdleInvocation(spec)
	} else {
		inv, err = l.prepareInvocation(ctx, spec)
	}
	if err != nil {
		return LaunchResult{}, err
	}
	if reviewer, ok := l.reviewers.Reviewer(spec.Harness); ok {
		if profile, ok := reviewer.(ports.ReviewerChatProfile); ok && spec.InterfaceMode != domain.ReviewerInterfaceTUI && l.reviewChatSupported(profile) {
			return l.startReviewerChat(ctx, spec, inv, profile, restore, pin)
		}
	}
	// A retained native id means this stable reviewer has provider-owned
	// history even though its terminal process is gone. Recreate the pane by
	// resuming that conversation; a first launch has no id and still pins the
	// adapter's deterministic fresh identity through ReviewCommand.
	return l.launchReviewerTerminalWithMode(ctx, spec, inv, restore || strings.TrimSpace(spec.AgentSessionID) != "", pin)
}

func (l *agentLauncher) startReviewerChat(ctx context.Context, spec LaunchSpec, inv ports.ReviewInvocation, profile ports.ReviewerChatProfile, restore bool, pin submitCommand) (LaunchResult, error) {
	systemPrompt, err := os.ReadFile(inv.SystemPromptFile)
	if err != nil {
		return LaunchResult{}, fmt.Errorf("read reviewer system prompt: %w", err)
	}
	providerID := strings.TrimSpace(spec.ProviderConversationID)
	if providerID == "" {
		providerID = strings.TrimSpace(spec.AgentSessionID)
	}
	prompt := inv.Prompt
	if spec.DeferInitialMessage {
		prompt = ""
	}
	env := l.runtimeEnv(ctx, spec, nil, nil, pin)
	if err := l.applyEndpoint(ctx, spec, env); err != nil {
		return LaunchResult{}, err
	}
	start := ReviewerChatStart{BatchID: spec.BatchID, ReviewID: spec.ReviewSessionID, WorkerID: spec.WorkerID, ProjectID: spec.ProjectID, Harness: profile.ReviewChatHarness(), Model: spec.AgentConfig.Model, Effort: spec.AgentConfig.Effort, DataDir: l.dataDir, WorkspacePath: spec.WorkspacePath, Env: env, Prompt: prompt, SystemPrompt: string(systemPrompt), ProviderConversationID: providerID}
	if restore {
		providerID, err = l.chat.RestoreReviewChat(ctx, start)
	} else {
		providerID, err = l.chat.StartReviewChat(ctx, start)
	}
	if err != nil {
		return LaunchResult{}, agentlaunch.RedactError(err, start.Env)
	}
	return LaunchResult{HandleID: reviewerChatHandlePrefix + spec.ReviewSessionID, LaunchID: strings.TrimSpace(spec.LaunchID), AgentSessionID: providerID}, nil
}

func (l *agentLauncher) launchReviewerTerminalWithMode(ctx context.Context, spec LaunchSpec, inv ports.ReviewInvocation, restoring bool, pin submitCommand) (LaunchResult, error) {
	reviewer, ok := l.reviewers.Reviewer(spec.Harness)
	if !ok {
		return LaunchResult{}, fmt.Errorf("no reviewer adapter for harness %q", spec.Harness)
	}
	// Some adapters deliver the task in argv rather than InitialMessage.
	// A replacement must start idle regardless of the delivery strategy.
	if spec.DeferInitialMessage {
		inv.Prompt = ""
	}
	if pl, ok := reviewer.(preLaunchReviewer); ok {
		if err := pl.PreLaunch(ctx, inv); err != nil {
			return LaunchResult{}, fmt.Errorf("reviewer pre-launch: %w", err)
		}
	}
	var cmd ports.ReviewCommandSpec
	nativeResumed := false
	if restoring {
		if restorer, ok := reviewer.(ports.ReviewerRestorer); ok {
			restoreCmd, restoreOK, err := restorer.ReviewRestoreCommand(ctx, inv)
			if err != nil {
				return LaunchResult{}, fmt.Errorf("reviewer restore command: %w", err)
			}
			if restoreOK {
				cmd = restoreCmd
				nativeResumed = restoreCmd.NativeResumed
			}
		}
	}
	if restoring && spec.RequireNativeHistory && len(cmd.Argv) == 0 {
		return LaunchResult{}, errors.New("reviewer native history resume is unavailable")
	}
	if len(cmd.Argv) == 0 {
		var err error
		cmd, err = reviewer.ReviewCommand(ctx, inv)
		if err != nil {
			return LaunchResult{}, fmt.Errorf("reviewer command: %w", err)
		}
	}
	env := l.runtimeEnv(ctx, spec, cmd.Argv, cmd.Env, pin)
	if err := l.applyEndpoint(ctx, spec, env); err != nil {
		return LaunchResult{}, err
	}
	handleID := inv.ReviewerID
	if spec.Standalone == nil {
		// The reviewer handle is stable per worker, so a still-live pane from a
		// previous pass would otherwise block `tmux new-session` (duplicate name) or,
		// worse, keep serving under its old harness. Destroy any stale pane on this
		// handle first so the reviewer always (re)launches under spec.Harness's
		// sandbox/permissions/env — which are applied only here at Create, never by
		// Notify. Destroy is idempotent when no pane exists (first spawn / dead pane).
		// A pane on the native PTY host is reachable only through its prefixed
		// handle: left behind, it can collide with direct creation below.
		// Backend selection never falls back to another terminal.
		_ = l.runtime.Destroy(ctx, ports.RuntimeHandle{ID: runtimeHandlePrefix + handleID})
		if err := l.runtime.Destroy(ctx, ports.RuntimeHandle{ID: handleID}); err != nil {
			return LaunchResult{}, fmt.Errorf("reviewer replace stale pane: %w", err)
		}
	}
	workingDirectory := cmd.WorkingDirectory
	if workingDirectory == "" {
		workingDirectory = spec.WorkspacePath
	}
	if inv.Standalone {
		env["AO_REVIEW_TASK_FILE"] = inv.TaskPromptFile
	}
	argv := cmd.Argv
	confined := spec.Standalone != nil
	if confined && strings.TrimSpace(spec.LaunchID) == "" {
		return LaunchResult{}, errors.New("standalone sandbox requires a launch id")
	}
	if strings.TrimSpace(spec.LaunchID) != "" {
		executable, resolveErr := l.executable()
		if resolveErr != nil {
			return LaunchResult{}, fmt.Errorf("resolve AO executable: %w", resolveErr)
		}
		env[sessionmanager.EnvSupervisedProcess] = "1"
		supervisorArgv := []string{executable, "agent-process", "supervise", "--session", handleID}
		if confined {
			supervisorArgv = append(supervisorArgv, "--standalone-sandbox")
		}
		if reviewID := strings.TrimSpace(spec.ReviewSessionID); reviewID != "" {
			supervisorArgv = append(supervisorArgv, "--activity-review", reviewID)
		}
		supervisorArgv = append(supervisorArgv, "--launch", spec.LaunchID, "--")
		argv = append(supervisorArgv, argv...)
	}
	handle, err := l.runtime.Create(ctx, ports.RuntimeConfig{
		SessionID:               domain.SessionID(handleID),
		WorkspacePath:           workingDirectory,
		ExitOnCommandCompletion: confined,
		Argv:                    argv,
		Env:                     env,
	})
	if err != nil {
		return LaunchResult{}, fmt.Errorf("reviewer runtime: %w", agentlaunch.RedactError(err, env))
	}
	if cmd.InitialMessage != "" && !spec.DeferInitialMessage {
		if err := l.waitForPromptReadiness(ctx, reviewer, handle); err != nil {
			return LaunchResult{}, fmt.Errorf("reviewer prompt readiness: %w", err)
		}
		if err := l.runtime.SendMessage(ctx, handle, cmd.InitialMessage); err != nil {
			return LaunchResult{}, fmt.Errorf("reviewer initial message: %w", err)
		}
	}
	agentSessionID := strings.TrimSpace(cmd.AgentSessionID)
	if agentSessionID == "" {
		agentSessionID = strings.TrimSpace(spec.AgentSessionID)
	}
	return LaunchResult{HandleID: handle.ID, LaunchID: strings.TrimSpace(spec.LaunchID), AgentSessionID: agentSessionID, NativeResumed: nativeResumed}, nil
}

func (l *agentLauncher) waitForPromptReadiness(ctx context.Context, reviewer ports.Reviewer, handle ports.RuntimeHandle) error {
	hints := ports.PromptReadinessHints{InitialDelay: defaultReviewerInitialDelay}
	if provider, ok := reviewer.(ports.ReviewerPromptReadinessProvider); ok {
		provided, err := provider.ReviewPromptReadinessHints(ctx)
		if err != nil {
			return err
		}
		hints = provided
	}
	if hints.InitialDelay > 0 {
		timer := time.NewTimer(hints.InitialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if len(hints.Patterns) == 0 || hints.Timeout <= 0 {
		return nil
	}
	poll := hints.PollInterval
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	lines := hints.Lines
	if lines <= 0 {
		lines = 80
	}
	deadline := time.NewTimer(hints.Timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		output, err := l.runtime.GetOutput(ctx, handle, lines)
		if err == nil && outputContainsAny(output, hints.Patterns) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			// Readiness is best-effort: never block a review forever when a CLI
			// changes its prompt marker. The startup delay still prevents an
			// immediate write into process initialization.
			return nil
		case <-ticker.C:
		}
	}
}

func outputContainsAny(output string, patterns []string) bool {
	for _, pattern := range patterns {
		if pattern != "" && strings.Contains(output, pattern) {
			return true
		}
	}
	return false
}

type submitCommand struct {
	dir  string
	shim bool
}

func (l *agentLauncher) prepareSubmitCommand() (submitCommand, error) {
	dir, err := agentlaunch.ResolvePinnedDir(l.executable, l.dataDir)
	if err == nil {
		return submitCommand{dir: dir}, nil
	}
	shimDir, shimErr := l.ensureAOShimDir()
	if shimErr != nil {
		return submitCommand{}, fmt.Errorf("reviewer requires ao review submit: PATH pin failed: %w; AO shim fallback failed: %w", err, shimErr)
	}
	return submitCommand{dir: shimDir, shim: true}, nil
}

func (l *agentLauncher) runtimeEnv(ctx context.Context, spec LaunchSpec, argv []string, base map[string]string, pin submitCommand) map[string]string {
	env := agentlaunch.MergeEnv(spec.ProjectEnv, base)
	// Reviewer panes get the same HOME invariant as session spawns: the pane
	// exports only what this map carries, so a foreign daemon HOME must not
	// survive into it (issue #248). An explicit agent-config value still wins,
	// so the stamp runs before the per-role provider pin overlay.
	agentlaunch.StampSessionHome(env)
	// The reviewer's resolved agent config may carry a per-role provider pin
	// (issue #6156): explicit env wins over settings files, same transport as
	// the session launch path. The overlay is last so a pin cannot be undone.
	for k, v := range spec.AgentConfig.Env {
		env[k] = v
	}
	if spec.Harness == domain.ReviewerCodex {
		l.codexProxy.Apply(env)
	}
	delete(env, sessionmanager.EnvSessionID)
	env["AO_REVIEW_SESSION_ID"] = spec.ReviewSessionID
	env["AO_REVIEW_WORKER_SESSION_ID"] = string(spec.WorkerID)
	env["AO_REVIEW_HARNESS"] = string(spec.Harness)
	if strings.TrimSpace(spec.LaunchID) != "" {
		env[sessionmanager.EnvRuntimeLaunchID] = spec.LaunchID
	}
	env[sessionmanager.EnvProjectID] = string(spec.ProjectID)
	if spec.Standalone != nil {
		// Explicit empty values mask any ambient daemon identity inherited
		// by a PTY. Never point standalone hooks at an unrelated worker.
		env[sessionmanager.EnvSessionID] = ""
		env[envfilter.StandaloneRunID] = spec.RunID
	} else {
		delete(env, envfilter.StandaloneRunID)
	}
	env[sessionmanager.EnvDataDir] = l.dataDir
	if strings.TrimSpace(l.runFile) != "" {
		env[EnvRunFile] = l.runFile
	}
	if pin.shim {
		env["PATH"] = prependPathDir(pin.dir, env["PATH"])
	} else {
		env["PATH"] = agentlaunch.PATHWithPinnedDir(pin.dir, os.Getenv, env)
	}
	sessionmanager.AugmentRuntimePATHForLaunchBinary(ctx, env, argv, exec.LookPath, pin.dir)
	loginEnv, err := agentlaunch.LoginShellEnv(env["PATH"], os.Getenv, env, l.dataDir)
	if err != nil {
		env[EnvAOCommandWarning] = fmt.Sprintf("login-shell PATH pin failed: %v", err)
	}
	for key, value := range loginEnv {
		env[key] = value
	}
	if spec.Standalone != nil {
		for key := range env {
			if envfilter.IsSCMSource(key) {
				delete(env, key)
			}
		}
	}
	return env
}

func (l *agentLauncher) ensureAOShimDir() (string, error) {
	if strings.TrimSpace(l.dataDir) == "" {
		return "", fmt.Errorf("reviewer AO shim data directory is required")
	}
	exe, err := l.executable()
	if err != nil {
		return "", fmt.Errorf("resolve AO executable: %w", err)
	}
	if !filepath.IsAbs(exe) {
		exe, err = filepath.Abs(exe)
		if err != nil {
			return "", fmt.Errorf("make AO executable absolute: %w", err)
		}
	}
	shimDir := filepath.Join(l.dataDir, "reviewer-runtime", "bin")
	if err := os.MkdirAll(shimDir, 0o700); err != nil {
		return "", fmt.Errorf("create reviewer AO shim directory: %w", err)
	}
	shimPath := filepath.Join(shimDir, "ao")
	if runtime.GOOS == "windows" {
		shimPath += ".cmd"
	}
	if err := os.WriteFile(shimPath, []byte(aoShimScript(exe)), 0o600); err != nil {
		return "", fmt.Errorf("write reviewer AO shim: %w", err)
	}
	if err := os.Chmod(shimPath, 0o700); err != nil { // #nosec G302 -- the reviewer shim must be executable by the AO user.
		return "", fmt.Errorf("mark reviewer AO shim executable: %w", err)
	}
	return shimDir, nil
}

func aoShimScript(executable string) string {
	if runtime.GOOS == "windows" {
		return "@echo off\r\n\"" + executable + "\" %*\r\n"
	}
	return "#!/bin/sh\nexec " + shellQuote(executable) + ` "$@"` + "\n"
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func prependPathDir(dir, path string) string {
	if strings.TrimSpace(path) == "" {
		return dir
	}
	return dir + string(os.PathListSeparator) + path
}

func (l *agentLauncher) Notify(ctx context.Context, handleID string, spec LaunchSpec) error {
	reviewer, ok := l.reviewers.Reviewer(spec.Harness)
	if !ok {
		return fmt.Errorf("no reviewer adapter for harness %q", spec.Harness)
	}
	inv, err := l.prepareInvocation(ctx, spec)
	if err != nil {
		return err
	}
	msg, err := reviewer.ReviewMessage(ctx, inv)
	if err != nil {
		return fmt.Errorf("reviewer message: %w", err)
	}
	if reviewID, ok := reviewerChatID(handleID); ok && l.chat != nil {
		return l.chat.SendReviewChat(ctx, reviewID, msg, spec.BatchID)
	}
	if err := l.runtime.SendMessage(ctx, ports.RuntimeHandle{ID: handleID}, msg); err != nil {
		return fmt.Errorf("notify reviewer: %w", err)
	}
	return nil
}

// Message types a free-form message into a terminal reviewer pane, submitted.
// Only terminal reviewers have a pane; chat reviewers are refused upstream.
func (l *agentLauncher) Message(ctx context.Context, handleID, message string) error {
	if strings.TrimSpace(handleID) == "" {
		return fmt.Errorf("reviewer handle is required")
	}
	if err := l.runtime.SendMessage(ctx, ports.RuntimeHandle{ID: handleID}, message); err != nil {
		return fmt.Errorf("message reviewer: %w", err)
	}
	return nil
}

func (l *agentLauncher) Alive(ctx context.Context, handleID, launchID string) (bool, error) {
	if handleID == "" {
		return false, nil
	}
	if reviewID, ok := reviewerChatID(handleID); ok && l.chat != nil {
		return l.chat.ReviewChatAlive(reviewID), nil
	}
	if strings.TrimSpace(launchID) != "" {
		handle := ports.RuntimeHandle{ID: handleID}
		ref := ports.SupervisedProcessRef{
			SessionID: domain.SessionID(handleID),
			LaunchID:  launchID,
		}
		tracked, err := l.runtime.HasSupervisedProcessRecord(ctx, handle)
		if err != nil {
			return false, err
		}
		if !tracked {
			if probe, ok := l.runtime.(interface {
				IsUnsupervisedReviewerAlive(context.Context, ports.RuntimeHandle) (bool, error)
			}); ok {
				return probe.IsUnsupervisedReviewerAlive(ctx, handle)
			}
			return l.runtime.IsChildAlive(ctx, handle)
		}
		return l.runtime.IsExactSupervisedProcessAlive(ctx, handle, ref)
	}
	return l.runtime.IsChildAlive(ctx, ports.RuntimeHandle{ID: handleID})
}

func (l *agentLauncher) Reusable(harness domain.ReviewerHarness) bool {
	reviewer, ok := l.reviewers.Reviewer(harness)
	if !ok {
		return false
	}
	policy, ok := reviewer.(ports.ReviewerReusePolicy)
	return !ok || policy.ReviewProcessReusable()
}

func (l *agentLauncher) Cancel(ctx context.Context, handleID string, harness domain.ReviewerHarness) error {
	if handleID == "" {
		return nil
	}
	if reviewID, ok := reviewerChatID(handleID); ok && l.chat != nil {
		// Stop review cancels the turn, just like Stop in the Chat composer.
		// Keep the controller and conversation usable; Archive owns teardown.
		return l.chat.InterruptReviewChat(ctx, reviewID)
	}
	reviewer, ok := l.reviewers.Reviewer(harness)
	if !ok {
		return fmt.Errorf("no reviewer adapter for harness %q", harness)
	}
	canceller, ok := reviewer.(ports.ReviewerCanceller)
	if !ok {
		return fmt.Errorf("reviewer adapter %q does not support cancellation", harness)
	}
	spec, err := canceller.ReviewCancel(ctx)
	if err != nil {
		return fmt.Errorf("reviewer cancel: %w", err)
	}
	switch spec.Mode {
	case ports.ReviewCancelMessage:
		message := strings.TrimSpace(spec.Message)
		if message == "" {
			return fmt.Errorf("reviewer adapter %q returned empty cancel message", harness)
		}
		return l.runtime.SendMessage(ctx, ports.RuntimeHandle{ID: handleID}, message)
	case ports.ReviewCancelInput:
		inputs := spec.Inputs
		if len(inputs) == 0 && spec.Input != "" {
			inputs = []string{spec.Input}
		}
		if len(inputs) == 0 {
			return fmt.Errorf("reviewer adapter %q returned empty cancel input", harness)
		}
		for i, input := range inputs {
			if input == "" {
				return fmt.Errorf("reviewer adapter %q returned empty cancel input", harness)
			}
			if err := l.runtime.SendInput(ctx, ports.RuntimeHandle{ID: handleID}, input); err != nil {
				return err
			}
			if i < len(inputs)-1 && spec.InputDelay > 0 {
				timer := time.NewTimer(spec.InputDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
		return nil
	case ports.ReviewCancelInterrupt:
		interrupts := spec.Interrupts
		if interrupts <= 0 {
			interrupts = 1
		}
		for i := 0; i < interrupts; i++ {
			if err := l.runtime.Interrupt(ctx, ports.RuntimeHandle{ID: handleID}); err != nil {
				return err
			}
			if i < interrupts-1 {
				timer := time.NewTimer(cancelInterruptDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("reviewer adapter %q returned unsupported cancel mode %q", harness, spec.Mode)
	}
}

func (l *agentLauncher) Destroy(ctx context.Context, handleID string) error {
	if handleID == "" {
		return nil
	}
	if reviewID, ok := reviewerChatID(handleID); ok && l.chat != nil {
		return l.chat.StopReviewChat(ctx, reviewID)
	}
	return l.runtime.Destroy(ctx, ports.RuntimeHandle{ID: handleID})
}

func reviewerChatID(handleID string) (string, bool) {
	id, ok := strings.CutPrefix(handleID, reviewerChatHandlePrefix)
	return id, ok && strings.TrimSpace(id) != ""
}

// BatchMessageID ties a dispatched reviewer Chat turn to its durable review runs.
func BatchMessageID(batchID string) string {
	if batchID == "" {
		return ""
	}
	return "review-batch:" + batchID
}
