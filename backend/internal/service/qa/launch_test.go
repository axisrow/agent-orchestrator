package qa_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
)

type fakeProjects map[string]domain.ProjectRecord

func (p fakeProjects) GetProject(_ context.Context, id string) (domain.ProjectRecord, bool, error) {
	project, ok := p[id]
	return project, ok, nil
}

func TestProjectModeResolverDefaultsToOff(t *testing.T) {
	resolver := qasvc.ProjectModeResolver{Projects: fakeProjects{
		"manual": {Config: domain.ProjectConfig{QAMode: "manual"}},
		"auto":   {Config: domain.ProjectConfig{QAMode: "auto"}},
		"off":    {Config: domain.ProjectConfig{QAMode: "off"}},
		"unset":  {},
		"typo":   {Config: domain.ProjectConfig{QAMode: "yolo"}},
	}}
	cases := []struct {
		project string
		want    qacore.Mode
	}{
		{"manual", qacore.ModeManual},
		{"auto", qacore.ModeAuto},
		{"off", qacore.ModeOff},
		{"unset", qacore.ModeOff},
		{"typo", qacore.ModeOff},
		{"missing", qacore.ModeOff},
		{"", qacore.ModeOff},
	}
	for _, tc := range cases {
		worker := domain.SessionRecord{ProjectID: domain.ProjectID(tc.project)}
		if got := resolver.QAMode(context.Background(), worker); got != tc.want {
			t.Errorf("project %q mode = %q, want %q", tc.project, got, tc.want)
		}
	}
}

type recordingSpawner struct {
	cfgs   []ports.SpawnConfig
	err    error
	spawns int
}

func (s *recordingSpawner) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	s.cfgs = append(s.cfgs, cfg)
	if s.err != nil {
		return domain.Session{}, 0, 0, s.err
	}
	s.spawns++
	return domain.Session{SessionRecord: domain.SessionRecord{ID: domain.SessionID(fmt.Sprintf("qa-%d", s.spawns))}}, 0, 0, nil
}

func TestSpawnConfigExplainsIntegratedScenarioReport(t *testing.T) {
	prompt := qasvc.SpawnConfig(domain.SessionRecord{}, domain.ProjectRecord{}, domain.QARun{}).Prompt
	prompt = strings.Join(strings.Fields(prompt), " ")
	for _, want := range []string{
		"integrationRequired: true", "integration with expectedTarget, runningTarget, evidence",
		"desktop", "daemon", "hostAdapter", "expected and running", "version and build",
		"compatibility declaration and compatibilityEvidence",
		"If a running identity cannot be independently read, do not invent it: record the scenario as blocked",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("QA prompt lacks %q", want)
		}
	}
}

// The QA worker session is review-only, so it can never commit, push or
// merge, and its prompt names the pass, the PR, the commit and the submit
// command.
func TestSessionLauncherStartsAReviewOnlyQASession(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	spawner := &recordingSpawner{}
	svc := f.service(f.store, qacore.ModeManual, qasvc.SessionLauncher{Sessions: spawner, Store: f.store})

	res, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || !res.Created || len(spawner.cfgs) != 1 {
		t.Fatalf("trigger created=%t err=%v spawned=%d, want one session", res.Created, err, len(spawner.cfgs))
	}
	cfg := spawner.cfgs[0]
	if !cfg.ReviewOnly || !cfg.AutoReviewOff || cfg.Kind != domain.KindWorker || cfg.ProjectID != "mer" || cfg.Branch != "" || cfg.Harness != domain.HarnessClaudeCode {
		t.Fatalf("QA session config = %+v, want a review-only worker of the worker's project with code review off, on its own branch", cfg)
	}
	for _, want := range []string{res.Run.ID, prURL, oldSHA, string(f.worker), "ao qa submit", "--report -", "detached"} {
		if !strings.Contains(cfg.Prompt, want) {
			t.Fatalf("QA prompt lacks %q:\n%s", want, cfg.Prompt)
		}
	}
	if res.Run.QASessionID != "qa-1" {
		t.Fatalf("pass links QA session %q, want the spawned qa-1", res.Run.QASessionID)
	}
	if stored, _, _ := f.store.GetQARun(f.ctx, res.Run.ID); stored.QASessionID != "qa-1" {
		t.Fatalf("stored pass links QA session %q, want the spawned qa-1", stored.QASessionID)
	}
	if f.launcher.count() != 0 {
		t.Fatalf("the fixture launcher was called %d times, want the session launcher only", f.launcher.count())
	}
}

// A QA session that cannot be started ends its pass as launch_failed, which
// frees the PR head for another attempt.
func TestSessionLauncherFailureEndsThePass(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	spawner := &recordingSpawner{err: errors.New("worktree could not be created")}
	svc := f.service(f.store, qacore.ModeManual, qasvc.SessionLauncher{Sessions: spawner, Store: f.store})

	if _, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual); err == nil {
		t.Fatal("trigger with a failing spawner succeeded, want an error")
	}
	runs := runsOf(t, f.store, f.worker)
	if len(runs) != 1 || runs[0].Status != domain.ReviewRunFailed || runs[0].FailureReason != qasvc.FailureLaunchFailed {
		t.Fatalf("runs = %+v, want one launch_failed pass", runs)
	}

	spawner.err = nil
	again, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || !again.Created || again.Run.ID == runs[0].ID {
		t.Fatalf("trigger after a failed launch created=%t run=%+v err=%v, want a new pass", again.Created, again.Run, err)
	}
}

func TestProjectConfigRejectsUnknownQAMode(t *testing.T) {
	for _, mode := range []string{"", "off", "manual", "auto"} {
		if err := (domain.ProjectConfig{QAMode: mode}).Validate(); err != nil {
			t.Errorf("qaMode %q: %v", mode, err)
		}
	}
	if err := (domain.ProjectConfig{QAMode: "yolo"}).Validate(); err == nil {
		t.Fatal("unknown qaMode validated, want an error")
	}
}
