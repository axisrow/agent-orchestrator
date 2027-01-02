package autoreview

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Hold a real manual and push launch inside the engine's worker locks. No
// provider is involved. All reservations and subsequent reads use SQLite.
type externalGate struct{}
type lockTestLauncher struct {
	reviewcore.Launcher
	started chan domain.SessionID
}

func (*lockTestLauncher) InterfaceMode(domain.ReviewerHarness) domain.ReviewerInterfaceMode {
	return domain.ReviewerInterfaceTUI
}
func (*lockTestLauncher) Preflight(context.Context, domain.ReviewerHarness, string, ...domain.ReviewerInterfaceMode) error {
	return nil
}
func (*lockTestLauncher) Reusable(domain.ReviewerHarness) bool                { return false }
func (*lockTestLauncher) Alive(context.Context, string, string) (bool, error) { return true, nil }
func (*lockTestLauncher) Destroy(context.Context, string) error               { return nil }
func (l *lockTestLauncher) Spawn(ctx context.Context, s reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	l.started <- s.WorkerID
	if gate, ok := ctx.Value(externalGate{}).(chan struct{}); ok {
		<-gate
		return reviewcore.LaunchResult{}, errors.New("external launch released")
	}
	return reviewcore.LaunchResult{HandleID: string(s.WorkerID), LaunchID: s.LaunchID}, nil
}

type recordingReviewService struct {
	*reviewsvc.Service
	attempts chan domain.SessionID
	created  chan domain.SessionID
}

func (s recordingReviewService) TriggerAutoObserved(ctx context.Context, id domain.SessionID, h domain.ReviewerHarness, url, head string) (reviewcore.TriggerResult, error) {
	s.attempts <- id
	result, err := s.Service.TriggerAutoObserved(ctx, id, h, url, head)
	if result.Created {
		s.created <- id
	}
	return result, err
}

func TestObservedAdmissionSkipsExternallyLockedWorkers(t *testing.T) {
	ctx := t.Context()
	db := sqlitetest.MustOpen(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.UpsertProject(ctx, domain.ProjectRecord{ID: "p1", Path: t.TempDir(), RegisteredAt: time.Now()}))
	_, st, _ := newParallelReviewFixture()
	prs := make([]domain.PullRequest, 3)
	persist := func(pr domain.PullRequest) {
		t.Helper()
		pr.UpdatedAt = time.Now().UTC()
		check(db.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve))
	}
	for i, s := range st.sessions {
		s.Metadata.WorkspacePath = t.TempDir()
		s.Activity.LastActivityAt = time.Now().Add(-time.Hour)
		saved, err := db.CreateSession(ctx, s)
		check(err)
		pr := st.prs[s.ID]
		pr.SessionID = saved.ID
		pr.URL = fmt.Sprintf("https://github.com/o/r/pull/%d", pr.Number)
		pr.SourceBranch = "branch-" + string(saved.ID)
		prs[i] = pr
		persist(pr)
	}
	l := &lockTestLauncher{started: make(chan domain.SessionID, 8)}
	e := reviewcore.New(reviewcore.Deps{Store: db, Sessions: db, PRs: db, Projects: db, Launcher: l})
	svc := recordingReviewService{reviewsvc.New(e, db), make(chan domain.SessionID, 16), make(chan domain.SessionID, 8)}
	want := func(ch <-chan domain.SessionID, id domain.SessionID) {
		t.Helper()
		select {
		case got := <-ch:
			if got != id {
				t.Fatalf("got worker %s want %s", got, id)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("worker %s blocked behind externally owned review locks", id)
		}
	}
	var gates [2]chan struct{}
	var returned [2]chan struct{}
	for i := range gates {
		gates[i] = make(chan struct{})
		returned[i] = make(chan struct{})
		opts := reviewcore.TriggerOptions{Harness: domain.ReviewerCodex, Source: domain.ReviewTriggerManual}
		if i == 1 {
			opts.Source = domain.ReviewTriggerAuto
			opts.PushTriggered = true
		}
		go func(gate chan struct{}) {
			defer close(returned[i])
			_, _ = e.TriggerWithOptions(context.WithValue(ctx, externalGate{}, gate), prs[i].SessionID, opts)
		}(gates[i])
		t.Cleanup(func() {
			if gates[i] != nil {
				close(gates[i])
			}
			waitParallelReviewDone(t, returned[i])
		})
		want(l.started, prs[i].SessionID)
	}
	c := New(db, svc, Config{SweepInterval: time.Hour})
	daemon, cancel := context.WithCancel(ctx)
	done := c.Start(daemon)
	t.Cleanup(func() { cancel(); waitParallelReviewDone(t, done) })
	wake := func(pr domain.PullRequest) {
		t.Helper()
		c.ObservePR(cdc.Event{Seq: 1, SessionID: string(pr.SessionID), Type: cdc.EventPRUpdated, Payload: []byte(fmt.Sprintf(`{"url":"%s","state":"open"}`, pr.URL))})
		want(svc.attempts, pr.SessionID)
	}
	for _, pr := range prs {
		wake(pr)
	}
	want(l.started, prs[2].SessionID)
	want(svc.created, prs[2].SessionID)
	cancel()
	waitParallelReviewDone(t, done)
	c.observedMu.Lock()
	pending := len(c.normalRuns)
	c.observedMu.Unlock()
	if pending != 0 {
		t.Fatalf("%d operations still waiting on external locks after shutdown", pending)
	}

	// After restart the same two owners still hold their locks. Re-read the
	// new head and the draft transition when the periodic pass retries.
	c = New(db, svc, Config{SweepInterval: time.Hour})
	next, stop := context.WithCancel(ctx)
	retired := c.Start(next)
	t.Cleanup(func() { stop(); waitParallelReviewDone(t, retired) })
	wake(prs[0])
	wake(prs[1])
	sweep, finish := context.WithTimeout(next, 3*time.Second)
	defer finish()
	check(c.Sweep(sweep))
	check(sweep.Err())
	prs[0].HeadSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	prs[1].Draft = true
	persist(prs[0])
	persist(prs[1])
	release := func(i int) {
		close(gates[i])
		gates[i] = nil
		waitParallelReviewDone(t, returned[i])
	}
	release(0)
	check(c.Sweep(sweep))
	check(sweep.Err())
	want(l.started, prs[0].SessionID)
	release(1)
	check(c.Sweep(next))
	for i, pr := range prs {
		runs, err := db.ListReviewRunsBySession(ctx, pr.SessionID)
		check(err)
		active := 0
		for _, run := range runs {
			if run.Status == domain.ReviewRunRunning {
				active++
				if run.TargetSHA != pr.HeadSHA {
					t.Fatalf("stale run on %s", pr.URL)
				}
			}
		}
		if i == 1 && active != 0 || i != 1 && active != 1 {
			t.Fatalf("worker %s has %d running reviews", pr.SessionID, active)
		}
	}
	if len(l.started) != 0 {
		t.Fatal("duplicate launch")
	}
}
