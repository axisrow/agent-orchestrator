package reviewbot

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type accounts struct{ used []string }

func (a *accounts) ReviewSubscription(_ context.Context, id string, _ domain.AgentAccountProvider, _ string) (string, domain.AgentAccountLimits, error) {
	a.used = append(a.used, id)
	limits := domain.AgentAccountLimits{Windows: []domain.AgentAccountLimitWindow{{UsedPercent: 52}}}
	switch id {
	case "unknown":
		limits.Windows = nil
	case "exhausted":
		limits.Windows[0].UsedPercent = 100
	case "paid":
		limits.ExtraUsage = &domain.AgentAccountExtraUsage{Enabled: true}
	}
	return "/account", limits, nil
}

type snapshotRunner struct{ prompt string }

func (r *snapshotRunner) ReviewSnapshot(_ context.Context, _ string, prompt string) ([]byte, error) {
	r.prompt = prompt
	return []byte(`{"verdict":"approved","body":"ok","findings":[],"coverage":"complete"}`), nil
}

func TestNativeSubscriptionPreflight(t *testing.T) {
	a := &accounts{}
	r := &snapshotRunner{}
	n := Native{Accounts: a, Engine: &reviewcore.Engine{}, Runner: func(p Profile, home string) ports.BotSnapshotReviewer {
		if home != "/account" || p.AccountID != "authorized" {
			t.Fatal(p, home)
		}
		return r
	}}
	for _, id := range []string{"unknown", "paid", "exhausted"} {
		n.Profiles = append(n.Profiles, Profile{AccountID: id, Harness: domain.ReviewerClaudeCode, Model: "review-1"})
	}
	j := domain.StandaloneReview{Run: domain.ReviewRun{PRURL: scope.URL(12), TargetSHA: target(12).Head}, BaseSHA: target(12).Base}
	if _, _, _, err := n.Review(t.Context(), j, snapshot(), nil); !errors.Is(err, ErrQuota) || r.prompt != "" {
		t.Fatal(err)
	}
	n.Profiles = append(n.Profiles, Profile{AccountID: "authorized", Harness: domain.ReviewerClaudeCode, Model: "review-1"})
	res, h, model, err := n.Review(t.Context(), j, snapshot(), nil)
	if err != nil || res.Verdict != "approved" || model != "review-1" || h != domain.ReviewerClaudeCode || !strings.Contains(r.prompt, "untrusted evidence") || !strings.Contains(r.prompt, j.BaseSHA) || !strings.Contains(r.prompt, j.Run.TargetSHA) {
		t.Fatal(err, r.prompt)
	}
	j.Run.SessionID = "worker"
	if _, _, _, err := n.Review(t.Context(), j, snapshot(), nil); !errors.Is(err, ErrRunner) {
		t.Fatal("worker attached")
	}
}

type originStore struct {
	rec   domain.SessionRecord
	pr    domain.PullRequest
	owner domain.SessionID
	sent  int
}

func (s *originStore) PROwner(context.Context, string) (domain.SessionID, bool, error) {
	return s.owner, true, nil
}

func (s *originStore) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return s.rec, true, nil
}

func (s *originStore) ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error) {
	return []domain.PullRequest{s.pr}, nil
}

func (s *originStore) SendSemantic(context.Context, domain.SessionID, string, string) error {
	s.sent++
	return nil
}

func TestOriginReceiptRequiresUnchangedWorkerConversation(t *testing.T) {
	rev := target(12)
	s := &originStore{owner: "owner", rec: domain.SessionRecord{ID: "owner", Kind: domain.KindWorker, AutoInjectReview: true, Activity: domain.Activity{State: domain.ActivityIdle}, Metadata: domain.SessionMetadata{Branch: rev.HeadRef, AgentSessionID: "original", AgentSessionIDLaunchID: "gen", RuntimeLaunchID: "gen"}}, pr: domain.PullRequest{URL: scope.URL(12), Number: 12, HeadSHA: rev.Head, BaseSHA: rev.Base, SourceBranch: rev.HeadRef, SessionID: "owner"}}
	x := LocalExecutor{Scope: scope, Store: s, Sender: s}
	if _, err := x.Resolve(t.Context(), rev); !errors.Is(err, ErrOwner) {
		t.Fatal("guessed owner")
	}
	receipt := Origin{Number: 12, Head: rev.Head, Base: rev.Base, SessionID: "owner", Branch: rev.HeadRef, Generation: "gen", Conversation: "original"}
	x.Origins = []Origin{receipt}
	if err := x.Deliver(t.Context(), rev, "owner", "corr", "evidence"); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*originStore){
		func(s *originStore) { s.owner = "other" }, func(s *originStore) { s.rec.Metadata.RuntimeLaunchID = "restart" }, func(s *originStore) { s.rec.Metadata.AgentSessionID = "forked" }, func(s *originStore) { s.rec.AutoInjectReview = false }, func(s *originStore) { s.rec.ReviewOnly = true }, func(s *originStore) { s.pr.HeadSHA = "stale" }, func(s *originStore) { s.rec.IsTerminated = true },
	} {
		candidate := *s
		change(&candidate)
		x.Store = &candidate
		if err := x.Deliver(t.Context(), rev, "owner", "corr", "evidence"); !errors.Is(err, ErrOwner) {
			t.Error("wrong recipient")
		}
	}
	x.Store = s
	x.Origins = append(x.Origins, receipt)
	if _, err := x.Resolve(t.Context(), rev); !errors.Is(err, ErrOwner) || s.sent != 1 {
		t.Fatal("ambiguous receipt")
	}
	if !rev.Valid(scope) || scope.Repository != bot.PilotRepository {
		t.Fatal("pilot invalid")
	}
}
