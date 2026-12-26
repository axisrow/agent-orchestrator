package store_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestPassportHistory(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	seedProject(t, s, "demo")
	worker := func(run, route, model, effort string) domain.SessionRecord {
		rec := sampleRecord("demo")
		rec.Metadata.Model = model
		rec.Metadata.Effort = effort
		rec.Metadata.Prompt = "Opus secret"
		rec.IssueID = "559"
		r, err := s.CreateSession(ctx, rec)
		if err != nil {
			t.Fatal(err)
		}
		r.Metadata.RuntimeLaunchID = run
		r.Metadata.ProviderBaseURL = route
		r.Metadata.ProviderModel = model
		if err := s.UpdateSession(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := worker("run-a", "https://glm.invalid/secret?token=secret", "glm", "high")
	b := worker("run-b", "https://other.invalid", "second", "low")
	now := time.Now().UTC()
	source := seedUsageSource(t, s, a, now)
	ev := anthropicUsageEvent("obs1", 1, 2, 3, 4)
	ev.ModelID = "glm-reported"
	ev.BillingProviderID = "zai"
	ev.BillingProviderSource = domain.UsageBillingProviderObserved
	if err := s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now}, []domain.ModelUsageEvent{ev}); err != nil {
		t.Fatal(err)
	}
	pr := domain.PullRequest{URL: "https://github.com/acme/demo/pull/42", Number: 42, HeadSHA: strings.Repeat("a", 40), SessionID: a.ID, Title: "I am Opus", UpdatedAt: now, ObservedAt: now}
	reviews := []domain.PullRequestReview{{ID: "r", Author: "reviewer", State: domain.ReviewApproved, TargetSHA: pr.HeadSHA, SubmittedAt: now, Body: "secret"}}
	write := func() {
		t.Helper()
		if err := s.WriteSCMObservation(ctx, pr, nil, reviews, nil, nil, ports.ReviewWriteReplace); err != nil {
			t.Fatal(err)
		}
	}
	read := func() domain.PRPassport {
		t.Helper()
		svc := prsvc.NewActionService(prsvc.ActionDeps{Store: s})
		p, err := svc.Passport(ctx, "42", pr.URL)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "Opus") || strings.Contains(string(raw), "secret") {
			t.Fatalf("leak: %s", raw)
		}
		return p
	}
	write()
	write()
	first := read()
	if len(first.Associations) != 1 ||
		len(first.Configurations) != 1 ||
		first.Configurations[0].RouteHost != "glm.invalid" ||
		first.Configurations[0].RequestedModel != "glm" ||
		len(first.SessionUsage) != 1 ||
		first.SessionUsage[0].Provider != "zai" ||
		first.SessionUsage[0].Model != "glm-reported" ||
		first.BackendModel != "unknown" ||
		len(first.Reviews) != 1 ||
		!first.Reviews[0].MatchesHead {
		t.Fatalf("initial %+v", first)
	}
	if _, err := s.UpdateSessionModel(ctx, a.ID, "switched"); err != nil {
		t.Fatal(err)
	}
	pr.Title = "edited into Opus"
	write()
	if len(read().Configurations) != 1 {
		t.Fatal("same head acquired later settings")
	}
	pr.HeadSHA = strings.Repeat("b", 40)
	reviews = nil
	write()
	pr.SessionID = b.ID
	if _, err := s.ClaimPR(ctx, pr, nil, nil, nil, nil, ports.ReviewWriteReplace, true); err != nil {
		t.Fatal(err)
	}
	pr.Merged = true
	pr.MergeCommitSHA = strings.Repeat("c", 40)
	pr.MergedBy = "shared-bot"
	write()
	write()
	before := read()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	write()
	after := read()
	x, _ := json.Marshal(before)
	y, _ := json.Marshal(after)
	if string(x) != string(y) {
		t.Fatalf("replay changed report %s -> %s", x, y)
	}
	if len(after.Associations) != 3 ||
		len(after.Configurations) != 3 ||
		after.Configurations[1].RunID != "run-b" ||
		after.Configurations[1].RouteHost != "other.invalid" ||
		after.Configurations[1].Effort != "low" ||
		after.Configurations[2].RequestedModel != "switched" ||
		len(after.Reviews) != 1 ||
		after.Reviews[0].MatchesHead ||
		after.Reviews[0].Reviewer != "reviewer" ||
		after.MergeActor != "shared-bot" ||
		after.OwnerAuthorization != "unknown" {
		t.Fatalf("history %s", y)
	}
}

func TestPassportChatGeneration(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	seedProject(t, s, "chat")
	rec := sampleRecord("chat")
	rec.Mode = domain.SessionModeChat
	rec.Metadata.ControllerGeneration = "current"
	r, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, err = s.CreateConversation(ctx, "conv", domain.ConversationScopeSession, r.ProjectID, r.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, gen := range []string{"old", "current", "current"} {
		if err := s.AdoptProviderTurn(ctx, "conv", r.ID, gen, "turn-"+gen, "provider-"+gen, now); err != nil {
			t.Fatal(err)
		}
	}
	pr := domain.PullRequest{URL: "https://github.com/acme/demo/pull/42", Number: 42, HeadSHA: strings.Repeat("a", 40), SessionID: r.ID, UpdatedAt: now, ObservedAt: now}
	if err := s.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	p, found, err := s.PRPassport(ctx, pr.URL, 42)
	if err != nil || !found || len(p.Configurations) != 2 || p.Configurations[1].TurnID != "turn-current" || p.Configurations[1].RunID != "current" {
		t.Fatalf("configurations %+v found %v err %v", p.Configurations, found, err)
	}
}
