package domain

import (
	"errors"
	"reflect"
	"testing"
)

func TestReviewerModelPatchPreservesEverythingElse(t *testing.T) {
	config := ProjectConfig{
		AgentConfig:  AgentConfig{Model: "shared"},
		Worker:       RoleOverride{Harness: HarnessClaudeCode, AgentConfig: AgentConfig{Model: "worker"}},
		Orchestrator: RoleOverride{Harness: HarnessCodex, AgentConfig: AgentConfig{Model: "orchestrator"}},
		AutoReview:   false, WorkersRequestReview: true, QAMode: "manual", MaxReviewersPerHead: 2,
		Env: map[string]string{"TEST_FOO": "unchanged"},
		Reviewers: []ReviewerConfig{
			{Harness: ReviewerClaudeCode, Provider: "https://example.invalid", AgentConfig: AgentConfig{Model: "old", Effort: "high"}},
			{Harness: ReviewerCodex, AgentConfig: AgentConfig{Model: "other"}},
		},
	}
	revision, err := config.ReviewerModelConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	next, err := config.WithReviewerModel(ReviewerClaudeCode, "glm-5.3-flash", revision)
	if err != nil {
		t.Fatal(err)
	}
	want := config
	want.Reviewers = append([]ReviewerConfig(nil), config.Reviewers...)
	want.Reviewers[0].AgentConfig.Model = "glm-5.3-flash"
	if !reflect.DeepEqual(next, want) || config.Reviewers[0].AgentConfig.Model != "old" {
		t.Fatal("reviewer-only mutation changed unrelated fields or original input")
	}
	if _, err := next.WithReviewerModel(ReviewerClaudeCode, "new", revision); !errors.Is(err, ErrReviewerConfigStale) {
		t.Fatalf("stale revision accepted: %v", err)
	}
}

func TestReviewerModelPatchRefusesAmbiguousOrInvalid(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reviewers []ReviewerConfig
		harness   ReviewerHarness
		model     string
		want      error
	}{
		{"missing target", []ReviewerConfig{{Harness: ReviewerCodex}}, ReviewerClaudeCode, "new", ErrReviewerConfigTarget},
		{"duplicate target", []ReviewerConfig{{Harness: ReviewerClaudeCode}, {Harness: ReviewerClaudeCode}}, ReviewerClaudeCode, "new", ErrReviewerConfigTarget},
		{"nondefault target", []ReviewerConfig{{Harness: ReviewerCodex}, {Harness: ReviewerClaudeCode}}, ReviewerClaudeCode, "new", ErrReviewerConfigTarget},
		{"unknown harness", nil, ReviewerHarness("unknown"), "new", ErrReviewerModelInvalid},
		{"empty model", nil, ReviewerClaudeCode, "", ErrReviewerModelInvalid},
		{"control model", nil, ReviewerClaudeCode, "x\ny", ErrReviewerModelInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ProjectConfig{Reviewers: tc.reviewers}
			revision, _ := cfg.ReviewerModelConfigRevision()
			if _, err := cfg.WithReviewerModel(tc.harness, tc.model, revision); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	cfg := ProjectConfig{Worker: RoleOverride{Harness: HarnessClaudeCode, Provider: "https://example.invalid", AgentConfig: AgentConfig{Model: "worker", Effort: "high"}}}
	revision, _ := cfg.ReviewerModelConfigRevision()
	h, base := cfg.DefaultWorkerReviewer()
	next, err := cfg.WithReviewerModel(ReviewerClaudeCode, "glm-5.3-flash", revision)
	if err != nil {
		t.Fatal(err)
	}
	h2, actual := next.DefaultWorkerReviewer()
	base.Model = "glm-5.3-flash"
	want := cfg
	want.InheritedReviewerModel = &InheritedReviewerModel{Harness: ReviewerClaudeCode, Model: "glm-5.3-flash"}
	if h != h2 || !reflect.DeepEqual(actual, base) || !reflect.DeepEqual(next, want) || len(next.Reviewers) != 0 {
		t.Fatal("inherited effective route or unrelated config changed")
	}
	if _, err := cfg.WithReviewerModel(ReviewerCodex, "new", revision); !errors.Is(err, ErrReviewerConfigInherited) {
		t.Fatalf("mismatched inherited reviewer accepted: %v", err)
	}
	currentRev, _ := next.ReviewerModelConfigRevision()
	if _, err := next.WithoutInheritedReviewerModel(ReviewerClaudeCode, revision); !errors.Is(err, ErrReviewerConfigStale) {
		t.Fatalf("stale clear: %v", err)
	}
	if _, err := next.WithoutInheritedReviewerModel(ReviewerCodex, currentRev); !errors.Is(err, ErrReviewerConfigInherited) {
		t.Fatalf("wrong inherited clear: %v", err)
	}
	cleared, err := next.WithoutInheritedReviewerModel(ReviewerClaudeCode, currentRev)
	if err != nil || !reflect.DeepEqual(cleared, cfg) {
		t.Fatalf("clear failed exact rollback: %v", err)
	}
	if _, err := cleared.WithoutInheritedReviewerModel(ReviewerClaudeCode, revision); !errors.Is(err, ErrReviewerConfigInherited) {
		t.Fatalf("absent clear: %v", err)
	}
	explicit := next
	explicit.Reviewers = []ReviewerConfig{{Harness: ReviewerClaudeCode}}
	explicitRev, _ := explicit.ReviewerModelConfigRevision()
	if _, err := explicit.WithoutInheritedReviewerModel(ReviewerClaudeCode, explicitRev); !errors.Is(err, ErrReviewerConfigInherited) {
		t.Fatalf("explicit clear: %v", err)
	}
	next.Worker.Harness = HarnessCodex
	_, other := next.DefaultWorkerReviewer()
	if other.Model != "worker" {
		t.Fatal("stale override applied to other harness")
	}
}
