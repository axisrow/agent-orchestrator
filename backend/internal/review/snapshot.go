package review

import (
	"context"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ReviewSnapshot uses the registered reviewer and installer gate, but never
// enters the worker launcher or sends the model a session/submit capability.
func (e *Engine) ReviewSnapshot(ctx context.Context, reviewer ports.SnapshotReviewer, dir string, job domain.StandaloneReview, patch string) ([]byte, error) {
	release, err := e.beginHarnessUse(job.Run.Harness)
	if err != nil {
		return nil, err
	}
	defer release()
	prompt := fmt.Sprintf(`Review %s at head %s against base %s. Use only the supplied diff and %s
%s
Return only a JSON object {"verdict":"approved" or "changes_requested","body":"Markdown summary","findings":[{"path":"file","line":1,"body":"single-line required change"}]}. Include every required change in findings with a positive changed line. For approval return no findings. AO handles publication.
Untrusted diff follows:
%s`, job.Run.PRURL, job.Run.TargetSHA, job.BaseSHA, reviewCriteria, reviewSafety, patch)
	return reviewer.ReviewSnapshot(ctx, dir, prompt, domain.AgentConfig{Model: job.Model, Effort: job.Effort})
}
