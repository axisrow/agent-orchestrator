package qa_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const (
	prURL      = "https://github.com/example/repo/pull/7"
	otherPRURL = "https://github.com/example/repo/pull/8"
	oldSHA     = "1111111111111111111111111111111111111111"
	newSHA     = "2222222222222222222222222222222222222222"
)

type fixedMode qacore.Mode

func (m fixedMode) QAMode(context.Context, domain.SessionRecord) qacore.Mode { return qacore.Mode(m) }

// allowSHA stands in for a worker checkout that has every commit.
type allowSHA struct{}

func (allowSHA) CommitExists(context.Context, domain.SessionRecord, string) (bool, error) {
	return true, nil
}

type fakeLauncher struct {
	mu      sync.Mutex
	runs    []domain.QARun
	fails   bool
	session domain.SessionID
	spawn   func(run domain.QARun) domain.SessionID
}

func (l *fakeLauncher) Launch(_ context.Context, run domain.QARun) (domain.SessionID, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runs = append(l.runs, run)
	if l.fails {
		return "", errors.New("qa worker could not start")
	}
	if l.spawn != nil {
		return l.spawn(run), nil
	}
	if l.session == "" {
		return "qa-session", nil
	}
	return l.session, nil
}

func (l *fakeLauncher) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.runs)
}

type fixture struct {
	t        *testing.T
	ctx      context.Context
	store    *sqlite.Store
	dir      string
	worker   domain.SessionID
	launcher *fakeLauncher
	ids      int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	f := &fixture{t: t, ctx: context.Background(), dir: dir, store: sqlitetest.MustOpenAt(t, dir), launcher: &fakeLauncher{}}
	if err := f.store.UpsertProject(f.ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RegisteredAt: now}); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	rec, err := f.store.CreateSession(f.ctx, domain.SessionRecord{
		ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Metadata:  domain.SessionMetadata{Branch: "feat/x", WorkspacePath: "/ws"},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	f.worker = rec.ID
	f.seedPR(oldSHA)
	// A real spawn records the QA session before the trigger stores the link;
	// the stub launcher does the same so reconcile can find it.
	f.launcher.spawn = func(domain.QARun) domain.SessionID {
		qa, err := f.createQA()
		if err != nil {
			t.Errorf("create QA session: %v", err)
		}
		return qa
	}
	return f
}

// createQA records the QA worker session a real spawn would create.
func (f *fixture) createQA() (domain.SessionID, error) {
	now := time.Now().UTC()
	rec, err := f.store.CreateSession(f.ctx, domain.SessionRecord{
		ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Metadata:  domain.SessionMetadata{Branch: "qa/qa-1", WorkspacePath: "/ws/qa"},
		CreatedAt: now, UpdatedAt: now,
	})
	return rec.ID, err
}

// service builds a service on store with a fixed mode and the given launcher.
func (f *fixture) service(store qasvc.Store, mode qacore.Mode, launcher qasvc.Launcher) *qasvc.Service {
	f.t.Helper()
	return qasvc.New(store, qasvc.WithMode(fixedMode(mode)), qasvc.WithLauncher(launcher), qasvc.WithSHAChecker(allowSHA{}), qasvc.WithClock(time.Now, func() string {
		f.ids++
		return fmt.Sprintf("qa-run-%d", f.ids)
	}))
}

// seedPR makes the worker's PR point at sha, the way the SCM observer writes it.
func (f *fixture) seedPR(sha string) {
	f.t.Helper()
	pr := domain.PullRequest{URL: prURL, SessionID: f.worker, Number: 7, Title: "Add the card", HeadSHA: sha}
	if err := f.store.WriteSCMObservation(f.ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		f.t.Fatalf("seed PR at %s: %v", sha, err)
	}
}

// seedReview records one review pass of the worker's reviewer.
func (f *fixture) seedReview(id, sha string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict) {
	f.t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{ID: "rev-1", SessionID: f.worker, ProjectID: "mer", Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now}
	if err := f.store.UpsertReview(f.ctx, review); err != nil {
		f.t.Fatalf("upsert review: %v", err)
	}
	run := domain.ReviewRun{ID: id, ReviewID: "rev-1", SessionID: f.worker, Harness: domain.ReviewerClaudeCode, PRURL: prURL, TargetSHA: sha, Status: status, Verdict: verdict, CreatedAt: now}
	if err := f.store.InsertReviewRun(f.ctx, run); err != nil {
		f.t.Fatalf("insert review run %s: %v", id, err)
	}
}

func (f *fixture) approveHead() {
	f.seedReview("rev-approved", oldSHA, domain.ReviewRunComplete, domain.VerdictApproved)
}

func runsOf(t *testing.T, store *sqlite.Store, worker domain.SessionID) []domain.QARun {
	t.Helper()
	runs, err := store.ListQARunsBySession(context.Background(), worker)
	if err != nil {
		t.Fatalf("list QA runs: %v", err)
	}
	return runs
}

func (f *fixture) wantNoPass() {
	f.t.Helper()
	if runs := runsOf(f.t, f.store, f.worker); len(runs) != 0 || f.launcher.count() != 0 {
		f.t.Fatalf("runs %d launched %d, want none", len(runs), f.launcher.count())
	}
}

func report(outcome domain.QAVerdict) []domain.QAScenario {
	return []domain.QAScenario{{
		Title: "Open the card", Action: "Click the PR", Expected: "The card opens",
		Actual: "Nothing happened", Evidence: "card.png", Outcome: outcome,
	}}
}

func integratedReport() []domain.QAScenario {
	component := func(version, build string) domain.QAComponentPreflight {
		identity := domain.QAComponentIdentity{Version: version, Build: build}
		return domain.QAComponentPreflight{Expected: identity, Running: identity}
	}
	return []domain.QAScenario{{
		Title: "Open the integrated view", Action: "Open the view", Expected: "The view opens",
		Actual: "The view opens", Evidence: "receipt://running-identities", Outcome: domain.QAVerdictPassed,
		IntegrationRequired: true,
		Integration: domain.QAIntegrationPreflight{
			ExpectedTarget: "synthetic-target-1", RunningTarget: "synthetic-target-1",
			Evidence:    "receipt://running-identities",
			Desktop:     component("1.0.0", "desktop-build-1"),
			Daemon:      component("1.0.0", "daemon-build-1"),
			HostAdapter: component("1.0.0", "host-build-1"),
		},
	}}
}

func modeFor(source domain.ReviewTriggerSource) qacore.Mode {
	if source == domain.ReviewTriggerAuto {
		return qacore.ModeAuto
	}
	return qacore.ModeManual
}

var sources = []domain.ReviewTriggerSource{domain.ReviewTriggerManual, domain.ReviewTriggerAuto}

// The review loop keeps the gate closed in both modes: before any review,
// while a review is running, while changes are requested, and when only an
// earlier commit was approved.
func TestTriggerStaysClosedDuringReviewLoop(t *testing.T) {
	cases := []struct {
		name string
		seed func(f *fixture)
	}{
		{"no review yet", func(*fixture) {}},
		{"review running", func(f *fixture) { f.seedReview("rev-1", oldSHA, domain.ReviewRunRunning, domain.VerdictNone) }},
		{"changes requested", func(f *fixture) {
			f.seedReview("rev-1", oldSHA, domain.ReviewRunComplete, domain.VerdictChangesRequested)
		}},
		{"approval left on an earlier commit", func(f *fixture) {
			f.seedPR(newSHA)
			f.seedReview("rev-1", oldSHA, domain.ReviewRunComplete, domain.VerdictApproved)
		}},
	}
	for _, tc := range cases {
		for _, source := range sources {
			t.Run(tc.name+"/"+string(source), func(t *testing.T) {
				f := newFixture(t)
				tc.seed(f)
				svc := f.service(f.store, modeFor(source), f.launcher)
				if _, err := svc.Trigger(f.ctx, f.worker, "", source); !errors.Is(err, qasvc.ErrQAGateClosed) {
					t.Fatalf("trigger err = %v, want ErrQAGateClosed", err)
				}
				f.wantNoPass()
			})
		}
	}
}

// After an actual approval of the current commit one pass starts, bound to the
// worker, the PR and the commit. A repeated trigger returns it instead of
// starting a second.
func TestTriggerStartsOnePassAfterApproval(t *testing.T) {
	for _, source := range sources {
		t.Run(string(source), func(t *testing.T) {
			f := newFixture(t)
			f.approveHead()
			svc := f.service(f.store, modeFor(source), f.launcher)

			first, err := svc.Trigger(f.ctx, f.worker, prURL, source)
			if err != nil || !first.Created {
				t.Fatalf("first trigger created=%t err=%v", first.Created, err)
			}
			run := first.Run
			if run.SessionID != f.worker || run.PRURL != prURL || run.TargetSHA != oldSHA ||
				run.Status != domain.ReviewRunRunning || run.TriggerSource != source {
				t.Fatalf("pass is not bound to the approved head: %+v", run)
			}

			again, err := svc.Trigger(f.ctx, f.worker, "", source)
			if err != nil || again.Created || again.Run.ID != run.ID {
				t.Fatalf("repeated trigger created=%t run=%s err=%v, want the same pass %s", again.Created, again.Run.ID, err, run.ID)
			}
			if runs := runsOf(t, f.store, f.worker); len(runs) != 1 || f.launcher.count() != 1 {
				t.Fatalf("runs %d launched %d, want 1 and 1", len(runs), f.launcher.count())
			}
		})
	}
}

// Manual mode starts nothing automatically. Without a mode the mode is off and
// the gate stays closed even for a person. Without a launcher nothing is
// recorded.
func TestTriggerRespectsModeAndLauncher(t *testing.T) {
	f := newFixture(t)
	f.approveHead()

	manual := f.service(f.store, qacore.ModeManual, f.launcher)
	if _, err := manual.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerAuto); !errors.Is(err, qasvc.ErrQAGateClosed) {
		t.Fatalf("automatic trigger in manual mode err = %v, want ErrQAGateClosed", err)
	}
	for _, off := range []*qasvc.Service{
		f.service(f.store, qacore.ModeOff, f.launcher),
		qasvc.New(f.store, qasvc.WithLauncher(f.launcher)),
	} {
		var gate *qasvc.GateError
		if _, err := off.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual); !errors.As(err, &gate) || gate.Reason != qacore.QAReasonDisabled {
			t.Fatalf("trigger with QA off err = %v, want gate closed for disabled", err)
		}
	}

	withoutLauncher := f.service(f.store, qacore.ModeManual, nil)
	if _, err := withoutLauncher.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual); !errors.Is(err, qasvc.ErrQAUnavailable) {
		t.Fatalf("trigger without launcher err = %v, want ErrQAUnavailable", err)
	}
	f.wantNoPass()
}

// However many triggers race for an approved head, one pass starts. The next
// daemon reopens the same database and still finds exactly that one.
func TestTriggerOnePassUnderRacesAndRestart(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	svc := f.service(f.store, qacore.ModeManual, f.launcher)

	const racers = 16
	created := make(chan bool, racers)
	failed := make(chan error, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
			if err != nil {
				failed <- err
				return
			}
			created <- res.Created
		}()
	}
	close(start)
	wg.Wait()
	close(created)
	close(failed)
	for err := range failed {
		t.Fatalf("trigger err = %v", err)
	}
	won := 0
	for isCreated := range created {
		if isCreated {
			won++
		}
	}
	if won != 1 || len(runsOf(t, f.store, f.worker)) != 1 || f.launcher.count() != 1 {
		t.Fatalf("created %d runs %d launched %d, want 1, 1, 1", won, len(runsOf(t, f.store, f.worker)), f.launcher.count())
	}

	if err := f.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := sqlite.OpenPreMigrated(f.dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	next := qasvc.New(reopened, qasvc.WithMode(fixedMode(qacore.ModeManual)), qasvc.WithLauncher(f.launcher), qasvc.WithSHAChecker(allowSHA{}))
	res, err := next.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || res.Created || len(runsOf(t, reopened, f.worker)) != 1 || f.launcher.count() != 1 {
		t.Fatalf("trigger after restart created=%t err=%v runs=%d launched=%d, want the one recorded pass",
			res.Created, err, len(runsOf(t, reopened, f.worker)), f.launcher.count())
	}
}

// A blocked pass judges nothing: a person may repeat it, the daemon does not.
func TestBlockedPassIsRepeatedByHandOnly(t *testing.T) {
	t.Run("manual", func(t *testing.T) {
		f := newFixture(t)
		f.approveHead()
		svc := f.service(f.store, qacore.ModeManual, f.launcher)
		first, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
		if err != nil {
			t.Fatalf("trigger: %v", err)
		}
		if _, err := svc.Submit(f.ctx, f.worker, first.Run.ID, prURL, oldSHA, report(domain.QAVerdictBlocked)); err != nil {
			t.Fatalf("submit blocked report: %v", err)
		}
		again, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
		if err != nil || !again.Created || again.Run.ID == first.Run.ID {
			t.Fatalf("repeat after blocked created=%t run=%s err=%v, want a new pass", again.Created, again.Run.ID, err)
		}
	})
	t.Run("auto", func(t *testing.T) {
		f := newFixture(t)
		f.approveHead()
		svc := f.service(f.store, qacore.ModeAuto, f.launcher)
		first, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerAuto)
		if err != nil {
			t.Fatalf("trigger: %v", err)
		}
		if _, err := svc.Submit(f.ctx, f.worker, first.Run.ID, prURL, oldSHA, report(domain.QAVerdictBlocked)); err != nil {
			t.Fatalf("submit blocked report: %v", err)
		}
		var gate *qasvc.GateError
		if _, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerAuto); !errors.As(err, &gate) || gate.Reason != qasvc.ReasonRepeatByHand {
			t.Fatalf("automatic repeat after blocked err = %v, want gate closed for repeat_by_hand", err)
		}
		if runs := runsOf(t, f.store, f.worker); len(runs) != 1 || f.launcher.count() != 1 {
			t.Fatalf("runs %d launched %d, want 1 and 1", len(runs), f.launcher.count())
		}
	})
}

// A push invalidates the pass recorded for the earlier commit: it is retired,
// its report is no longer accepted, and the old approval does not open the
// gate for the new head.
func TestNewPushInvalidatesPass(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	first, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	f.seedPR(newSHA)

	state, err := svc.List(f.ctx, f.worker)
	if err != nil || len(state.PRs) != 1 {
		t.Fatalf("list err=%v prs=%d", err, len(state.PRs))
	}
	pr := state.PRs[0]
	if pr.TargetSHA != newSHA || pr.Run != nil || pr.CanStart || pr.AutoStart {
		t.Fatalf("new head state = %+v, want no pass and a closed gate", pr)
	}
	if pr.StaleRun == nil || pr.StaleRun.ID != first.Run.ID || pr.StaleRun.Status != domain.ReviewRunFailed || pr.StaleRun.FailureReason != qasvc.FailureSuperseded {
		t.Fatalf("stale pass = %+v, want the first pass retired as superseded", pr.StaleRun)
	}
	if _, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual); !errors.Is(err, qasvc.ErrQAGateClosed) {
		t.Fatalf("trigger on the new head before its approval err = %v, want ErrQAGateClosed", err)
	}
	if _, err := svc.Submit(f.ctx, f.worker, first.Run.ID, prURL, oldSHA, report(domain.QAVerdictPassed)); !errors.Is(err, qasvc.ErrQAStale) {
		t.Fatalf("late submit for the old commit err = %v, want ErrQAStale", err)
	}

	f.seedReview("rev-new", newSHA, domain.ReviewRunComplete, domain.VerdictApproved)
	second, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || !second.Created || second.Run.TargetSHA != newSHA || second.Run.ID == first.Run.ID {
		t.Fatalf("trigger on the approved new head created=%t run=%+v err=%v, want a new pass for the new commit", second.Created, second.Run, err)
	}
}

func TestSubmitDerivesVerdictFromScenarios(t *testing.T) {
	cases := []struct {
		name      string
		scenarios []domain.QAScenario
		want      domain.QAVerdict
	}{
		{"all passed", report(domain.QAVerdictPassed), domain.QAVerdictPassed},
		{"a blocked scenario", report(domain.QAVerdictBlocked), domain.QAVerdictBlocked},
		{"a failed scenario outranks a blocked one", append(report(domain.QAVerdictBlocked), report(domain.QAVerdictFailed)...), domain.QAVerdictFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.approveHead()
			svc := f.service(f.store, qacore.ModeManual, f.launcher)
			pass, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
			if err != nil {
				t.Fatalf("trigger: %v", err)
			}
			run, err := svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, tc.scenarios)
			if err != nil || run.Status != domain.ReviewRunComplete || run.Verdict != tc.want || run.EndedAt == nil {
				t.Fatalf("submit run=%+v err=%v, want complete with verdict %s", run, err, tc.want)
			}
			stored, ok, err := f.store.GetQARun(f.ctx, pass.Run.ID)
			if err != nil || !ok || stored.Verdict != tc.want || len(stored.Scenarios) != len(tc.scenarios) || stored.TargetSHA != oldSHA || stored.PRURL != prURL {
				t.Fatalf("stored run=%+v ok=%t err=%v", stored, ok, err)
			}
		})
	}
}

func TestSubmitRequiresMatchingIntegratedRuntimeIdentity(t *testing.T) {
	cases := []struct {
		name      string
		change    func(*domain.QAIntegrationPreflight)
		wantError string
	}{
		{
			name: "fresh desktop with stale daemon",
			change: func(p *domain.QAIntegrationPreflight) {
				p.Daemon.Running = domain.QAComponentIdentity{Version: "0.9.0", Build: "daemon-old"}
			},
			wantError: "daemon identity mismatch",
		},
		{
			name: "stale desktop with fresh daemon",
			change: func(p *domain.QAIntegrationPreflight) {
				p.Desktop.Running = domain.QAComponentIdentity{Version: "0.9.0", Build: "desktop-old"}
			},
			wantError: "desktop identity mismatch",
		},
		{
			name: "missing host adapter identity",
			change: func(p *domain.QAIntegrationPreflight) {
				p.HostAdapter.Running.Build = ""
			},
			wantError: "missing the running host adapter version/build identity",
		},
		{
			name: "wrong isolated target",
			change: func(p *domain.QAIntegrationPreflight) {
				p.RunningTarget = "different-target"
			},
			wantError: "integration target mismatch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.approveHead()
			svc := f.service(f.store, qacore.ModeManual, f.launcher)
			pass, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
			if err != nil {
				t.Fatalf("trigger: %v", err)
			}
			scenarios := integratedReport()
			tc.change(&scenarios[0].Integration)
			_, err = svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, scenarios)
			if !errors.Is(err, qasvc.ErrQAInvalid) || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("submit err = %v, want QA_INVALID containing %q", err, tc.wantError)
			}
			var causes interface{ Unwrap() []error }
			if !errors.As(err, &causes) || !slices.ContainsFunc(causes.Unwrap(), func(cause error) bool {
				return strings.Contains(cause.Error(), tc.wantError)
			}) {
				t.Fatalf("submit did not wrap the preflight failure: %v", err)
			}
			if run, _, _ := f.store.GetQARun(f.ctx, pass.Run.ID); run.Status != domain.ReviewRunRunning {
				t.Fatalf("rejected preflight changed the pass: %+v", run)
			}
		})
	}
}

func TestSubmitAllowsExplicitlyEvidencedMixedVersionCompatibility(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	pass, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	scenarios := integratedReport()
	scenarios[0].Integration.Daemon.Running = domain.QAComponentIdentity{Version: "0.9.0", Build: "daemon-compatible"}
	scenarios[0].Integration.Daemon.Compatibility = "daemon 0.9.0 is compatible with desktop 1.0.0 for this scenario"
	scenarios[0].Integration.Daemon.CompatibilityEvidence = "receipt://compatibility"
	run, err := svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, scenarios)
	if err != nil || run.Status != domain.ReviewRunComplete || run.Verdict != domain.QAVerdictPassed {
		t.Fatalf("submit run=%+v err=%v, want complete passed run with declared compatibility", run, err)
	}
}

func TestSubmitRecordsIntegratedScenarioAsBlockedWithoutRunningIdentity(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	pass, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	scenarios := report(domain.QAVerdictBlocked)
	scenarios[0].IntegrationRequired = true
	scenarios[0].Evidence = "HOLD: running component identities unavailable; verify the isolated test stand"
	run, err := svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, scenarios)
	if err != nil || run.Verdict != domain.QAVerdictBlocked || run.Status != domain.ReviewRunComplete {
		t.Fatalf("submit run=%+v err=%v, want recorded blocked integration result", run, err)
	}
}

func TestSubmitRejectsWhatDoesNotMatchThePass(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	pass, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	cases := []struct {
		name      string
		runID     string
		prURL     string
		sha       string
		scenarios []domain.QAScenario
		want      error
	}{
		{"empty report", pass.Run.ID, prURL, oldSHA, nil, qasvc.ErrQAInvalid},
		{"scenario without evidence", pass.Run.ID, prURL, oldSHA, []domain.QAScenario{{Action: "click", Expected: "opens", Actual: "nothing", Outcome: domain.QAVerdictPassed}}, qasvc.ErrQAInvalid},
		{"unknown outcome", pass.Run.ID, prURL, oldSHA, []domain.QAScenario{{Action: "click", Expected: "opens", Actual: "nothing", Evidence: "a.png", Outcome: "maybe"}}, qasvc.ErrQAInvalid},
		{"another commit", pass.Run.ID, prURL, newSHA, report(domain.QAVerdictPassed), qasvc.ErrQAInvalid},
		{"another PR", pass.Run.ID, otherPRURL, oldSHA, report(domain.QAVerdictPassed), qasvc.ErrQAInvalid},
		{"unknown run", "missing", prURL, oldSHA, report(domain.QAVerdictPassed), qasvc.ErrQANotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Submit(f.ctx, f.worker, tc.runID, tc.prURL, tc.sha, tc.scenarios); !errors.Is(err, tc.want) {
				t.Fatalf("submit err = %v, want %v", err, tc.want)
			}
			if run, _, _ := f.store.GetQARun(f.ctx, pass.Run.ID); run.Status != domain.ReviewRunRunning || run.Verdict != "" {
				t.Fatalf("rejected submit changed the pass: %+v", run)
			}
		})
	}
	if _, err := svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, report(domain.QAVerdictPassed)); err != nil {
		t.Fatalf("valid submit after rejections: %v", err)
	}
}

// The same report may be delivered twice; a different one may not replace it.
func TestSubmitIsIdempotentAndFinal(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	pass, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	scenarios := report(domain.QAVerdictFailed)
	for range 2 {
		run, err := svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, scenarios)
		if err != nil || run.Verdict != domain.QAVerdictFailed {
			t.Fatalf("submit run=%+v err=%v, want the failed pass returned", run, err)
		}
	}
	if _, err := svc.Submit(f.ctx, f.worker, pass.Run.ID, prURL, oldSHA, report(domain.QAVerdictPassed)); !errors.Is(err, qasvc.ErrQAConflict) {
		t.Fatalf("different report err = %v, want ErrQAConflict", err)
	}
}

// A pass whose QA worker could not start ends as failed and releases the head.
func TestLaunchFailureReleasesTheHead(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	f.launcher.fails = true
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	if _, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual); err == nil {
		t.Fatal("trigger with a failing launcher succeeded, want an error")
	}
	runs := runsOf(t, f.store, f.worker)
	if len(runs) != 1 || runs[0].Status != domain.ReviewRunFailed || runs[0].FailureReason != qasvc.FailureLaunchFailed {
		t.Fatalf("runs = %+v, want one failed pass", runs)
	}

	f.launcher.fails = false
	again, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || !again.Created {
		t.Fatalf("trigger after launch failure created=%t err=%v, want a new pass", again.Created, err)
	}
}

func TestUnknownWorker(t *testing.T) {
	f := newFixture(t)
	svc := f.service(f.store, qacore.ModeManual, f.launcher)
	if _, err := svc.Trigger(f.ctx, "missing", "", domain.ReviewTriggerManual); !errors.Is(err, qasvc.ErrQANotFound) {
		t.Fatalf("trigger err = %v, want ErrQANotFound", err)
	}
	if _, err := svc.List(f.ctx, "missing"); !errors.Is(err, qasvc.ErrQANotFound) {
		t.Fatalf("list err = %v, want ErrQANotFound", err)
	}
}
