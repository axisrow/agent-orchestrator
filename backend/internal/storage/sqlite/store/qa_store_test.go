package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const qaPRURL = "https://github.com/example/repo/pull/7"

func qaPass(id, sha string) domain.QARun {
	return domain.QARun{
		ID:            id,
		SessionID:     "mer-1",
		PRURL:         qaPRURL,
		TargetSHA:     sha,
		TriggerSource: domain.ReviewTriggerManual,
		Status:        domain.ReviewRunRunning,
		CreatedAt:     time.Now().UTC().Truncate(time.Second),
	}
}

func runsForHead(t *testing.T, s *sqlite.Store, sha string) int {
	t.Helper()
	runs, err := s.ListQARunsBySession(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("list QA runs: %v", err)
	}
	n := 0
	for _, run := range runs {
		if run.TargetSHA == sha {
			n++
		}
	}
	return n
}

func wantDuplicate(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, domain.ErrDuplicateQARun) {
		t.Fatalf("%s err = %v, want ErrDuplicateQARun", what, err)
	}
}

// A PR head takes one pass however many triggers race for it, and the index
// that holds the head outlives the store that created it.
func TestQARunOnePassPerHeadUnderRacesAndRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)

	const racers = 16
	results := make(chan error, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results <- s.InsertQARun(ctx, qaPass(fmt.Sprintf("qa-%d", i), "1111"))
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	accepted, rejected := 0, 0
	for err := range results {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, domain.ErrDuplicateQARun):
			rejected++
		default:
			t.Fatalf("insert err = %v, want nil or ErrDuplicateQARun", err)
		}
	}
	if rows := runsForHead(t, s, "1111"); accepted != 1 || rejected != racers-1 || rows != 1 {
		t.Fatalf("accepted %d rejected %d rows %d, want 1, %d, 1", accepted, rejected, rows, racers-1)
	}
	if err := s.InsertQARun(ctx, qaPass("qa-2222", "2222")); err != nil {
		t.Fatalf("insert pass for another head of the same PR: %v", err)
	}

	// Restart: the next daemon reopens the same database and replays the trigger.
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	wantDuplicate(t, reopened.InsertQARun(ctx, qaPass("qa-replay", "1111")), "replayed insert")
	if rows := runsForHead(t, reopened, "1111"); rows != 1 {
		t.Fatalf("rows for the head after restart = %d, want 1", rows)
	}
}

// Only a running pass or one that judged the commit holds the head. A
// blocked, failed or cancelled pass leaves it free for another attempt.
func TestQARunHeadIsHeldOnlyByARunningOrJudgingPass(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Now().UTC()

	if err := s.InsertQARun(ctx, qaPass("qa-blocked", "1111")); err != nil {
		t.Fatalf("insert blocked pass: %v", err)
	}
	if ok, err := s.CompleteQARun(ctx, "qa-blocked", domain.QAVerdictBlocked, nil, now); !ok || err != nil {
		t.Fatalf("complete blocked pass ok=%t err=%v", ok, err)
	}
	if err := s.InsertQARun(ctx, qaPass("qa-after-blocked", "1111")); err != nil {
		t.Fatalf("pass after a blocked one: %v", err)
	}

	if err := s.InsertQARun(ctx, qaPass("qa-failed", "2222")); err != nil {
		t.Fatalf("insert failed pass: %v", err)
	}
	if ok, err := s.FailQARun(ctx, "qa-failed", "agent exited", now); !ok || err != nil {
		t.Fatalf("fail pass ok=%t err=%v", ok, err)
	}
	if err := s.InsertQARun(ctx, qaPass("qa-after-failed", "2222")); err != nil {
		t.Fatalf("pass after a failed one: %v", err)
	}

	cancelled := qaPass("qa-cancelled", "3333")
	cancelled.Status = domain.ReviewRunCancelled
	if err := s.InsertQARun(ctx, cancelled); err != nil {
		t.Fatalf("insert cancelled pass: %v", err)
	}
	if err := s.InsertQARun(ctx, qaPass("qa-after-cancelled", "3333")); err != nil {
		t.Fatalf("pass after a cancelled one: %v", err)
	}

	for _, tc := range []struct {
		sha, id string
		verdict domain.QAVerdict
	}{
		{"4444", "qa-passed", domain.QAVerdictPassed},
		{"5555", "qa-did-not-pass", domain.QAVerdictFailed},
	} {
		if err := s.InsertQARun(ctx, qaPass(tc.id, tc.sha)); err != nil {
			t.Fatalf("insert %s: %v", tc.id, err)
		}
		if ok, err := s.CompleteQARun(ctx, tc.id, tc.verdict, nil, now); !ok || err != nil {
			t.Fatalf("complete %s ok=%t err=%v", tc.id, ok, err)
		}
		wantDuplicate(t, s.InsertQARun(ctx, qaPass("qa-second-"+tc.sha, tc.sha)), "pass after a "+string(tc.verdict)+" one")
	}
}

// Of many submits for one pass exactly one is recorded, and the report comes
// back bound to its PR and commit.
func TestQARunSubmitIsRecordedOnce(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.InsertQARun(ctx, qaPass("qa-1", "1111")); err != nil {
		t.Fatalf("insert pass: %v", err)
	}

	const submitters = 8
	results := make(chan bool, submitters)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < submitters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ok, err := s.CompleteQARun(ctx, "qa-1", domain.QAVerdict(domain.QAVerdictPassed), nil, now)
			if err != nil {
				t.Errorf("submit %d err = %v", i, err)
			}
			results <- ok
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	recorded := 0
	for ok := range results {
		if ok {
			recorded++
		}
	}
	run, ok, err := s.GetQARun(ctx, "qa-1")
	if err != nil || !ok {
		t.Fatalf("get pass ok=%t err=%v", ok, err)
	}
	if recorded != 1 || run.Status != domain.ReviewRunComplete || run.Verdict != domain.QAVerdictPassed ||
		run.PRURL != qaPRURL || run.TargetSHA != "1111" || run.SessionID != "mer-1" || run.EndedAt == nil {
		t.Fatalf("recorded %d, run %+v", recorded, run)
	}
	if _, ok, err := s.GetQARun(ctx, "missing"); ok || err != nil {
		t.Fatalf("get missing pass ok=%t err=%v, want false nil", ok, err)
	}
}

func TestQARunReportKeepsScenarios(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if err := s.InsertQARun(ctx, qaPass("qa-1", "1111")); err != nil {
		t.Fatalf("insert pass: %v", err)
	}
	report := []domain.QAScenario{{
		Title: "Open the card", Action: "Click the PR", Expected: "The card opens",
		Actual: "Nothing happened", Evidence: "card.png", Outcome: domain.QAVerdictFailed,
	}}
	if ok, err := s.CompleteQARun(ctx, "qa-1", domain.QAVerdictFailed, report, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("complete pass ok=%t err=%v", ok, err)
	}
	runs, err := s.ListQARunsBySession(ctx, "mer-1")
	if err != nil || len(runs) != 1 || len(runs[0].Scenarios) != 1 || runs[0].Scenarios[0] != report[0] {
		t.Fatalf("runs %+v err=%v, want one pass carrying the scenario", runs, err)
	}
}
