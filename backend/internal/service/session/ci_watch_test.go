package session

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestCIWatchRequiresWorkerLaunchRunAndCurrentHead(t *testing.T) {
	const pr = "https://github.com/acme/app/pull/912"
	const run = "https://github.com/acme/app/actions/runs/123"
	now := time.Now().UTC()
	st := newFakeStore()
	worker := domain.SessionRecord{ID: "worker", ProjectID: "demo", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now}}
	worker.Metadata.RuntimeLaunchID = "launch"
	worker.Metadata.AgentSessionID = "native"
	worker.Metadata.AgentSessionIDLaunchID = "launch"
	st.sessions[worker.ID] = worker
	st.prFacts[worker.ID] = []domain.PRFacts{{URL: pr, Number: 912, HeadSHA: "current", CI: domain.CIFailing}}
	st.prs[worker.ID] = []domain.PullRequest{{SessionID: worker.ID, URL: pr, HeadSHA: "current", LastSeenAt: now}}
	st.checks[pr] = []domain.PullRequestCheck{
		{Name: "old", URL: run + "/job/1", CommitHash: "old", Status: domain.PRCheckPassed},
		{Name: "unrelated", URL: run + "4/job/1", CommitHash: "current", Status: domain.PRCheckInProgress},
		{Name: "stand", URL: run + "/job/2", CommitHash: "current", Status: domain.PRCheckInProgress},
	}
	svc := &Service{store: st, clock: func() time.Time { return now }}
	check := func(want string) {
		t.Helper()
		rows, err := svc.List(t.Context(), ListFilter{ProjectID: "demo"})
		if err != nil || len(rows) != 1 {
			t.Fatalf("list rows=%d err=%v", len(rows), err)
		}
		one, err := svc.Get(t.Context(), worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range []domain.Session{one, rows[0]} {
			got := row.WatchedCI
			if want == "" && got == nil {
				continue
			}
			if got == nil || got.State != want || got.URL != run || got.Name != "stand" || got.HeadSHA != "current" || got.PRURL != pr || !got.Since.Equal(now) {
				t.Fatalf("watch=%+v want %q", got, want)
			}
		}
	}
	check("")
	svc.RecordCIWatch(t.Context(), worker.ID, "previous", "native", run, now)
	svc.RecordCIWatch(t.Context(), "other", "launch", "native", run, now)
	svc.RecordCIWatch(t.Context(), worker.ID, "launch", "native", "https://github.com/acme/other/actions/runs/123", now)
	svc.RecordCIWatch(t.Context(), worker.ID, "launch", "side", run, now)
	check("")
	svc.RecordCIWatch(t.Context(), worker.ID, "launch", "native", run, now)
	check("pending")
	for status, want := range map[domain.PRCheckStatus]string{domain.PRCheckPassed: "passing", domain.PRCheckFailed: "failing", domain.PRCheckCancelled: "cancelled", domain.PRCheckUnknown: ""} {
		st.checks[pr][2].Status = status
		check(want)
	}
	st.checks[pr][2].Status = domain.PRCheckPassed
	st.checks[pr][2].URL = run + "/job/3"
	check("")
	st.checks[pr][2].URL = run + "/job/2"
	check("passing")
	st.prs[worker.ID][0].LastSeenAt = now.Add(-time.Hour)
	check("")
	st.prs[worker.ID][0].LastSeenAt = now
	st.prFacts[worker.ID][0].HeadSHA = "new"
	check("")
	st.prFacts[worker.ID][0].HeadSHA = "current"
	worker.Activity.State = domain.ActivityActive
	st.sessions[worker.ID] = worker
	check("")
	worker.Activity.State = domain.ActivityIdle
	worker.Metadata.LatestUserPromptAt = now.Add(time.Second)
	st.sessions[worker.ID] = worker
	check("")
	worker.Metadata.LatestUserPromptAt = time.Time{}
	worker.Metadata.RuntimeLaunchID = "next"
	st.sessions[worker.ID] = worker
	check("")
}
