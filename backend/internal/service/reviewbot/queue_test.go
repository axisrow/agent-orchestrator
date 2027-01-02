package reviewbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

var scope = bot.Scope{AppID: 1, ActorID: 2, RepositoryID: 3, InstallationID: 4, Repository: bot.PilotRepository, Login: "ao-test"}

func target(n int) bot.Target {
	return bot.Target{Number: n, RepoID: 3, HeadRepoID: 3, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), HeadRef: "worker", BaseRef: "main", DefaultBranch: "main", Open: true}
}

func cleanResult() bot.Result {
	return bot.Result{Verdict: "approved", Coverage: "complete", Body: "clean", Findings: []bot.Finding{}}
}

func defect() bot.Result {
	return bot.Result{Verdict: "changes_requested", Coverage: "complete", Body: "fix", Findings: []bot.Finding{{Path: "x", Line: 2, Body: "guard nil", Evidence: "value", Severity: "high"}}}
}

func snapshot() bot.Snapshot {
	return bot.Snapshot{MergeBase: strings.Repeat("c", 40), Files: []bot.File{{Filename: "x", Changes: 1, Patch: "@@ -1 +1,2 @@\n a\n+value"}, {Filename: "y", Changes: 1, Patch: "@@ -0,0 +1 @@\n+ok"}}}
}

type fixture struct {
	dataDir, deliveryKey                               string
	t                                                  *testing.T
	cfg                                                Config
	store                                              *sqlite.Store
	s                                                  *Service
	now                                                time.Time
	target                                             bot.Target
	events                                             []bot.Event
	snap                                               bot.Snapshot
	result                                             bot.Result
	seen                                               bot.Snapshot
	calls, posts, retries, reads, deliveries, resolves int
	found                                              bot.Proof
	proofState                                         string
	posted                                             bot.Publication
	modelError, sendError, postError, findError        error
	owner                                              string
	onRun                                              func()
	snapshotResponse                                   func(*bot.Response)
	deliveryOriginResponse                             func(*bot.Response)
}

func setup(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, dataDir: dir, store: st, cfg: Config{Scope: scope, Automatic: true, Publish: true}, now: time.Unix(1000, 0).UTC(), target: target(12), snap: snapshot(), result: cleanResult(), owner: "executor"}
	t.Cleanup(func() { _ = f.store.Close() })
	f.boot()
	return f
}

func (f *fixture) reopen() {
	f.t.Helper()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	st, err := sqlite.Open(f.dataDir)
	if err != nil {
		f.t.Fatal(err)
	}
	f.store = st
	f.boot()
}

func (f *fixture) boot() {
	s, err := New(f.cfg, f.store, f, f, f)
	if err != nil {
		f.t.Fatal(err)
	}
	s.now = func() time.Time { return f.now }
	f.s = s
}

func (f *fixture) Call(_ context.Context, q bot.Request) (bot.Response, error) {
	var r bot.Response
	if q.Scope != scope {
		f.t.Fatal("wrong installation")
	}
	switch q.Op {
	case "target":
		r.Target = f.target
		r.Target.Number = q.Target.Number
		if q.Target.Valid(scope) && r.Target.Same(q.Target) {
			r.Decision = bot.ReviewDecision{Head: q.Target.Head, ObservedAt: f.now, Origin: "collaborator", Reason: "approved_read_only", AllowSnapshot: true}
			if f.deliveryOriginResponse != nil {
				f.deliveryOriginResponse(&r)
			}
		}
	case "snapshot":
		r.Snapshot = f.snap
		r.Target = q.Target
		r.Decision = bot.ReviewDecision{Head: q.Target.Head, ObservedAt: f.now, Origin: "collaborator", Reason: "approved_read_only", AllowSnapshot: true}
		if f.snapshotResponse != nil {
			f.snapshotResponse(&r)
		}
	case "retry":
		// A lost response after reservation can never grant another POST.
		f.retries++
		return r, bot.ErrUnavailable
	case "publish":
		f.posts++
		f.posted = q.Publication
		if f.postError != nil {
			return r, f.postError
		}
		state := f.proofState
		if state == "" {
			state = "APPROVED"
			if q.Publication.Event == "REQUEST_CHANGES" {
				state = "CHANGES_REQUESTED"
			}
		}
		r.Proof = bot.Proof{ID: fmt.Sprint(f.posts), Commit: q.Target.Head, ActorID: scope.ActorID, State: state}
	case "find":
		f.reads++
		r.Proof = f.found
		return r, f.findError
	case "next":
		if len(f.events) > 0 {
			r.Event = &f.events[0]
		}
	case "ack":
		if len(f.events) == 0 || q.Delivery != f.events[0].Delivery {
			f.t.Fatal("bad ack")
		}
		f.events = f.events[1:]
	default:
		f.t.Fatalf("unexpected operation %q", q.Op)
	}
	return r, nil
}

func (f *fixture) Preflight(context.Context) error { return nil }

func (f *fixture) Review(ctx context.Context, j *domain.StandaloneReview, input string, save func(context.Context, domain.StandaloneReview) error) error {
	if j.Run.SessionID != "" || j.Run.AutoInjectReview {
		f.t.Fatal("worker attached")
	}
	var in reviewInput
	if err := json.Unmarshal([]byte(input), &in); err != nil {
		f.t.Fatal(err)
	}
	f.calls++
	f.seen = in.Snapshot
	j.LaunchID, j.HandleID = "fixture-launch", "fixture-handle"
	defer func() { j.LaunchID, j.HandleID = "", "" }()
	if err := save(ctx, *j); err != nil {
		return err
	}
	if f.onRun != nil {
		f.onRun()
	}
	if f.modelError != nil {
		return f.modelError
	}
	j.Run.Verdict = domain.ReviewVerdict(f.result.Verdict)
	body, _ := json.Marshal(map[string]string{"body": f.result.Body, "coverage": f.result.Coverage})
	j.Run.Body = string(body)
	for _, finding := range f.result.Findings {
		data, _ := json.Marshal(map[string]string{"body": finding.Body, "evidence": finding.Evidence, "severity": finding.Severity})
		j.Run.Findings = append(j.Run.Findings, domain.ReviewFinding{Path: finding.Path, Line: finding.Line, Body: string(data)})
	}
	return save(ctx, *j)
}

func (f *fixture) Resolve(context.Context, bot.Target) (string, error) {
	f.resolves++
	return f.owner, nil
}

func (f *fixture) Deliver(_ context.Context, t bot.Target, id, key, body string) error {
	if !t.Same(f.target) || id != f.owner || key == "" || !strings.Contains(body, "AO Mate · CHANGES_REQUESTED") || !strings.Contains(body, "guard nil") || !strings.Contains(body, t.Head) {
		f.t.Fatal("unsafe delivery")
	}
	f.deliveryKey = key
	f.deliveries++
	return f.sendError
}

func (f *fixture) cmd(cmd string) {
	f.t.Helper()
	if _, err := f.s.Request(f.t.Context(), f.target.Number, cmd); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) step(want bool) {
	f.t.Helper()
	got, err := f.s.runOne(f.t.Context())
	if err != nil || got != want {
		f.t.Fatalf("worked=%t want=%t err=%v jobs=%v", got, want, err, f.jobs())
	}
}

func (f *fixture) jobs() []domain.StandaloneReview {
	js, err := f.store.ListStandaloneReviews(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return js
}

func (f *fixture) phase(want string) {
	f.t.Helper()
	j := f.jobs()[0]
	if j.Phase != want {
		f.t.Fatalf("want %s, got %+v", want, j)
	}
}

func TestTriageNeverLaunchesReviewer(t *testing.T) {
	t.Run("fork despite allow flag", func(t *testing.T) {
		f := setup(t)
		f.target.HeadRepoID = 9
		f.cmd(bot.Review)
		f.step(true)
		f.phase("blocked")
		if f.calls != 0 || f.posts != 0 {
			t.Fatal("fork reached reviewer or publication")
		}
	})
	for name, change := range map[string]func(*bot.Response){
		"unknown despite allow flag": func(r *bot.Response) { r.Decision.Origin = "unknown" },
		"wrong reason":               func(r *bot.Response) { r.Decision.Reason = "invalid_approval" },
		"legacy":                     func(r *bot.Response) { r.Decision = bot.ReviewDecision{} },
		"external":                   func(r *bot.Response) { r.Decision.AllowSnapshot = false; r.Decision.Origin = "external" },
		"wrong head":                 func(r *bot.Response) { r.Decision.Head = r.Target.Base },
		"wrong base":                 func(r *bot.Response) { r.Target.Base = r.Target.Head },
		"missing time":               func(r *bot.Response) { r.Decision.ObservedAt = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.snapshotResponse = change
			f.cmd(bot.Review)
			f.step(true)
			f.phase("blocked")
			if f.calls != 0 || f.posts != 0 || f.resolves != 0 || f.deliveries != 0 {
				t.Fatal("triage triggered reviewer, publication or routing")
			}
		})
	}
}

func TestApprovedNeverWakesWorkerAfterReplay(t *testing.T) {
	f := setup(t)
	f.cmd(bot.Review)
	f.step(true)
	f.phase("complete")
	f.boot()
	f.cmd(bot.Review)
	f.step(false)
	j := f.jobs()[0]
	if j.Run.GithubReviewState != "APPROVED" || j.Run.Verdict != "approved" || j.Run.SessionID != "" || j.Run.AutoInjectReview || j.Routing != "not required" {
		t.Fatal(j)
	}
	if f.resolves != 0 || f.deliveries != 0 || f.posts != 1 || f.calls != 1 {
		t.Fatalf("resolves=%d deliveries=%d posts=%d calls=%d", f.resolves, f.deliveries, f.posts, f.calls)
	}
}

func TestFirstManualThenNoWakeEvenCommented(t *testing.T) {
	f := setup(t)
	f.cfg.Automatic = false
	f.boot()
	f.events = []bot.Event{{Delivery: "1", Number: 12, Action: "opened"}, {Delivery: "1", Number: 12, Action: "opened"}}
	if err := f.s.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.step(false)
	if len(f.jobs()) > 0 {
		t.Fatal("automatic opt-in bypassed")
	}
	f.proofState = "COMMENTED"
	f.cmd(bot.Review)
	f.cmd(bot.Review)
	f.step(true)
	f.boot()
	f.cmd(bot.Review)
	f.step(false)
	j := f.jobs()[0]
	if j.BotMode != "full" || j.Run.GithubReviewState != "COMMENTED" || j.Run.Verdict != "approved" || j.Run.SessionID != "" || j.Routing != "not required" || f.resolves+f.deliveries != 0 || f.posts != 1 || f.calls != 1 {
		t.Fatal(j)
	}
}

func TestBurstPauseResumeAndCommandReplay(t *testing.T) {
	f := setup(t)
	for i := range 5 {
		f.target.Head = fmt.Sprintf("%040x", i+1)
		if err := f.s.accept(t.Context(), bot.Event{Action: "synchronize", Number: 12}, f.target); err != nil {
			t.Fatal(err)
		}
	}
	f.step(false)
	f.events = []bot.Event{{Delivery: "p", Command: bot.Pause, CommentID: 3, Created: f.now, Number: 12}, {Delivery: "p2", Command: bot.Resume, CommentID: 2, Created: f.now, Number: 12}}
	if err := f.s.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.boot()
	f.now = f.now.Add(time.Minute)
	f.step(false)
	status, err := f.s.Status(t.Context())
	if err != nil || len(status.Paused) != 1 {
		t.Fatal(status, err)
	}
	f.cmd(bot.Resume)
	f.step(true)
	f.step(false)
	if len(f.jobs()) != 5 || f.calls != 1 || f.posts != 1 {
		t.Fatal(f.jobs())
	}
}

func TestExactRevisionFencesLostAndCancelledModel(t *testing.T) {
	for _, mode := range []string{"head", "base", "cancel", "draft", "closed", "label", "failed", "evidence"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			f.cmd(bot.Review)
			f.onRun = func() {
				switch mode {
				case "head":
					f.target.Head = strings.Repeat("f", 40)
				case "base":
					f.target.Base = strings.Repeat("f", 40)
				case "cancel":
					f.cmd("cancel")
				case "draft":
					f.target.Draft = true
				case "closed":
					f.target.Open = false
				case "label":
					f.target.Labels = []string{"skip-review"}
				case "failed":
					f.modelError = errors.New("secret error data")
				case "evidence":
					f.result = defect()
					f.result.Findings[0].Line = 1
				}
			}
			f.step(true)
			if f.posts != 0 || f.resolves != 0 || f.jobs()[0].Run.Verdict != "" || strings.Contains(f.jobs()[0].Problem, "secret") {
				t.Fatal(f.jobs())
			}
			switch mode {
			case "cancel":
				f.phase("cancelled")
				if j := f.jobs()[0]; j.LaunchID != "" || j.HandleID != "" {
					t.Fatal("stopped launch prevents a new request", j)
				}
				f.onRun = nil
				f.cmd(bot.Review)
				f.step(true)
				f.phase("complete")
				if f.posts != 1 || f.calls != 2 {
					t.Fatal("cancelled attempt must never publish")
				}
			case "failed", "evidence":
				f.phase("blocked")
			default:
				f.phase("superseded")
			}
		})
	}
}

func TestReconciliationAfterRestartAndBoundedRecovery(t *testing.T) {
	f := setup(t)
	f.postError = bot.ErrUnavailable
	f.cmd(bot.Review)
	f.step(true)
	f.phase("publishing")
	f.boot()
	f.step(false)
	f.now = f.now.Add(31 * time.Second)
	f.found = bot.Proof{ID: "98", ActorID: scope.ActorID, State: "APPROVED", Commit: f.target.Head}
	f.step(true)
	f.phase("complete")
	if f.jobs()[0].Problem != "" {
		t.Fatal("stale problem")
	}
	if f.calls != 1 || f.posts != 1 || f.reads != 1 || f.jobs()[0].Run.GithubReviewID != "98" {
		t.Fatal(f.jobs())
	}
	for _, failRead := range []bool{false, true} {
		g := setup(t)
		g.postError = bot.ErrUnavailable
		if failRead {
			g.findError = bot.ErrUnavailable
		}
		g.cmd(bot.Review)
		g.step(true)
		for range 5 {
			g.now = g.now.Add(time.Minute)
			_, err := g.s.runOne(t.Context())
			if err != nil {
				t.Fatal(err)
			}
		}
		g.phase("blocked")
		if g.posts != 1 || g.retries > 1 || g.reads > 4 || g.calls != 1 || g.resolves > 0 {
			t.Fatal(g.posts, g.reads)
		}
		before := g.posts + g.retries
		g.cmd("reconcile")
		g.step(true)
		if g.posts+g.retries != before {
			t.Fatal("manual reconciliation posted")
		}
	}
}

func TestManualReconcileRecordsChangesWithoutWakingExecutor(t *testing.T) {
	f := setup(t)
	f.result = defect()
	f.postError = bot.ErrUnavailable
	f.cmd(bot.Review)
	f.step(true)
	f.phase("publishing")
	runID := f.jobs()[0].Run.ID

	f.found = bot.Proof{ID: "98", ActorID: scope.ActorID, State: "CHANGES_REQUESTED", Commit: f.target.Head}
	f.cmd("reconcile")
	f.reopen()
	f.step(true)
	if f.resolves != 0 || f.deliveries != 0 {
		t.Fatalf("read-only reconciliation resolved %d executors and sent %d messages", f.resolves, f.deliveries)
	}
	f.reopen()
	f.step(false)
	j := f.jobs()[0]
	st, err := f.s.load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m := st.Meta[runID]
	if !m.LookupOnly || !m.Target.Same(f.target) || m.ExecutorID != "" || m.DeliveryID != "" || j.Run.ID != runID {
		t.Fatal("unexpected reconciled metadata", m)
	}
	if j.Run.PublishState != domain.ReviewPublishPublished || j.Run.GithubReviewID != "98" || j.Run.GithubReviewState != domain.GithubReviewChangesRequested || j.Routing != "blocked" {
		t.Fatal(j)
	}

	f.cmd("retry delivery")
	f.step(true)
	f.reopen()
	f.phase("complete")
	st, err = f.s.load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m = st.Meta[runID]
	if m.LookupOnly || m.ExecutorID != f.owner || m.DeliveryID == "" || m.DeliveryID != f.deliveryKey || !m.Target.Same(f.target) {
		t.Fatal("delivery receipt mismatch", m)
	}
	if _, err := f.s.Request(t.Context(), f.target.Number, "retry delivery"); err == nil || err.Error() != bot.ErrDenied.Error() {
		t.Fatalf("repeat delivery returned %v", err)
	}
	f.step(false)
	if f.calls != 1 || f.posts != 1 || f.retries != 0 || f.reads != 1 || f.resolves != 1 || f.deliveries != 1 {
		t.Fatal(f.calls, f.posts, f.retries, f.reads, f.resolves, f.deliveries)
	}
}

func TestRecoveredPublicationDoesNotAuthorizeDelivery(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprint(recovered), func(t *testing.T) {
			f := setup(t)
			f.result = defect()
			if recovered {
				f.postError = bot.ErrUnavailable
			} else {
				f.owner = ""
			}
			f.cmd(bot.Review)
			f.step(true)
			if recovered {
				f.phase("publishing")
				f.found = bot.Proof{ID: "98", ActorID: scope.ActorID, State: "CHANGES_REQUESTED", Commit: f.target.Head}
				f.now = f.now.Add(31 * time.Second)
			} else {
				f.phase("blocked")
				f.owner = "executor"
				f.cmd("retry delivery")
			}
			beforeResolve := f.resolves
			f.deliveryOriginResponse = func(r *bot.Response) {
				r.Decision = bot.ReviewDecision{Head: r.Target.Head, ObservedAt: f.now, Origin: "external", Reason: "author_not_granted"}
			}
			f.reopen()
			f.step(true)
			j := f.jobs()[0]
			if j.Run.PublishState != domain.ReviewPublishPublished || f.resolves != beforeResolve || f.deliveries != 0 || f.posts != 1 || f.calls != 1 {
				t.Fatalf("publication is not delivery authority: %+v, resolves=%d deliveries=%d posts=%d reviews=%d", j, f.resolves, f.deliveries, f.posts, f.calls)
			}
			if j.Phase != "blocked" || j.Routing != "blocked" {
				t.Fatalf("revoked origin not blocked: %+v", j)
			}
		})
	}
}

func TestOriginRevokedBetweenResolveAndDeliver(t *testing.T) {
	f := setup(t)
	f.result = defect()
	checks := 0
	f.deliveryOriginResponse = func(r *bot.Response) {
		checks++
		if checks == 2 {
			r.Decision = bot.ReviewDecision{Head: r.Target.Head, ObservedAt: f.now, Origin: "external", Reason: "author_not_granted"}
		}
	}
	f.cmd(bot.Review)
	f.step(true)
	f.phase("blocked")
	if checks != 2 || f.resolves != 1 || f.deliveries != 0 || f.posts != 1 || f.calls != 1 {
		t.Fatalf("revoked grant reached delivery: checks=%d resolves=%d deliveries=%d posts=%d reviews=%d", checks, f.resolves, f.deliveries, f.posts, f.calls)
	}
}

func TestDeliveryOnlyToOriginAndUncertainNeverResent(t *testing.T) {
	for _, tc := range []string{"ok", "missing", "uncertain"} {
		t.Run(tc, func(t *testing.T) {
			f := setup(t)
			f.result = defect()
			if tc == "missing" {
				f.owner = ""
			}
			if tc == "uncertain" {
				f.sendError = bot.ErrUnavailable
			}
			f.cmd(bot.Review)
			f.step(true)
			f.boot()
			f.cmd(bot.Review)
			f.step(false)
			if tc == "missing" {
				if f.deliveries != 0 || f.jobs()[0].Routing != "blocked" {
					t.Fatal(f.jobs())
				}
				f.owner = "verified"
				f.cmd("retry delivery")
				f.step(true)
			}
			if tc == "uncertain" {
				if f.jobs()[0].Routing != "uncertain" {
					t.Fatal(f.jobs())
				}
				if _, err := f.s.Request(t.Context(), 12, "retry delivery"); err == nil {
					t.Fatal("allowed blind resend")
				}
			} else if f.jobs()[0].Routing != "acknowledged" {
				t.Fatal(f.jobs())
			}
			if f.posts != 1 || f.deliveries != 1 || f.calls != 1 {
				t.Fatal(f.posts, f.deliveries, f.calls)
			}
		})
	}
}

func TestShadowAndQuota(t *testing.T) {
	f := setup(t)
	f.cfg.Publish = false
	f.boot()
	f.modelError = ErrQuota
	f.cmd(bot.Full)
	f.step(true)
	f.phase("queued")
	f.step(false)
	f.modelError = nil
	f.now = f.now.Add(5 * time.Minute)
	f.step(true)
	f.phase("shadow")
	if f.posts != 0 || f.resolves != 0 {
		t.Fatal("shadow side effects")
	}
	f.cfg.Publish = true
	f.boot()
	f.cmd(bot.Review)
	f.step(true)
	f.phase("complete")
	if f.calls != 2 || f.posts != 1 {
		t.Fatal(f.calls, f.posts)
	}
}

func TestDeltaSuppressesDuplicateAndFullRecheckDoesNotRepost(t *testing.T) {
	f := setup(t)
	f.result = defect()
	f.cmd(bot.Review)
	f.step(true)
	f.snap.DeltaFrom = f.target.Head
	f.snap.Changed = []string{"x"}
	f.now = f.now.Add(time.Minute)
	f.target.Head = strings.Repeat("f", 40)
	f.cmd(bot.Review)
	f.step(true)
	if len(f.seen.Files) != 1 || len(f.posted.Findings) != 0 || !strings.Contains(f.posted.Body, "AO Mate · ") || !strings.Contains(f.posted.Body, "Still open") {
		t.Fatal(f.seen, f.posted)
	}
	f.cmd(bot.Full)
	f.step(true)
	if len(f.seen.Files) != 2 || f.posts != 2 || f.calls != 3 || f.deliveries != 2 {
		t.Fatal(f.jobs())
	}
}

func TestConcurrentAdmissionAndCapacity(t *testing.T) {
	f := setup(t)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := f.s.Request(t.Context(), 12, bot.Review); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(f.jobs()) != 1 {
		t.Fatal("duplicate")
	}
	for i := range 19 {
		if _, err := f.s.Request(t.Context(), 100+i, bot.Review); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.Request(t.Context(), 123, bot.Review); !errors.Is(err, ErrFull) {
		t.Fatal("unbounded queue")
	}
	f.cmd("cancel")
	if _, err := f.s.Request(t.Context(), 123, bot.Review); err != nil {
		t.Fatal(err)
	}
}

func TestNoAutomaticOrPublicationPrivilegeUpgradeOnRestart(t *testing.T) {
	f := setup(t)
	f.cfg.Publish = false
	f.boot()
	if err := f.s.accept(t.Context(), bot.Event{Action: "opened", Number: 12}, f.target); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	f.cfg.Automatic = false
	f.cfg.Publish = true
	f.boot()
	f.step(false)
	f.cfg.Automatic = true
	f.boot()
	f.step(true)
	f.phase("shadow")
	if f.posts != 0 {
		t.Fatal("old queued review gained publish rights")
	}
	f.cmd(bot.Review)
	f.step(true)
	f.phase("complete")
	if f.posts != 1 || f.calls != 1 {
		t.Fatal("manual shadow promotion")
	}
}

func TestSavedStandaloneReviewIsNotRepublished(t *testing.T) {
	f := setup(t)
	old := domain.StandaloneReview{BaseSHA: f.target.Base, Run: domain.ReviewRun{ID: "prior", TargetSHA: f.target.Head, PRURL: scope.URL(12)}}
	if err := f.store.SaveStandaloneReview(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Request(t.Context(), 12, bot.Review); err == nil {
		t.Fatal("old review was claimed")
	}
	f.step(false)
}
