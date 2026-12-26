package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// standaloneSettings selects preferences only. Standalone review cannot
// inherit worker permissions, environment, MCP, plugin paths or instructions.
func (q *standaloneQueue) standaloneSettings(ctx context.Context, ref ports.SCMPRRef, projectID string) (domain.AgentConfig, error) {
	reviewer := domain.ReviewerConfig{Harness: domain.ReviewerClaudeCode}
	if projectID == "" {
		data, err := os.ReadFile(filepath.Join(q.dir, "review-defaults.json"))
		if err == nil {
			err = json.Unmarshal(data, &reviewer)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return domain.AgentConfig{}, fmt.Errorf("%w: cannot read review-defaults.json", ErrInvalid)
		}
	} else {
		p, ok, err := q.store.GetProject(ctx, projectID)
		if err != nil || !ok || !p.ArchivedAt.IsZero() || len(p.Config.Reviewers) == 0 {
			return domain.AgentConfig{}, fmt.Errorf("%w: select an active project with a configured reviewer", ErrInvalid)
		}
		raw := p.Config.CanonicalRepoURL
		if raw == "" {
			raw = p.RepoOriginURL
		}
		repo, err := domain.ParseRepositoryIdentity(raw)
		if err != nil || repo.Host != ref.Repo.Host || !strings.EqualFold(repo.Namespace+"/"+repo.Name, ref.Repo.Repo) {
			return domain.AgentConfig{}, fmt.Errorf("%w: reviewer settings must match the PR repository", ErrInvalid)
		}
		reviewer = p.Config.Reviewers[0]
	}
	cfg := domain.AgentConfig{Model: reviewer.AgentConfig.Model, Effort: reviewer.AgentConfig.Effort}
	if reviewer.Harness != domain.ReviewerClaudeCode || reviewer.Provider != "" || strings.HasPrefix(cfg.Model, "-") || strings.HasPrefix(cfg.Effort, "-") ||
		strings.ContainsAny(cfg.Model+cfg.Effort, "\x00 \n\r\t") {
		return domain.AgentConfig{}, fmt.Errorf("%w: standalone review requires Claude Code model and effort settings without a provider override", ErrInvalid)
	}
	return cfg, nil
}
