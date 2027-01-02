package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestProgressRoundTrip(t *testing.T) {
	for _, scenario := range []string{"complete", "failed", "overdue", "verified-overdue", "tied", "late", "long", "rollback", "late-fail", "rollback-wait",
		"notice-fail", "notice-final", "wait-fail", "wait-final"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			cfg := setConfigEnv(t)
			db := filepath.Join(t.TempDir(), "db")
			store, err := sqlite.Open(db)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			start := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			now := start
			clock := func() time.Time { return now }
			if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "ao", Path: "/tmp/ao", RegisteredAt: now}); err != nil {
				t.Fatal(err)
			}
			worker, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "ao", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, CreatedAt: now, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			id := string(worker.ID)
			deps := Deps{Now: clock, ProcessAlive: func(int) bool { return true }}
			var svc *reportsvc.Service
			var server *httptest.Server
			seq := 100
			newID := func() string { seq--; return fmt.Sprintf("rpt_%03d", seq) }
			connect := func() {
				svc = reportsvc.New(reportsvc.Deps{Store: store, Now: clock, NewID: newID})
				router := httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, httpd.APIDeps{Reports: svc}, httpd.ControlDeps{})
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/usage/sessions/memory" && scenario != "complete" {
						fmt.Fprintf(w, `{"sessions":[{"sessionId":%q,"sampledAt":%q,"processes":[{"pid":1,"ppid":0,"cpuPercent":2},{"pid":2,"ppid":1,"cpuPercent":95}]}]}`, id, now.Format(time.RFC3339))
						return
					}
					router.ServeHTTP(w, r)
				}))
				writeRunFileFor(t, cfg, server)
			}
			connect()
			defer func() { server.Close() }()
			reopen := func() {
				t.Helper()
				server.Close()
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				store, err = sqlite.Open(db)
				if err != nil {
					t.Fatal(err)
				}
				connect()
			}
			run := func(args ...string) string {
				t.Helper()
				out, stderr, err := executeCLI(t, deps, append([]string{"progress", id}, args...)...)
				if err != nil {
					t.Fatalf("%v: %v %s", args, err, stderr)
				}
				return out
			}
			read := func(state string) domain.WorkerProgress {
				t.Helper()
				var got domain.WorkerProgress
				out := run("--project", "ao", "--json")
				if err := json.Unmarshal([]byte(out), &got); err != nil || got.State != state {
					t.Fatalf("want %s, got %s (%v)", state, out, err)
				}
				return got
			}
			read("unknown")
			if kind, terminal, ok := strings.Cut(scenario, "-"); ok && (kind == "notice" || kind == "wait") {
				run("plan", "1m=first", "45m=finish")
				now = start.Add(30 * time.Second)
				run("confirm", "first", "result-1")
				wantVerified := now
				state := "waiting"
				now = start.Add(44 * time.Minute)
				if kind == "notice" {
					now = start.Add(45 * time.Minute)
					state = "overdue"
					if _, err := svc.CheckProgress(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					run("wait", "finish", "fixture", now.Add(2*time.Minute).Format(time.RFC3339))
				}
				wantRemaining := int64(start.Add(45*time.Minute).Sub(now) / time.Second)
				check := func() {
					t.Helper()
					p := read(state)
					if p.RemainingSeconds == nil || *p.RemainingSeconds != wantRemaining {
						t.Fatalf("expected %d seconds remaining, got %+v", wantRemaining, p)
					}
					if p.VerifiedAt == nil || !p.VerifiedAt.Equal(wantVerified) {
						t.Fatalf("verified at %v, want %v", p.VerifiedAt, wantVerified)
					}
				}
				records := func() []domain.ReportRecord {
					t.Helper()
					rows, err := store.ListProgressReports(ctx)
					if err != nil {
						t.Fatal(err)
					}
					return rows
				}
				before := records()
				now = start.Add(time.Minute)
				if _, _, err := executeCLI(t, deps, "progress", id, "confirm", "finish", "result-1"); err == nil {
					t.Fatal("accepted duplicate result")
				}
				forged := domain.ProgressEvent{Stage: "finish", Result: "result-2", VerifiedAt: &now}
				if _, err := svc.Create(ctx, reportsvc.CreateInput{SessionID: worker.ID, State: domain.ReportCheckpoint, Note: forged.Note()}); err == nil {
					t.Fatal("accepted a caller-supplied evidence time")
				}
				if !reflect.DeepEqual(before, records()) {
					t.Fatal("rejected result changed durable progress")
				}
				check()
				if terminal == "fail" {
					run("fail", "finish", "crash")
					state = "failed"
				} else {
					run("confirm", "finish", "result-2")
					wantVerified, state = now, "completed"
				}
				server.Close()
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				store, err = sqlite.Open(db)
				if err != nil {
					t.Fatal(err)
				}
				connect()
				check()
				now = start.Add(2 * time.Hour)
				check()
				return
			}
			if scenario == "long" {
				name := strings.Repeat("a", 500)
				run("plan", "5m="+name)
				now = start.Add(6 * time.Minute)
				if _, err := svc.CheckProgress(ctx); err != nil {
					t.Fatal(err)
				}
				read("overdue")
				records, err := store.ListProgressReports(ctx)
				if err != nil || len(records) != 2 || records[1].Note != domain.ProgressNotice(name) {
					t.Fatalf("long criterion: %v, rows=%d", err, len(records))
				}
				return
			}
			run("plan", "5m=tick", "15m=metrics", "45m=finish")
			if d, err := svc.CheckProgress(ctx); err != nil || d != 5*time.Minute {
				t.Fatalf("next=%v err=%v", d, err)
			}
			if scenario == "rollback" || scenario == "rollback-wait" {
				now = start.Add(61 * time.Second)
				run("confirm", "tick", "run1/tick")
				now = start.Add(time.Minute)
				if scenario == "rollback-wait" {
					run("wait", "metrics", "test-7", start.Add(3*time.Minute).Format(time.RFC3339))
					now = start.Add(62 * time.Second)
					if p := read("waiting"); p.WaitingFor != "test-7" {
						t.Fatalf("lost wait: %+v", p)
					}
					return
				}
				run("fail", "metrics", "crash")
				now = start.Add(62 * time.Second)
				if p := read("failed"); p.Failure != "crash" || !p.VerifiedAt.Equal(start.Add(61*time.Second)) {
					t.Fatalf("lost failure: %+v", p)
				}
				if _, _, err := executeCLI(t, deps, "progress", id, "confirm", "metrics", "invalid"); err == nil {
					t.Fatal("validation ignored failure")
				}
				now = start.Add(16 * time.Minute)
				if _, err := svc.CheckProgress(ctx); err != nil {
					t.Fatal(err)
				}
				records, err := store.ListProgressReports(ctx)
				if err != nil || len(records) != 3 {
					t.Fatalf("unexpected overdue notice: %v, rows=%d", err, len(records))
				}
				return
			}
			if scenario == "tied" {
				run("fail", "tick", "crash")
				read("failed")
				now = start.Add(6 * time.Minute)
				if _, err := svc.CheckProgress(ctx); err != nil {
					t.Fatal(err)
				}
				records, err := store.ListProgressReports(ctx)
				if err != nil || len(records) != 2 {
					t.Fatalf("unexpected overdue notice: %v, rows=%d", err, len(records))
				}
				if _, _, err := executeCLI(t, deps, "progress", id, "confirm", "tick", "after-failure"); err == nil {
					t.Fatal("validation ignored failure")
				}
				return
			}
			if scenario == "late" || scenario == "late-fail" {
				now = start.Add(6 * time.Minute)
				if scenario == "late-fail" {
					run("fail", "tick", "crash")
					read("failed")
				} else {
					run("confirm", "tick", "run1/tick")
					read("working")
				}
				if _, err := svc.CheckProgress(ctx); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
				if _, err := svc.CheckProgress(ctx); err != nil {
					t.Fatal(err)
				}
				records, err := store.ListProgressReports(ctx)
				if err != nil || len(records) != 3 || !strings.Contains(records[1].Note, `"overdue"`) {
					t.Fatalf("missing notice before late event: %v, rows=%d", err, len(records))
				}
				return
			}
			now = start.Add(time.Minute)
			if scenario == "verified-overdue" {
				verifiedAt := now
				deadline := start.Add(15 * time.Minute)
				checkAt := deadline.Add(time.Minute)
				run("confirm", "tick", "run1/tick")
				now = now.Add(time.Minute)
				run("wait", "metrics", "test-7", checkAt.Format(time.RFC3339))
				read("waiting")
				now = deadline
				if _, err := svc.CheckProgress(ctx); err != nil {
					t.Fatal(err)
				}
				reopen()
				now = checkAt.Add(-time.Second)
				if p := read("overdue"); p.WaitingFor != "test-7" || p.CheckAt == nil || !p.CheckAt.Equal(checkAt) {
					t.Fatalf("lost active wait after restart: %+v", p)
				}
				for _, at := range []time.Time{checkAt, checkAt.Add(time.Hour)} {
					now = at
					if _, err := svc.CheckProgress(ctx); err != nil {
						t.Fatal(err)
					}
					reopen()
					p := read("overdue")
					if p.Stage != "metrics" || p.Deadline == nil || !p.Deadline.Equal(deadline) || p.LastResult != "run1/tick" || p.VerifiedAt == nil || !p.VerifiedAt.Equal(verifiedAt) {
						t.Fatalf("changed verified progress or deadline: %+v", p)
					}
					out := run("--project", "ao", "--json")
					if strings.Contains(out, `"waitingFor"`) || strings.Contains(out, `"checkAt"`) {
						t.Fatalf("expired wait after restart: %s", out)
					}
				}
				rows, err := store.ListProgressReports(ctx)
				if err != nil || len(rows) != 4 || rows[3].Note != domain.ProgressNotice("metrics") || !rows[3].CreatedAt.Equal(deadline) {
					t.Fatalf("want one notice at deadline: %v, rows=%+v", err, rows)
				}
				return
			}
			if scenario == "complete" {
				run("confirm", "tick", "run1/tick=1000")
				p := read("working")
				if p.Stage != "metrics" || p.WorkerCPU != nil || p.ChildrenCPU != nil || !p.VerifiedAt.Equal(now) || !p.Deadline.Equal(start.Add(15*time.Minute)) {
					t.Fatalf("%+v", p)
				}
				now = now.Add(time.Minute)
				if _, _, err := executeCLI(t, deps, "progress", id, "confirm", "metrics", "run1/tick=1000"); err == nil {
					t.Fatal("accepted replay")
				}
				run("wait", "metrics", "test-7", now.Add(time.Minute).Format(time.RFC3339))
				p = read("waiting")
				if p.WaitingFor != "test-7" || !p.CheckAt.Equal(now.Add(time.Minute)) || !p.VerifiedAt.Equal(start.Add(time.Minute)) {
					t.Fatalf("%+v", p)
				}
				now = now.Add(time.Minute)
				read("unknown")
				run("confirm", "metrics", "run1/fps=59")
				if p = read("working"); p.Stage != "finish" || !p.Deadline.Equal(start.Add(45*time.Minute)) {
					t.Fatalf("%+v", p)
				}
				now = now.Add(time.Minute)
				run("confirm", "finish", "run1/report.json")
				if p = read("completed"); p.LastResult != "run1/report.json" || *p.RemainingSeconds != 41*60 {
					t.Fatalf("%+v", p)
				}
				return
			}
			checkAt := start.Add(6 * time.Minute)
			switch scenario {
			case "failed":
				run("fail", "tick", "Lua crashed")
				read("failed")
			case "overdue":
				run("wait", "tick", "test-7", checkAt.Format(time.RFC3339))
			}
			now = start.Add(4 * time.Minute)
			if _, err := svc.Create(ctx, reportsvc.CreateInput{SessionID: worker.ID, State: domain.ReportCheckpoint, Note: "child alive, frame 5000"}); err != nil {
				t.Fatal(err)
			}
			now = start.Add(5 * time.Minute)
			if _, err := svc.CheckProgress(ctx); err != nil {
				t.Fatal(err)
			}
			atDeadline := read(scenario)
			if scenario == "overdue" && (atDeadline.WaitingFor != "test-7" || atDeadline.CheckAt == nil || !atDeadline.CheckAt.Equal(checkAt)) {
				t.Fatalf("lost active wait at stage deadline: %+v", atDeadline)
			}
			reopen()
			// Reconnect with the clock behind the already observed 10:05 deadline.
			now = start.Add(4 * time.Minute)
			if _, err := svc.CheckProgress(ctx); err != nil {
				t.Fatal(err)
			}
			afterRestart := read(scenario)
			if afterRestart.Stage != "tick" || !afterRestart.Deadline.Equal(start.Add(5*time.Minute)) {
				t.Fatalf("stage changed after clock rollback: %+v", afterRestart)
			}
			if atDeadline.RemainingSeconds == nil || afterRestart.RemainingSeconds == nil {
				t.Fatal("missing budget")
			}
			if *afterRestart.RemainingSeconds != *atDeadline.RemainingSeconds {
				t.Fatalf("remaining seconds changed after clock rollback: %d -> %d", *atDeadline.RemainingSeconds, *afterRestart.RemainingSeconds)
			}
			if scenario == "overdue" {
				now = checkAt
				if p := read("overdue"); p.WaitingFor != "" || p.CheckAt != nil || p.VerifiedAt != nil {
					t.Fatalf("expired wait after restart: %+v", p)
				}
			}
			now = start.Add(48 * time.Minute)
			if _, err := svc.CheckProgress(ctx); err != nil {
				t.Fatal(err)
			}
			p := read(scenario)
			if p.VerifiedAt != nil || !p.Deadline.Equal(start.Add(5*time.Minute)) || p.ChildrenCPU == nil || *p.ChildrenCPU != 95 || *p.WorkerCPU != 2 {
				t.Fatalf("%+v", p)
			}
			reports, err := store.ListReportsBySession(ctx, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			notices := 0
			for _, r := range reports {
				if strings.Contains(r.Note, `"overdue"`) {
					notices++
				}
			}
			if scenario == "failed" && notices != 0 || scenario == "overdue" && notices != 1 {
				t.Fatalf("notices=%d", notices)
			}
		})
	}
}

func TestProgressUsage(t *testing.T) {
	for _, args := range [][]string{{"plan", "46m=late"}, {"plan", "2m=x", "1m=y"}, {"wait", "tick", "t", "bad"}, {"confirm", "tick"}} {
		_, _, err := executeCLI(t, Deps{}, append([]string{"progress", "w"}, args...)...)
		if err == nil || ExitCode(err) != 2 {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestProgressCPUUnknown(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	for _, tc := range []struct {
		name, processes string
		age             time.Duration
	}{
		{"first sample", `[{"pid":1,"ppid":0,"cpuPercent":0}]`, 0},
		{"stale", `[{"pid":1,"ppid":0,"cpuPercent":42}]`, time.Minute},
		{"ambiguous", `[{"pid":1,"ppid":0,"cpuPercent":42},{"pid":2,"ppid":0,"cpuPercent":22}]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s progressSample
			if err := json.Unmarshal([]byte(`{"processes":`+tc.processes+`}`), &s); err != nil {
				t.Fatal(err)
			}
			s.SampledAt = now.Add(-tc.age)
			p := domain.WorkerProgress{State: "unknown"}
			s.attach(&p, now)
			if p.WorkerCPU != nil || p.ChildrenCPU != nil || p.State != "unknown" {
				t.Fatalf("%+v", p)
			}
		})
	}
}
