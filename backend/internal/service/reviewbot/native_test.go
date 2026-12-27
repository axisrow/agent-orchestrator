package reviewbot

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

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

func TestNativeEvidenceRequiresLiteralChangedLine(t *testing.T) {
	good := domain.ReviewRun{Verdict: domain.VerdictChangesRequested, Body: `{"coverage":"complete","body":"fix"}`,
		Findings: []domain.ReviewFinding{{Path: "x", Line: 2, Body: `{"severity":"high","evidence":"value","body":"guard nil"}`}}}
	result, err := submittedEvidence(good, snapshot())
	if err != nil || len(result.Findings) != 1 || result.Findings[0].Evidence != "value" {
		t.Fatal(result, err)
	}
	for _, bad := range []string{
		"invented",
		`{"severity":"high","evidence":"wrong","body":"guard nil"}`,
		`{"severity":"high","evidence":"value","body":"guard nil","path":"x"}`,
		good.Findings[0].Body + " {}",
	} {
		run := good
		run.Findings = []domain.ReviewFinding{{Path: "x", Line: 2, Body: bad}}
		if _, err := submittedEvidence(run, snapshot()); !errors.Is(err, bot.ErrEvidence) {
			t.Fatal("accepted invalid evidence", err)
		}
	}
	for _, bad := range []string{"plain text", good.Body + " {}", strings.Replace(good.Body, "complete", "incomplete", 1), `{"body":"ok","coverage":"complete","verdict":"approved"}`} {
		run := good
		run.Body = bad
		if _, err := submittedEvidence(run, snapshot()); !errors.Is(err, bot.ErrEvidence) {
			t.Fatal("accepted incomplete or conflicting result", err)
		}
	}
}
