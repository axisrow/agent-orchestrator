package cli

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// TestReportRoundTrip pins the intentionally hand-mirrored CLI DTO to the real
// HTTP, service, and durable SQLite boundaries.
func TestReportRoundTrip(t *testing.T) {
	ctx := context.Background()
	cfg := setConfigEnv(t)
	dbDir := filepath.Join(t.TempDir(), "db")
	store, err := sqlite.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "ao", Path: "/tmp/ao", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "ao", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AO_SESSION_ID", string(session.ID))

	service := reportsvc.New(reportsvc.Deps{
		Store: store,
		Now:   func() time.Time { return now },
		NewID: func() string { return "rpt_roundtrip" },
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{Reports: service}, httpd.ControlDeps{})
	server := httptest.NewServer(router)
	writeRunFileFor(t, cfg, server)

	_, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }},
		"report", "--done", "--note", "real boundary",
		"--artifact", "artifact-one", "--artifact", "artifact-two",
		"--pr-reviewed", "https://github.com/aoagents/agent-orchestrator/pull/4488")
	server.Close()
	if err != nil {
		t.Fatalf("report: %v\nstderr=%s", err, stderr)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := sqlite.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, ok, err := reopened.GetReport(ctx, "rpt_roundtrip")
	if err != nil || !ok {
		t.Fatalf("persisted report: ok=%v err=%v", ok, err)
	}
	if got.SessionID != session.ID || got.ProjectID != session.ProjectID || got.State != domain.ReportDone || got.Note != "real boundary" || got.DeliveryState != domain.ReportPending || !got.AvailableAt.Equal(now) || !got.SettlementDeadline.Equal(now.Add(domain.ReportSettlementWindow)) || got.RepeatCount != 1 || len(got.Outputs) != 3 || got.Outputs[1].Reference != "artifact-two" || got.Outputs[2].Kind != domain.ReportOutputPRReviewed {
		t.Fatalf("persisted report = %+v", got)
	}
	persistedSession, ok, err := reopened.GetSession(ctx, session.ID)
	if err != nil || !ok || persistedSession.IsTerminated {
		t.Fatalf("session changed by done report: session=%+v ok=%v err=%v", persistedSession, ok, err)
	}
}

// A retried CLI submission after daemon restart must preserve the original
// deadline, even when it has passed, and never replay delivery callbacks.
func TestWorkerReportRetry(t *testing.T) {
	const condition = "checks-passed=https://github.com/o/r/pull/42"
	for _, tc := range []struct {
		state domain.ReportState
		note  string
		extra []string
	}{
		{domain.ReportDone, "finished", nil},
		{domain.ReportBlocked, "missing approval", nil},
		{domain.ReportWaiting, "CI", []string{"--condition", condition, "--for", "1m"}},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			ctx := context.Background()
			cfg := setConfigEnv(t)
			db := t.TempDir()
			start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			var worker domain.SessionID
			emissions := 0
			for attempt := 0; attempt < 2; attempt++ {
				st, err := sqlite.Open(db)
				if err != nil {
					t.Fatal(err)
				}
				if attempt == 0 {
					if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "ao", Path: "/tmp/ao", RegisteredAt: start}); err != nil {
						t.Fatal(err)
					}
					session, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "ao", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: start}, CreatedAt: start, UpdatedAt: start})
					if err != nil {
						t.Fatal(err)
					}
					worker = session.ID
					t.Setenv("AO_SESSION_ID", string(worker))
				}
				svc := reportsvc.New(reportsvc.Deps{Store: st, Now: func() time.Time { return start.Add(time.Duration(attempt) * time.Hour) }, OnCreated: func(domain.ReportRecord) { emissions++ }})
				srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, httpd.APIDeps{Reports: svc}, httpd.ControlDeps{}))
				writeRunFileFor(t, cfg, srv)
				args := append([]string{"report", "--" + string(tc.state), "--request-id", "step-1", "--note", tc.note}, tc.extra...)
				_, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
				srv.Close()
				if err != nil {
					t.Fatalf("%v: %s", err, stderr)
				}
				rows, err := st.ListReportsBySession(ctx, worker)
				if err != nil || len(rows) != 1 || emissions != 1 {
					t.Fatalf("rows=%+v emissions=%d err=%v", rows, emissions, err)
				}
				r := rows[0]
				if r.State != tc.state || r.Note != tc.note || !r.CreatedAt.Equal(start) || r.Validate() != nil {
					t.Fatalf("report=%+v", r)
				}
				if tc.state == domain.ReportWaiting && (r.WaitCondition != condition || !r.WaitUntil.Equal(start.Add(time.Minute))) {
					t.Fatalf("wait=%+v", r)
				}
				rendered := (reportsvc.PreparedBatch{Reports: rows}).Render()
				if !strings.Contains(rendered, "["+string(tc.state)+"]") || (tc.state == domain.ReportWaiting && (!strings.Contains(rendered, condition) || !strings.Contains(rendered, "2025-01-01T00:01:00Z"))) {
					t.Fatalf("rendered=%s", rendered)
				}
				session, ok, err := st.GetSession(ctx, worker)
				if err != nil || !ok || session.IsTerminated || session.Activity.State != domain.ActivityActive {
					t.Fatalf("claim changed worker: %+v %v", session, err)
				}
				if _, err := svc.Create(ctx, reportsvc.CreateInput{SessionID: worker, RequestID: "step-1", State: domain.ReportDone, Note: "different"}); err == nil {
					t.Fatal("request ID reuse accepted")
				}
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
