package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// The board refreshes a session's PR summary only for events that name the
// session, so every stored change the summary shows must emit one, and a poll
// that rewrites the same values must emit none.
func TestPRSummaryChangesEmitSessionNamedEvents(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "pv")
	r, _ := s.CreateSession(ctx, sampleRecord("pv"))
	now := time.Now().UTC().Truncate(time.Second)
	url := "https://github.com/acme/repo/pull/7"
	pr := domain.PullRequest{
		URL: url, HTMLURL: url, SessionID: r.ID, Number: 7,
		CI: domain.CIPassing, Review: domain.ReviewNone, Mergeability: domain.MergeMergeable,
		Provider: "github", Host: "github.com", Repo: "acme/repo",
		SourceBranch: "feat", TargetBranch: "main", HeadSHA: "head-1", Title: "First title",
		Additions: 3, Deletions: 1, ChangedFiles: 1, Author: "ann",
		UpdatedAt: now, StateChangedAt: now, ObservedAt: now, ReviewObservedAt: now,
	}
	reviews := []domain.PullRequestReview{{ID: "rv-1", Author: "bob", State: domain.ReviewNone, Body: "a few notes", SubmittedAt: now}}
	threads := []domain.PullRequestReviewThread{{ThreadID: "th-1", Path: "main.go", Line: 4, SemanticHash: "h1", UpdatedAt: now}}
	comments := []domain.PullRequestComment{{ThreadID: "th-1", ReviewID: "rv-1", ID: "c-1", Author: "bob", File: "main.go", Line: 4, Body: "rename this", CreatedAt: now}}

	write := func() {
		t.Helper()
		if err := s.WriteSCMObservation(ctx, pr, nil, reviews, threads, comments, ports.ReviewWriteReplace); err != nil {
			t.Fatal(err)
		}
	}
	events := func(run func()) []cdc.Event {
		t.Helper()
		base, err := s.LatestSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		run()
		got, err := s.EventsAfter(ctx, base, 100)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// want reports a change as one pr_updated naming the session, beside any
	// event the change already had.
	want := func(what string, change func()) {
		t.Helper()
		n := 0
		for _, event := range events(func() { change(); write() }) {
			if event.Type == cdc.EventPRUpdated {
				if event.SessionID != string(r.ID) {
					t.Fatalf("%s: pr_updated names session %q, want %q", what, event.SessionID, r.ID)
				}
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%s: pr_updated events = %d, want 1", what, n)
		}
	}
	quiet := func(what string, change func()) {
		t.Helper()
		if got := events(func() { change(); write() }); len(got) != 0 {
			t.Fatalf("%s: events = %+v, want none", what, got)
		}
	}

	write()
	quiet("an unchanged poll", func() {})
	quiet("a poll that only observes again", func() {
		later := now.Add(time.Minute)
		pr.ObservedAt, pr.ReviewObservedAt, pr.UpdatedAt = later, later, later
		threads[0].UpdatedAt = later
	})

	want("a new title", func() { pr.Title = "Second title" })
	want("a push that leaves CI as it was", func() {
		pr.HeadSHA, pr.Additions, pr.Deletions, pr.ChangedFiles = "head-2", 9, 2, 3
	})
	want("a comment moves to another file after the push", func() {
		threads[0].Path, comments[0].File = "renamed.go", "renamed.go"
	})
	want("a comment moves to another line after the push", func() {
		threads[0].Line, comments[0].Line = 8, 8
	})
	want("a new diff size on the same head", func() { pr.Additions, pr.Deletions, pr.ChangedFiles = 14, 2, 4 })
	want("a retargeted base", func() { pr.TargetBranch = "release" })
	want("a renamed head branch", func() { pr.SourceBranch = "feat-2" })
	want("a new author", func() { pr.Author = "cid" })
	want("a new comment-only review", func() {
		reviews = append(reviews, domain.PullRequestReview{ID: "rv-2", Author: "cid", State: domain.ReviewNone, Body: "nit", SubmittedAt: now})
	})
	want("an edited review", func() { reviews[1].Body = "nit, optional" })
	want("a reply in an existing thread", func() {
		comments = append(comments, domain.PullRequestComment{ThreadID: "th-1", ID: "c-2", Author: "ann", File: "main.go", Line: 4, Body: "done", CreatedAt: now})
	})
	want("an edited comment", func() { comments[1].Body = "done in head-2" })
	want("a resolved comment", func() { comments[1].Resolved = true })
	want("a deleted comment", func() { comments = comments[:1] })
	want("a dismissed review", func() { reviews = reviews[:1] })
	quiet("the same poll again", func() {})
}

// Resolving a thread marks its comments resolved even when the thread row
// itself is absent, and the summary reads the resolution from the comments, so
// the comment change alone must name the session.
func TestResolvingAThreadWithoutAThreadRowEmitsSessionNamedEvent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "rt")
	r, _ := s.CreateSession(ctx, sampleRecord("rt"))
	now := time.Now().UTC().Truncate(time.Second)
	url := "https://github.com/acme/repo/pull/12"
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{
		URL: url, SessionID: r.ID, Number: 12, CI: domain.CIPassing, Review: domain.ReviewNone, Mergeability: domain.MergeMergeable,
		Provider: "github", Host: "github.com", Repo: "acme/repo", UpdatedAt: now, StateChangedAt: now, ObservedAt: now, ReviewObservedAt: now,
	}, nil, nil, nil,
		[]domain.PullRequestComment{{ThreadID: "th-9", ID: "c-9", Author: "bob", File: "a.go", Line: 3, Body: "nit", CreatedAt: now}},
		ports.ReviewWriteReplace); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 0} {
		base, err := s.LatestSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.MarkPRReviewThreadResolved(ctx, url, "th-9"); err != nil {
			t.Fatal(err)
		}
		got, err := s.EventsAfter(ctx, base, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != want || (want == 1 && (got[0].Type != cdc.EventPRUpdated || got[0].SessionID != string(r.ID))) {
			t.Fatalf("resolve %d: events = %+v, want %d pr_updated naming %s", i+1, got, want, r.ID)
		}
	}
}

// A job that fails again on the same commit keeps its status but gets a new
// run link, which the PR summary shows; the rerun must name the session.
func TestCheckRerunWithANewLinkEmitsCheckEvent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "pk")
	r, _ := s.CreateSession(ctx, sampleRecord("pk"))
	now := time.Now().UTC().Truncate(time.Second)
	pr := domain.PullRequest{
		URL: "https://github.com/acme/repo/pull/13", SessionID: r.ID, Number: 13, HeadSHA: "head-13",
		CI: domain.CIFailing, Review: domain.ReviewNone, Mergeability: domain.MergeMergeable,
		Provider: "github", Host: "github.com", Repo: "acme/repo", UpdatedAt: now, StateChangedAt: now, ObservedAt: now,
	}
	check := domain.PullRequestCheck{Name: "test", CommitHash: "head-13", Status: domain.PRCheckFailed, URL: "https://github.com/acme/repo/actions/runs/1", CreatedAt: now}
	write := func() []cdc.Event {
		t.Helper()
		base, err := s.LatestSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.WriteSCMObservation(ctx, pr, []domain.PullRequestCheck{check}, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		got, err := s.EventsAfter(ctx, base, 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	write()
	check.URL = "https://github.com/acme/repo/actions/runs/2"
	if got := write(); len(got) != 1 || got[0].Type != cdc.EventPRCheckRecorded || got[0].SessionID != string(r.ID) {
		t.Fatalf("rerun with a new link: events = %+v, want one pr_check_recorded naming %s", got, r.ID)
	}
	if got := write(); len(got) != 0 {
		t.Fatalf("same run again: events = %+v, want none", got)
	}
}

// A PR reported with `ao report --pr-created` has no pr row; its event must say
// which PR it reported, or a listener cannot tell it from usage bookkeeping.
func TestReportedPREventCarriesTheReportedURL(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "pr")
	r, _ := s.CreateSession(ctx, sampleRecord("pr"))
	now := time.Now().UTC().Truncate(time.Second)
	url := "https://github.com/acme/repo/pull/11"
	report := func(id string, outputs ...domain.ReportOutput) []cdc.Event {
		t.Helper()
		base, err := s.LatestSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateReport(ctx, domain.ReportRecord{
			ID: id, SessionID: r.ID, ProjectID: r.ProjectID, Outputs: outputs,
			CreatedAt: now, DeliveryState: domain.ReportPending, AvailableAt: now.Add(time.Minute), RepeatCount: 1,
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.EventsAfter(ctx, base, 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := report("rpt_artifact", domain.ReportOutput{Kind: domain.ReportOutputArtifact, Reference: "notes.md"}); len(got) != 0 {
		t.Fatalf("artifact-only report events = %+v, want none", got)
	}
	got := report("rpt_pr", domain.ReportOutput{Kind: domain.ReportOutputPRCreated, Reference: url})
	if len(got) != 1 || got[0].Type != cdc.EventSessionUpdated || got[0].SessionID != string(r.ID) {
		t.Fatalf("reported PR events = %+v, want one session_updated naming %s", got, r.ID)
	}
	var payload map[string]string
	if err := json.Unmarshal(got[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["id"] != string(r.ID) || payload["reportedPR"] != url {
		t.Fatalf("reported PR payload = %s, want id and reportedPR %s", got[0].Payload, url)
	}
}
