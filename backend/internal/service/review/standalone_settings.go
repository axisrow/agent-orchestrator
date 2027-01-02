package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// standaloneSettings selects preferences only. Standalone review cannot
// inherit worker permissions, environment, MCP, plugin paths or instructions.
func (q *standaloneQueue) standaloneSettings(ctx context.Context, ref ports.SCMPRRef, projectID string) (domain.AgentConfig, error) {
	reviewer := domain.ReviewerConfig{Harness: domain.ReviewerClaudeCode}
	if projectID == "" {
		root, err := os.OpenRoot(q.dir)
		if err != nil {
			return domain.AgentConfig{}, fmt.Errorf("%w: cannot read standalone review defaults", ErrInvalid)
		}
		defer func() { _ = root.Close() }()
		if info, err := root.Lstat("review-defaults.json"); err == nil {
			if !info.Mode().IsRegular() || info.Size() > 65536 {
				return domain.AgentConfig{}, fmt.Errorf("%w: cannot read review-defaults.json", ErrInvalid)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return domain.AgentConfig{}, fmt.Errorf("%w: cannot read review-defaults.json", ErrInvalid)
		}
		file, err := root.Open("review-defaults.json")
		if err == nil {
			defer func() { _ = file.Close() }()
			info, statErr := file.Stat()
			if statErr != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
				return domain.AgentConfig{}, fmt.Errorf("%w: cannot read review-defaults.json", ErrInvalid)
			}
			data, readErr := io.ReadAll(io.LimitReader(file, 65537))
			if readErr != nil || len(data) > 65536 || json.Unmarshal(data, &reviewer) != nil {
				return domain.AgentConfig{}, fmt.Errorf("%w: cannot read review-defaults.json", ErrInvalid)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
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
	if reviewer.Harness != domain.ReviewerClaudeCode || reviewer.Provider != "" {
		return domain.AgentConfig{}, fmt.Errorf("%w: standalone review requires Claude Code preferences without a provider override", ErrInvalid)
	}
	if err := domain.ValidateStandaloneReviewPreferences(cfg.Model, cfg.Effort); err != nil {
		return domain.AgentConfig{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return cfg, nil
}
