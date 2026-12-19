package lifecycle

import (
	"context"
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
// The fact of the failure stays separate from its cause classification: known
// classes (rate/usage limit) never reach here — their StopFailure deliveries
// keep their own waiting_input semantics (#475, #496). An unknown delivery
// records At/Source plus one bounded, read-only journal diagnostic; raw
// provider text, request ids, and log excerpts never enter the record. A
// duplicate delivery of the same failure changes nothing and never reruns the
// diagnostic.
func (m *Manager) foldTurnFailure(ctx context.Context, checkpoint *domain.SessionMetadata, rec domain.SessionRecord, s ports.ActivitySignal, now time.Time) bool {
	existing := checkpoint.TurnFailure
	if turnFailureClearingEvents[s.Event] {
		if existing != nil && !s.Timestamp.IsZero() && s.Timestamp.After(existing.At) {
			checkpoint.TurnFailure = nil
			return true
		}
		return false
	}
	if s.Event != "stop-failure" || s.State != domain.ActivityIdle || s.TurnFailure == nil {
		return false
	}
	incoming := *s.TurnFailure
	if incoming.At.IsZero() {
		incoming.At = timeOr(s.Timestamp, now)
	}
	if incoming.Source == "" {
		incoming.Source = domain.TurnFailureSourceHook
	}
	if existing != nil && (existing.SameTurn(&incoming) || incoming.At.Before(existing.At)) {
		// A duplicate delivery, or one older than the recorded failure: the
		// record and its one diagnostic stand.
		return false
	}
	path := strings.TrimSpace(s.TranscriptPath)
	if path == "" {
		path = strings.TrimSpace(checkpoint.NativeTranscriptPath)
	}
	incoming.Status = m.diagnoseTurnFailure(ctx, rec.Harness, path, &incoming)
	checkpoint.TurnFailure = &incoming
	return true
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
