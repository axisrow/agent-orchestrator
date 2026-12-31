package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Retain the provider receipts across daemon restarts. Simulate losing the
// first response after the mock has already accepted the check.
type mockPassportChecks struct {
	checks    map[[2]string]domain.PassportSummary
	writes    int
	lookupErr error
}

func (m *mockPassportChecks) Lookup(_ context.Context, url, head string) (domain.PassportSummary, bool, error) {
	p, ok := m.checks[[2]string{url, head}]
	return p, ok, m.lookupErr
}

func (m *mockPassportChecks) Put(_ context.Context, url string, p domain.PassportSummary) error {
	m.writes++
	m.checks[[2]string{url, p.HeadSHA}] = p
	if m.writes == 1 {
		return context.DeadlineExceeded
	}
	return nil
}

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
	// Another Claude Code worker has distinct launch settings, no usage
	// evidence, and no proven actor even when the title names one.
	other := pr
	other.SessionID = b.ID
	other.Number = 43
	other.URL = "https://github.com/acme/demo/pull/43"
	other.Merged = true
	other.Title = "merged by owner with Opus"
	if err := s.WriteSCMObservation(ctx, other, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	second, err := prsvc.NewActionService(prsvc.ActionDeps{Store: s}).Passport(ctx, "43", other.URL)
	if err != nil || len(second.Configurations) != 1 || second.Configurations[0].Harness != first.Configurations[0].Harness ||
		second.Configurations[0].RouteHost != "other.invalid" || second.Configurations[0].Effort != "low" ||
		len(second.SessionUsage) != 0 || second.BackendModel != "unknown" || second.MergeActor != "unknown" || second.OwnerAuthorization != "unknown" {
		t.Fatalf("other worker %+v err=%v", second, err)
	}
	publisher := &mockPassportChecks{checks: map[[2]string]domain.PassportSummary{}}
	publish := func(head string) error {
		svc := prsvc.NewActionService(prsvc.ActionDeps{Store: s})
		return svc.PublishPassport(ctx, "42", pr.URL, head, publisher)
	}
	if err := publish(first.HeadSHA); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost response: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSessionModel(ctx, a.ID, "switched"); err != nil {
		t.Fatal(err)
	}
	ev.ModelID = "later-model"
	ev.SourceEventKey = "obs2"
	if err := s.ApplyUsageChunk(ctx, source.ID, 10, now, domain.SourceCursorState{ByteOffset: 20, State: domain.UsageSourceActive, UpdatedAt: now.Add(time.Second)}, []domain.ModelUsageEvent{ev}); err != nil {
		t.Fatal(err)
	}
	pr.Title = "edited into Opus"
	write()
	if p := read(); !reflect.DeepEqual(p.SessionUsage, first.SessionUsage) {
		t.Errorf("later usage changed an existing head: %+v", p.SessionUsage)
	}
	if len(read().Configurations) != 1 {
		t.Fatal("same head acquired later settings")
	}
	if err := publish(first.HeadSHA); err != nil || publisher.writes != 1 {
		t.Errorf("restart retry: writes=%d err=%v", publisher.writes, err)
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
	pr.MergedBy = "  "
	write()
	if got := read().MergeActor; got != "unknown" {
		t.Errorf("blank actor: %q", got)
	}
	pr.MergedBy = "shared-bot"
	write()
	pr.MergedBy = ""
	write()
	if err := publish(first.HeadSHA); !errors.Is(err, prsvc.ErrPRHeadChanged) {
		t.Errorf("stale publish: %v", err)
	}
	publisher.lookupErr = errors.New("unavailable")
	if err := publish(pr.HeadSHA); !errors.Is(err, publisher.lookupErr) || publisher.writes != 1 {
		t.Errorf("uncertain lookup: writes=%d err=%v", publisher.writes, err)
	}
	publisher.lookupErr = nil
	for range 2 {
		if err := publish(pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
	}
	check := publisher.checks[[2]string{pr.URL, pr.HeadSHA}]
	if len(publisher.checks) != 2 || publisher.writes != 2 || check.Workers != 2 || check.Number != 42 || check.Digest == "" {
		t.Errorf("published checks: %+v", publisher)
	}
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
	if len(after.SessionUsage) != 3 || after.SessionUsage[0].HeadSHA != first.HeadSHA ||
		after.SessionUsage[2].HeadSHA != pr.HeadSHA || after.SessionUsage[2].Model != "later-model" ||
		len(after.Associations) != 3 ||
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

func TestPassportReconcile(t *testing.T) {
	for _, tc := range []string{"rename", "rename-existing", "rename-late-open", "late-open", "late-open-with-test-merge"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			s := newTestStore(t)
			seedProject(t, s, "demo")
			rec := sampleRecord("demo")
			rec.Metadata.RuntimeLaunchID = "run"
			rec.Metadata.Model = "first"
			session, err := s.CreateSession(ctx, rec)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			oldURL := "https://github.com/old/demo/pull/42"
			head, merge := strings.Repeat("b", 40), strings.Repeat("c", 40)
			pr := domain.PullRequest{URL: oldURL, Number: 42, SessionID: session.ID, HeadSHA: head,
				Provider: "github", Host: "github.com", Repo: "old/demo",
				Merged: true, MergedBy: "bot", MergeCommitSHA: merge, MergedAtProvider: now, UpdatedAt: now, ObservedAt: now}
			write := func(reviews ...domain.PullRequestReview) {
				t.Helper()
				if err := s.WriteSCMObservation(ctx, pr, nil, reviews, nil, nil, ports.ReviewWriteReplace); err != nil {
					t.Fatal(err)
				}
			}
			write(domain.PullRequestReview{ID: "ok", Author: "reviewer", State: domain.ReviewApproved, TargetSHA: head, SubmittedAt: now})
			read := func(url string) domain.PRPassport {
				t.Helper()
				p, found, err := s.PRPassport(ctx, url, 42)
				if err != nil || !found {
					t.Fatalf("read %s: found=%v err=%v", url, found, err)
				}
				return p
			}
			before := read(oldURL)
			if len(before.Configurations) != 1 || len(before.Reviews) != 1 || before.MergeActor != "bot" {
				t.Fatalf("bad fixture %+v", before)
			}
			if _, err := s.UpdateSessionModel(ctx, session.ID, "later"); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(tc, "rename") {
				pr.URL = "https://github.com/new/demo/pull/42"
				pr.Repo = "new/demo"
				pr.MergedBy = ""
				if tc == "rename-existing" {
					write()
				}
				pr.URLAlias = oldURL
				pr.ProviderID = "stable"
			}
			if strings.Contains(tc, "late-open") {
				pr.HeadSHA = strings.Repeat("a", 40)
				pr.Merged = false
				pr.MergedBy = ""
				pr.MergedAtProvider = time.Time{}
				pr.MergeCommitSHA = ""
				if tc == "late-open-with-test-merge" {
					pr.MergeCommitSHA = strings.Repeat("d", 40)
				}
			}
			write()
			before.URL = pr.URL
			for _, url := range []string{oldURL, pr.URL} {
				after := read(url)
				row, found, err := s.GetPR(ctx, url)
				if err != nil || !found || !row.MergedAtProvider.Equal(now) {
					t.Errorf("lost provider merge time for %s: %v %v", url, row.MergedAtProvider, err)
				}
				if !reflect.DeepEqual(after, before) {
					t.Fatalf("%s: before %+v after %+v", url, before, after)
				}
			}
		})
	}
}

// Fail the last write to verify neither the new head nor its association
// escapes the transaction when its merge provenance cannot be saved.
func TestMarkPRMergedRollsBackPassport(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	seedProject(t, s, "demo")
	session, err := s.CreateSession(ctx, sampleRecord("demo"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pr := domain.PullRequest{URL: "https://github.com/acme/demo/pull/42", Number: 42, SessionID: session.ID, HeadSHA: strings.Repeat("a", 40), UpdatedAt: now, ObservedAt: now}
	if err := s.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TRIGGER reject_actor BEFORE INSERT ON passport_merge BEGIN SELECT RAISE(ABORT,'actor write failed'); END"); err != nil {
		t.Fatal(err)
	}
	outcome := ports.SCMPRObservation{Merged: true, HeadSHA: strings.Repeat("b", 40), MergeCommitSHA: strings.Repeat("c", 40), MergedBy: "bot"}
	if err := s.MarkPRMerged(ctx, pr.URL, outcome, now); err == nil || !strings.Contains(err.Error(), "actor write failed") {
		t.Fatalf("unexpected write result: %v", err)
	}
	p, found, err := s.PRPassport(ctx, pr.URL, pr.Number)
	if err != nil || !found || p.Merged || p.HeadSHA != pr.HeadSHA || len(p.Associations) != 1 {
		t.Fatalf("partial write: %+v found=%v err=%v", p, found, err)
	}
}

func TestPassportHeadOrder(t *testing.T) {
	for _, tc := range []string{"provider", "observed", "stale-claim", "merged-claim", "missing-time", "missing-time-claim"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			s := newTestStore(t)
			seedProject(t, s, "order")
			w, err := s.CreateSession(ctx, sampleRecord("order"))
			if err != nil {
				t.Fatal(err)
			}
			z, err := s.CreateSession(ctx, sampleRecord("order"))
			if err != nil {
				t.Fatal(err)
			}
			t1 := time.Unix(100, 0).UTC()
			t2 := time.Unix(200, 0).UTC()
			t3 := time.Unix(300, 0).UTC()
			t4 := time.Unix(400, 0).UTC()
			a := domain.PullRequest{URL: "https://github.com/acme/demo/pull/42", Number: 42, SessionID: w.ID, HeadSHA: strings.Repeat("a", 40), UpdatedAt: t1, ObservedAt: t1, UpdatedAtProvider: t1}
			b := a
			b.HeadSHA = strings.Repeat("b", 40)
			b.UpdatedAt, b.ObservedAt, b.UpdatedAtProvider = t2, t2, t2
			if tc == "observed" {
				a.UpdatedAtProvider, b.UpdatedAtProvider = time.Time{}, time.Time{}
			}
			if tc == "merged-claim" {
				b.Merged, b.MergedBy, b.MergeCommitSHA = true, "bot", strings.Repeat("c", 40)
			}
			approval := domain.PullRequestReview{ID: "review-a", Author: "reviewer", State: domain.ReviewApproved, TargetSHA: a.HeadSHA, SubmittedAt: t1}
			write := func(pr domain.PullRequest, reviews ...domain.PullRequestReview) {
				t.Helper()
				if err := s.WriteSCMObservation(ctx, pr, nil, reviews, nil, nil, ports.ReviewWriteReplace); err != nil {
					t.Fatal(err)
				}
			}
			svc := prsvc.NewActionService(prsvc.ActionDeps{Store: s})
			read := func() domain.PRPassport {
				t.Helper()
				p, err := svc.Passport(ctx, "42", a.URL)
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			write(a, approval)
			write(b)
			if strings.HasPrefix(tc, "missing-time") {
				// A partial refresh advances the local clock but has no provider time.
				b.ObservedAt, b.UpdatedAt = t3, t3
				refresh := b
				refresh.UpdatedAtProvider = time.Time{}
				write(refresh)
			}
			before := read()
			if before.HeadSHA != b.HeadSHA || len(before.Reviews) != 1 || before.Reviews[0].MatchesHead {
				t.Fatalf("unexpected B: %+v", before)
			}
			// A late delivery can have a newer local fetch time than the provider facts.
			if tc != "observed" {
				a.ObservedAt, a.UpdatedAt = t4, t4
			}
			if strings.HasSuffix(tc, "claim") {
				a.SessionID = z.ID
				if tc == "merged-claim" {
					a.UpdatedAtProvider = t3
				}
				if _, err := s.ClaimPR(ctx, a, nil, nil, nil, nil, ports.ReviewWriteReplace, true); !errors.Is(err, ports.ErrSCMHeadChanged) {
					t.Errorf("stale takeover: %v", err)
				}
			} else {
				write(a, approval)
			}
			if got := read(); !reflect.DeepEqual(got, before) {
				t.Errorf("stale A changed passport: %+v", got)
			}
			row, ok, err := s.GetPR(ctx, b.URL)
			if err != nil || !ok || row.SessionID != w.ID || !row.UpdatedAtProvider.Equal(b.UpdatedAtProvider) || !row.ObservedAt.Equal(b.ObservedAt) {
				t.Errorf("after replay owner=%s provider=%v observed=%v err=%v", row.SessionID, row.UpdatedAtProvider, row.ObservedAt, err)
			}
			if b.Merged {
				return
			}
			// A real newer return to A is legitimate, even though A was seen before.
			a.SessionID = w.ID
			a.ObservedAt, a.UpdatedAt = t4, t4
			if tc != "observed" {
				a.UpdatedAtProvider = t3
			}
			write(a, approval)
			if got := read(); got.HeadSHA != a.HeadSHA || !got.Reviews[0].MatchesHead || len(got.Associations) != 2 {
				t.Fatalf("newer A: %+v", got)
			}
		})
	}
}
