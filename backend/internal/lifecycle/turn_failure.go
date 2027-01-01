package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// turnFailureDiagBudget bounds the one read-only diagnostic of an
// unclassified terminal failure: a bounded tail read of the local turn
// journal, well under the hook delivery budget it runs inside.
const turnFailureDiagBudget = 10 * time.Second

// turnFailureClearingEvents are the signals that prove the recorded failure is
// stale: a later successful turn boundary (stop, post-agent, turn-completed)
// or a fresh prompt starting a new turn. Interrupts and other ends never
// clear the record — only verified success or a new turn does (issue #498).
var turnFailureClearingEvents = map[string]bool{
	"stop": true, "post-agent": true, "turn-completed": true, "user-prompt-submit": true,
}

// foldTurnFailure maintains the session's sanitized record of an unclassified
// terminal-turn failure (fork issue #498) inside the caller's metadata
// checkpoint. It returns whether the record changed, so the projection
// persists the fact even when the activity state is unchanged.
//
// The fact of the failure stays separate from its cause classification: a
// refused turn that waits for the user keeps its pause and records only the
// structured cause the hook lifted (#496), without a journal read. An unknown
// delivery records At/Source plus one bounded, read-only journal diagnostic;
// raw provider text, request ids, and log excerpts never enter the record. A
// duplicate delivery of the same failure changes nothing and never reruns the
// diagnostic.
func (m *Manager) foldTurnFailure(ctx context.Context, checkpoint *domain.SessionMetadata, rec domain.SessionRecord, s ports.ActivitySignal, now time.Time) bool {
	existing := checkpoint.TurnFailure
	if turnFailureClearingEvents[s.Event] {
		if existing != nil && !s.Timestamp.IsZero() && s.Timestamp.After(existing.At) {
			// The auto-resume prompt is the same episode, not a new task. Its
			// current-generation correlated ACK is the durable acceptance.
			if s.Event == "user-prompt-submit" && s.ConversationCheckpointOrigin == domain.ConversationCheckpointOriginCoordination {
				decision := existing.Reconcile
				if decision != nil && decision.DeliveryID != "" && s.CoordinationID == decision.DeliveryID && s.LaunchID != "" && s.LaunchID == rec.Metadata.RuntimeLaunchID && decision.AcceptedAt == nil && (decision.Outcome == domain.TurnReconcilePending || decision.Outcome == domain.TurnReconcileResumed || decision.Outcome == domain.TurnReconcileBlocked) {
					next, ack := *existing, *decision
					at := s.Timestamp
					ack.Outcome, ack.AcceptedAt, ack.Retryable, ack.Reason = domain.TurnReconcileResumed, &at, false, ""
					next.Reconcile = &ack
					checkpoint.TurnFailure = &next
					return true
				}
				// Another internal prompt does not prove a new human task or a successful turn.
				return false
			}
			checkpoint.TurnFailure = nil
			return true
		}
		return false
	}
	// A screen is a fallback. It must not replace an authoritative hook
	// or re-date an already observed refusal while the same turn is parked.
	screen := s.Event == "terminal-waiting-input" && s.State == domain.ActivityWaitingInput &&
		s.TurnFailure != nil && s.TurnFailure.Source == domain.TurnFailureSourceScreen
	if screen && existing != nil {
		return false
	}
	if (!screen && s.Event != "stop-failure") || s.TurnFailure == nil ||
		(s.State != domain.ActivityIdle && s.State != domain.ActivityWaitingInput) {
		return false
	}
	incoming := *s.TurnFailure
	if incoming.At.IsZero() {
		incoming.At = timeOr(s.Timestamp, now)
	}
	if incoming.Source == "" {
		incoming.Source = domain.TurnFailureSourceHook
	}
	if existing != nil && existing.SameTurn(&incoming) {
		return false
	}
	if existing != nil && incoming.At.Before(existing.At) {
		// The screen timestamps discovery, while StopFailure timestamps
		// the refusal. Only upgrade a matching pause within this turn.
		if existing.Source != domain.TurnFailureSourceScreen || incoming.Source != domain.TurnFailureSourceHook ||
			s.State != domain.ActivityWaitingInput || incoming.Reason != existing.Reason ||
			incoming.At.Before(rec.FirstSignalAt) || incoming.At.Before(checkpoint.LatestUserPromptAt) {
			return false
		}
		// Late human prompts can change the checkpoint kind without moving
		// the current owner's coordination boundary. Respect both clocks.
		var facts subagentActivityFacts
		if err := json.Unmarshal([]byte(checkpoint.ClaudeActivityFacts), &facts); err != nil {
			return false
		}
		if facts.CoordinationPromptAt != 0 {
			if incoming.At.UnixNano() < facts.CoordinationPromptAt {
				return false
			}
		} else if checkpoint.ConversationCheckpointState == domain.ConversationCheckpointCoordination {
			// Pre-upgrade coordination checkpoints have no reliable boundary.
			return false
		}
	}
	if s.State == domain.ActivityWaitingInput {
		incoming.Status = domain.TurnDiagIdentified
		if incoming.Reason == "" || incoming.Reason == domain.TurnRefusalUnknown {
			incoming.Status = domain.TurnDiagUnknown
		}
		// A resumed turn the provider refused again stays in its episode: the
		// one automatic decision was spent (fork issue #678).
		if existing != nil && existing.Reconcile != nil && existing.Reconcile.DeliveryID != "" {
			decision := *existing.Reconcile
			decision.Outcome = domain.TurnReconcileBlocked
			decision.Reason = "automatic quota continuation was already attempted in this episode"
			decision.Retryable = false
			incoming.Reconcile = &decision
		}
		checkpoint.TurnFailure = &incoming
		return true
	}
	if rec.Harness == domain.HarnessClaudeCode && incoming.Class == domain.TurnFailureClassDNS && incoming.Code == 0 && incoming.Reason == "" {
		// The exact hook or transcript diagnosis needs no second journal read.
		// It authorizes no network probe or dispatch. Preserve a spent quota
		// continuation's durable receipt until a new human turn or success.
		incoming.Status = domain.TurnDiagIdentified
		if existing != nil && existing.Reconcile != nil {
			incoming.Reconcile = existing.Reconcile
		}
		checkpoint.TurnFailure = &incoming
		return true
	}
	path := strings.TrimSpace(s.TranscriptPath)
	if path == "" {
		path = strings.TrimSpace(checkpoint.NativeTranscriptPath)
	}
	incoming.Status = m.diagnoseTurnFailure(ctx, rec.Harness, path, &incoming)
	checkpoint.TurnFailure = &incoming
	return true
}

// keepTurnFailureFacts mirrors a refused turn or a recognized DNS diagnosis into the
// harness's hook-fact blob. Every checkpoint is rebuilt from the stored
// record, and the activity projection already persists that blob, so the
// record — with the cause — survives it (fork issue #496). An unclassified
// failure stays a checkpoint fact only (fork issue #498). It reports whether
// the blob changed.
func keepTurnFailureFacts(harness domain.AgentHarness, checkpoint *domain.SessionMetadata) bool {
	blob := &checkpoint.ClaudeActivityFacts
	switch harness {
	case domain.HarnessClaudeCode:
	case domain.HarnessCodex:
		blob = &checkpoint.CodexActivityFacts
	default:
		return false
	}
	failure := checkpoint.TurnFailure
	if failure != nil && failure.Reason == "" &&
		(harness != domain.HarnessClaudeCode || failure.Class != domain.TurnFailureClassDNS || failure.Status != domain.TurnDiagIdentified || failure.Code != 0) {
		failure = nil
	}
	var facts subagentActivityFacts
	if *blob != "" {
		_ = json.Unmarshal([]byte(*blob), &facts)
	}
	if sameTurnFailure(facts.TurnFailure, failure) {
		return false
	}
	facts.TurnFailure = failure
	encoded, err := json.Marshal(facts)
	if err != nil {
		return false
	}
	*blob = string(encoded)
	return true
}

func sameTurnFailure(a, b *domain.TurnFailure) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// diagnoseTurnFailure runs the ONE bounded, read-only diagnostic for a
// recorded failure: a single turn-journal read through the harness's
// transcript detector. Transcript-sourced facts carry their outcome already —
// the observer just read that journal. Unreadable source reports unverified
// rather than inventing a clean or detailed result.
func (m *Manager) diagnoseTurnFailure(ctx context.Context, harness domain.AgentHarness, transcriptPath string, fact *domain.TurnFailure) string {
	if fact.Source == domain.TurnFailureSourceTranscript {
		if fact.Status == "" {
			return domain.TurnDiagUnknown
		}
		return fact.Status
	}
	path := strings.TrimSpace(transcriptPath)
	resolve := m.turnEndDiagnostics
	if resolve == nil || path == "" {
		return domain.TurnDiagUnverified
	}
	detector, ok := resolve(harness)
	if !ok {
		return domain.TurnDiagUnverified
	}
	readCtx, cancel := context.WithTimeout(ctx, turnFailureDiagBudget)
	defer cancel()
	end, ended, err := detector.LastTurnEnd(readCtx, path)
	if err != nil || !ended || end.Completed || end.Interrupted {
		// No readable boundary record for this turn: report unverified rather
		// than inventing a clean or detailed result. A code the delivery
		// itself parsed stays on the record.
		return domain.TurnDiagUnverified
	}
	if fact.Code == 0 {
		fact.Code = domain.ParseTurnErrorStatus(end.Message)
	}
	if fact.Code > 0 {
		return domain.TurnDiagIdentified
	}
	return domain.TurnDiagUnknown
}
