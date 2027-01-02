package review

import (
	"context"
	"reflect"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestReviewerSelectionUsesFocusedProjectModel(t *testing.T) {
	worker := liveWorker()
	worker.ReviewerHarness = ""
	worker.ReviewerConfig = domain.AgentConfig{}
	cfg := domain.ProjectConfig{
		Worker:    domain.RoleOverride{Harness: domain.HarnessClaudeCode, AgentConfig: domain.AgentConfig{Model: "worker"}},
		Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerClaudeCode, AgentConfig: domain.AgentConfig{Model: "old", Effort: "high"}}},
	}
	revision, err := cfg.ReviewerModelConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithReviewerModel(domain.ReviewerClaudeCode, "glm-5.3-flash", revision)
	if err != nil {
		t.Fatal(err)
	}
	eng := newEngineForTest(&fakeStore{}, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{cfg: cfg}, &fakeLauncher{})
	harness, model, fallback, err := eng.reviewerSelection(context.Background(), worker)
	if err != nil || fallback || harness != domain.ReviewerClaudeCode || model.Model != "glm-5.3-flash" || model.Effort != "high" {
		t.Fatalf("focused project reviewer model not selected: %v", err)
	}
	worker.ReviewerConfig.Model = "explicit-session-override"
	_, model, _, err = eng.reviewerSelection(context.Background(), worker)
	if err != nil || model.Model != "explicit-session-override" {
		t.Fatalf("existing session review override changed: %v", err)
	}
}

func TestReviewerSelectionInheritedModelPreservesRoute(t *testing.T) {
	worker := liveWorker()
	worker.ReviewerHarness = ""
	worker.ReviewerConfig = domain.AgentConfig{}
	cfg := domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessClaudeCode, Provider: "https://example.invalid", AgentConfig: domain.AgentConfig{Model: "worker", Effort: "high"}}}
	eng := newEngineForTest(&fakeStore{}, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{cfg: cfg}, &fakeLauncher{})
	h, before, fb, err := eng.reviewerSelection(context.Background(), worker)
	if err != nil || fb {
		t.Fatal(err)
	}
	rev, _ := cfg.ReviewerModelConfigRevision()
	next, err := cfg.WithReviewerModel(h, "glm-5.3-flash", rev)
	if err != nil {
		t.Fatal(err)
	}
	eng = newEngineForTest(&fakeStore{}, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{cfg: next}, &fakeLauncher{})
	h2, after, fb2, err := eng.reviewerSelection(context.Background(), worker)
	before.Model = "glm-5.3-flash"
	if err != nil || h2 != h || fb2 != fb || !reflect.DeepEqual(before, after) || len(next.Reviewers) != 0 {
		t.Fatalf("inherited routing changed: %v", err)
	}
}
