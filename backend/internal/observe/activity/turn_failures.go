package activity

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// turnFailureErrorLogEvery rate-limits the error log for a failed turn whose
// report keeps failing: the report is retried every tick, the log is not.
const turnFailureErrorLogEvery = time.Minute

// DefaultTurnFailureTick is how often active terminal transcripts are checked
// for a turn that ended on an error. A transcript is re-read only when it
// changed, so the short tick costs a stat per active session.
const DefaultTurnFailureTick = 2 * time.Second

// TurnFailureEvent is the activity event a transcript-proven failed turn
// reports, matching Claude Code's StopFailure hook.
const TurnFailureEvent = "stop-failure"

// TurnInterruptEvent is the activity event a transcript-proven Esc interrupt
// reports, matching Codex's Interrupt hook.
const TurnInterruptEvent = "interrupt"

// TurnCompletionEvent is the activity event a transcript-proven completed
// turn reports when its own end-of-turn hook never reached the daemon (the
// daemon was down when the hook fired). It matches what the hook would have
// said, so lifecycle treats it as the same turn boundary.
const TurnCompletionEvent = "turn-completed"

// turnFailureHarnesses are the harnesses whose terminal turn can end without
// firing a hook. Codex runs its Stop hook only after a successful turn, so a
// turn that fails or is interrupted reports nothing; Claude Code reports a
// failed turn through StopFailure but fires no hook for an Esc interrupt.
var turnFailureHarnesses = []domain.AgentHarness{domain.HarnessCodex, domain.HarnessClaudeCode}

// turnFailureSource lists the sessions worth checking: live terminal sessions
// of one harness that are in a turn and have a native transcript path.
type turnFailureSource interface {
	ListTurnFailureCandidates(ctx context.Context, harness domain.AgentHarness) ([]domain.TurnFailureCandidate, error)
}

// TurnFailureConfig controls failed-turn polling.
type TurnFailureConfig struct {
	Tick   time.Duration
	Logger *slog.Logger
}

// TurnFailureObserver settles a terminal session when its harness's
// transcript proves the current turn ended — on an error, an interrupt, or
// normally with its end-of-turn hook lost (the daemon was down when the hook
// fired). A Claude 429 waits for input instead of going idle.
// Some ends fire no hook at all (Codex for a failed or interrupted
// turn, Claude Code for an Esc interrupt), and any hook is lost while the
// daemon cannot receive it: the hook-driven activity stayed active, the
// session read "working" long after its turn was over, queued messages were
// held, and Finish-then-switch waited for a stop that never came. The 30
// second stale-activity observer only recovers that after two minutes, and
// only when the screen positively shows an idle prompt.
type TurnFailureObserver struct {
	sessions turnFailureSource
	sink     activitySink
	agents   ports.AgentResolver
	tick     time.Duration
	logger   *slog.Logger
	watches  map[domain.SessionID]*turnFailureWatch
}

// turnFailureWatch caches one session's transcript read. The transcript is
// read again only when its path, size or modification time changes.
type turnFailureWatch struct {
	path    string
	size    int64
	modTime time.Time
	end     ports.TurnEnd
	refusal *domain.TurnFailure
	ended   bool
	// reported is the turn end the lifecycle already accepted. It may have
	// applied it, kept the parent active while a subagent runs (recording the
	// idle for when the child ends), or fenced it for a stale launch: in every
	// case re-sending the same end on a later revision gets the same
	// answer, so it is sent and logged once.
	reported turnFailureKey
	// errorKey and errorLoggedAt rate-limit the error log while one end's
	// report keeps failing.
	errorKey      turnFailureKey
	errorLoggedAt time.Time
}

// turnFailureKey identifies one failed turn of one runtime launch.
type turnFailureKey struct {
	launchID string
	at       int64
}

// NewTurnFailureObserver builds a failed-turn observer.
func NewTurnFailureObserver(sessions turnFailureSource, sink activitySink, agents ports.AgentResolver, cfg TurnFailureConfig) *TurnFailureObserver {
	o := &TurnFailureObserver{
		sessions: sessions,
		sink:     sink,
		agents:   agents,
		tick:     cfg.Tick,
		logger:   cfg.Logger,
		watches:  make(map[domain.SessionID]*turnFailureWatch),
	}
	if o.tick <= 0 {
		o.tick = DefaultTurnFailureTick
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	return o
}

// Start runs polling until the context is canceled.
func (o *TurnFailureObserver) Start(ctx context.Context) <-chan struct{} {
	return observe.StartPollLoop(ctx, o.tick, o.Poll, o.logger, "turn failure observer")
}

// Poll performs one pass. It is not safe for concurrent use. The store
// returns only live terminal sessions in a turn (active, or paused on the user:
// Codex reports an approval prompt as waiting_input and fires no hook when the
// approved turn continues, so a turn that then fails would otherwise stay
// "needs input"; Esc at a Claude permission prompt, which reads blocked, ends
// the turn). Chat sessions report turn ends through their controller, and an
// idle session has nothing to recover.
func (o *TurnFailureObserver) Poll(ctx context.Context) error {
	watched := make(map[domain.SessionID]bool, len(o.watches))
	for _, harness := range turnFailureHarnesses {
		detector, ok := o.detector(harness)
		if !ok {
			continue
		}
		sessions, err := o.sessions.ListTurnFailureCandidates(ctx, harness)
		if err != nil {
			return err
		}
		for _, session := range sessions {
			watched[session.ID] = true
			o.reconcile(ctx, session, detector)
			if session.Activity.State == domain.ActivityWaitingInput {
				o.reconcileQuota(ctx, session.ID)
			}
		}
	}
	for id := range o.watches {
		if !watched[id] {
			delete(o.watches, id)
		}
	}
	return nil
}

// quotaReconciler decides a turn a provider refused and left waiting for a
// resend (fork issue #678). Optional: a sink without it is only reconciled for
// turn ends.
type quotaReconciler interface {
	ReconcileQuotaInterruption(ctx context.Context, id domain.SessionID) error
}

// reconcileQuota gives one quota-interrupted turn its clock tick. This tick
// already lists exactly the live sessions that may hold one.
func (o *TurnFailureObserver) reconcileQuota(ctx context.Context, id domain.SessionID) {
	r, ok := o.sink.(quotaReconciler)
	if !ok {
		return
	}
	if err := r.ReconcileQuotaInterruption(ctx, id); err != nil {
		o.logger.Error("turn failure observer: quota reconcile failed", "session", id, "err", err)
	}
}

// detector returns the harness's turn-end capability.
func (o *TurnFailureObserver) detector(harness domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
	if o.agents == nil {
		return nil, false
	}
	agent, ok := o.agents.Agent(harness)
	if !ok {
		return nil, false
	}
	detector, ok := agent.(ports.TranscriptTurnEndDetector)
	return detector, ok
}

func (o *TurnFailureObserver) reconcile(ctx context.Context, session domain.TurnFailureCandidate, detector ports.TranscriptTurnEndDetector) {
	path := session.NativeTranscriptPath
	info, err := os.Stat(path)
	if err != nil {
		delete(o.watches, session.ID)
		return
	}
	watch := o.watches[session.ID]
	if watch == nil || watch.path != path || watch.size != info.Size() || !watch.modTime.Equal(info.ModTime()) {
		end, ended, err := detector.LastTurnEnd(ctx, path)
		if err != nil {
			o.logger.Debug("turn failure observer: transcript unreadable", "session", session.ID, "err", err)
			return
		}
		if watch == nil || watch.path != path {
			watch = &turnFailureWatch{}
			o.watches[session.ID] = watch
		}
		watch.path, watch.size, watch.modTime = path, info.Size(), info.ModTime()
		// Keep only sanitized Claude refusal fields in the watch, never the
		// provider message or trailing request identifier.
		watch.refusal = nil
		header, _, _ := strings.Cut(end.Message, "[")
		if ended && session.Harness == domain.HarnessClaudeCode && !end.Completed && !end.Interrupted &&
			domain.ParseTurnErrorStatus(header) == 429 {
			r := domain.ParseTurnRefusal(end.Message, "", end.At)
			watch.refusal = &domain.TurnFailure{
				At: end.At, Source: domain.TurnFailureSourceTranscript, Code: 429,
				ProviderCode: r.ProviderCode, Reason: domain.TurnRefusalReason(r.Reason, "", 429), ResetAt: r.ResetAt,
			}
			end.Message = ""
		}
		watch.end, watch.ended = end, ended
	}
	if !watch.ended {
		return
	}
	// The current state was entered by a hook (a prompt, or an approval
	// request) at LastActivityAt. A turn end recorded before it belongs to an
	// earlier turn: replaying it would idle a turn that is still running.
	// A prompt submitted while the session still read active (within a poll
	// of an Esc, before the harness records the prompt) starts a turn without
	// moving LastActivityAt, so the newest prompt bounds the turn too.
	if session.Activity.LastActivityAt.IsZero() || watch.end.At.Before(session.Activity.LastActivityAt) ||
		watch.end.At.Before(session.LatestUserPromptAt) {
		return
	}
	// A completed turn demotes only a session believed to be mid-turn. A
	// waiting_input or blocked pause is the agent asking the user something
	// the hook pipeline knows about; its transcript may still end in a
	// completed turn (the ask rides on the turn's final message), and only a
	// hook or the user may lift that state.
	if (watch.end.Completed || watch.end.FailureClass == domain.TurnFailureClassDNS) && session.Activity.State != domain.ActivityActive {
		return
	}
	key := turnFailureKey{launchID: session.RuntimeLaunchID, at: watch.end.At.UnixNano()}
	if watch.reported == key {
		return
	}
	event, what := TurnFailureEvent, "ended on an error"
	// An error-ended turn carries the sanitized failure fact (fork issue
	// #498): the journal read just performed IS the one diagnostic, so its
	// outcome rides the signal — a reliably parsed status code when the
	// boundary record names one, unknown otherwise. The raw end message never
	// leaves this function.
	state := domain.ActivityIdle
	var failure *domain.TurnFailure
	switch {
	case watch.refusal != nil:
		state, failure = domain.ActivityWaitingInput, watch.refusal
	case watch.end.Interrupted:
		event, what = TurnInterruptEvent, "was interrupted"
	case watch.end.Completed:
		event, what = TurnCompletionEvent, "completed"
	case session.Harness == domain.HarnessClaudeCode && watch.end.FailureClass == domain.TurnFailureClassDNS:
		failure = &domain.TurnFailure{At: watch.end.At, Source: domain.TurnFailureSourceTranscript, Class: domain.TurnFailureClassDNS, Status: domain.TurnDiagIdentified}
	default:
		failure = &domain.TurnFailure{
			At:     watch.end.At,
			Source: domain.TurnFailureSourceTranscript,
			Status: domain.TurnDiagUnknown,
		}
		if code := domain.ParseTurnErrorStatus(watch.end.Message); code > 0 {
			failure.Code, failure.Status = code, domain.TurnDiagIdentified
		}
	}
	revision := session.Revision
	err = o.sink.ApplyActivitySignal(ctx, session.ID, ports.ActivitySignal{
		Valid: true,
		State: state,
		// Dated when the turn ended, not when this poll saw it: terminal input
		// typed after the end is newer than this idle, so a Chat switch
		// still waits for the turn that input started.
		Timestamp:        watch.end.At,
		ExpectedRevision: &revision,
		ExpectedHarness:  session.Harness,
		Event:            event,
		LaunchID:         session.RuntimeLaunchID,
		TurnFailure:      failure,
	})
	if err != nil {
		if now := time.Now(); watch.errorKey != key || now.Sub(watch.errorLoggedAt) >= turnFailureErrorLogEvery {
			watch.errorKey, watch.errorLoggedAt = key, now
			o.logger.Error("turn failure observer: reconciliation failed", "session", session.ID, "err", err)
		}
		return
	}
	watch.reported = key
	// Completed turns carry no error text; log the message only when the end
	// has one, so a completion does not log an empty error field.
	attrs := []any{"session", session.ID, "harness", session.Harness}
	if watch.end.Message != "" {
		attrs = append(attrs, "error_message", watch.end.Message)
	}
	o.logger.Info("agent turn "+what+"; marking the session "+string(state), attrs...)
}
