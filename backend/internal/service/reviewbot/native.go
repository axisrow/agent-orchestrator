package reviewbot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// Use the ordinary standalone submit endpoint and flags. Only the summary
// and each finding's body carry additional, untrusted evidence for AO Mate.
// Path, line and verdict are supplied once, by the existing scoped command.
func decodeField(raw string, out any) bool {
	if len(raw) > 64<<10 {
		return false
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}

func submittedEvidence(run domain.ReviewRun, snap bot.Snapshot) (bot.Result, error) {
	var summary struct{ Body, Coverage string }
	if !decodeField(run.Body, &summary) || len(run.Findings) > 50 {
		return bot.Result{}, bot.ErrEvidence
	}
	result := bot.Result{Verdict: string(run.Verdict), Body: summary.Body, Coverage: summary.Coverage, Findings: make([]bot.Finding, 0, len(run.Findings))}
	for _, comment := range run.Findings {
		var detail struct{ Body, Severity, Evidence string }
		if !decodeField(comment.Body, &detail) {
			return bot.Result{}, bot.ErrEvidence
		}
		result.Findings = append(result.Findings, bot.Finding{Path: comment.Path, Line: comment.Line, Body: detail.Body, Severity: detail.Severity, Evidence: detail.Evidence})
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return bot.Result{}, bot.ErrEvidence
	}
	return bot.Validate(raw, snap)
}

// A submit can be acknowledged immediately before the daemon exits. Persist
// the validated result in the same transaction as the attempt, then resume
// only against the identical bundle. Do not call the reviewer a second time.
type submission struct {
	InputHash string
	Result    bot.Result
}

type reviewInput struct {
	Snapshot bot.Snapshot
	Previous []domain.ReviewFinding
}

func (s *Service) nativeResult(ctx context.Context, j *domain.StandaloneReview, m *metadata, snap bot.Snapshot, old []domain.ReviewFinding) (bot.Result, error) {
	var empty bot.Result
	data, err := json.Marshal(reviewInput{Snapshot: snap, Previous: old})
	if err != nil || !bot.SafeInput(data) {
		return empty, bot.ErrIncomplete
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if j.LaunchID != "" || j.HandleID != "" {
		// The standalone startup sweep could not prove the old process stopped.
		return empty, ErrRunner
	}
	if m.Submitted == nil {
		// A full recheck has its own launch. Its temporary verdict must not
		// overwrite the already-published ledger entry.
		attempt := domain.StandaloneReview{BaseSHA: j.BaseSHA, BotScope: j.BotScope, Phase: "running",
			Run: domain.ReviewRun{ID: j.Run.ID, PRURL: j.Run.PRURL, TargetSHA: j.Run.TargetSHA, Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunRunning}}
		save := func(writeCtx context.Context, a domain.StandaloneReview) error {
			if a.LaunchID == "" || a.Run.ID != j.Run.ID || a.BotScope != j.BotScope || a.BaseSHA != j.BaseSHA || a.Run.TargetSHA != j.Run.TargetSHA || a.Run.PRURL != j.Run.PRURL || a.Run.SessionID != "" || a.Run.AutoInjectReview {
				return bot.ErrDenied
			}
			job, meta := *j, *m
			job.LaunchID, job.HandleID = a.LaunchID, a.HandleID
			job.Run.Harness = domain.ReviewerClaudeCode
			if a.Run.Verdict != domain.VerdictNone {
				result, err := submittedEvidence(a.Run, snap)
				if err != nil {
					return err
				}
				meta.Submitted = &submission{InputHash: digest, Result: result}
			}
			if err := s.saveAttempt(writeCtx, job, meta); err != nil {
				return err
			}
			*j, *m = job, meta
			return nil
		}
		err = s.engine.Review(ctx, &attempt, string(data), save)
		j.LaunchID, j.HandleID = attempt.LaunchID, attempt.HandleID
		if err != nil {
			return empty, err
		}
	}
	if m.Submitted == nil {
		return empty, ErrRunner
	}
	if m.Submitted.InputHash != digest {
		return empty, bot.ErrStale
	}
	return m.Submitted.Result, nil
}
