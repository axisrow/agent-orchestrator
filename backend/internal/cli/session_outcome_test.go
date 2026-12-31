package cli

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionartifacts"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestSessionArtifactOutcome(t *testing.T) {
	ctx := t.Context()
	cfg := setConfigEnv(t)
	store := sqlitetest.MustOpen(t)
	now := time.Now().UTC()
	workspace := t.TempDir()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "ao", Path: workspace, RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	rec, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "ao", Kind: domain.KindWorker, Harness: domain.HarnessCodex,
		Activity:        domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		Metadata:        domain.SessionMetadata{WorkspacePath: workspace},
		RequestedOutput: domain.RequestedOutputArtifact, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := string(rec.ID)
	t.Setenv("AO_SESSION_ID", id)
	dir := sessionartifacts.Dir(cfg.dataDir, rec.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(dir, "plan.md")
	if err := os.WriteFile(plan, []byte("# Synthetic plan"), 0600); err != nil {
		t.Fatal(err)
	}
	deps := httpd.APIDeps{
		Reports:  reportsvc.New(reportsvc.Deps{Store: store, Now: func() time.Time { return now }}),
		Sessions: sessionsvc.NewWithDeps(sessionsvc.Deps{Store: store, DataDir: cfg.dataDir}),
	}
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, deps, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
		return out
	}
	run("report", "--done", "--note", "plan ready", "--artifact", plan)
	// Keep would-be launchers on a synthetic PATH. A fallback attempt would
	// record a marker without touching any desktop application.
	bin := t.TempDir()
	marker := filepath.Join(bin, "launched")
	t.Setenv("PATH", bin)
	t.Setenv("AO_TEST_LAUNCH_MARKER", marker)
	for _, name := range []string{"open", "xdg-open", "gio", "sh", "bash"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n: > \"$AO_TEST_LAUNCH_MARKER\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	run("preview", plan)
	current, ok, err := store.GetSession(ctx, rec.ID)
	if err != nil || !ok {
		t.Fatalf("get preview: %v, %v", ok, err)
	}
	u, err := url.Parse(current.Metadata.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+u.RequestURI(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = u.Host
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(string(body), "Synthetic plan") {
		t.Fatalf("render: %d, %v", resp.StatusCode, err)
	}
	other := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(other, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "preview", other)
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "PREVIEW_FILE_OUTSIDE_WORKSPACE") {
		t.Fatalf("outside preview: %v", err)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unexpected external launch: %v", err)
	}

	check := func(want bool) {
		t.Helper()
		for _, args := range [][]string{{"session", "get", id}, {"session", "ls", "--project", "ao"}} {
			out := run(args...)
			if strings.Contains(out, "completed") != want {
				t.Errorf("%v want completed=%v: %s", args, want, out)
			}
			raw := run(append(args, "--json")...)
			var response struct {
				Session struct {
					Outcome string `json:"reportedOutcome"`
				} `json:"session"`
				Data []struct {
					Outcome string `json:"reportedOutcome"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(raw), &response); err != nil {
				t.Fatal(err)
			}
			outcome := response.Session.Outcome
			if args[1] == "ls" {
				if len(response.Data) != 1 {
					t.Fatalf("expected one worker: %s", raw)
				}
				outcome = response.Data[0].Outcome
			}
			if (outcome == "completed") != want {
				t.Errorf("%v JSON want completed=%v: %s", args, want, raw)
			}
		}
	}
	check(false)
	if _, err := store.ClaimPendingReportBatch(ctx, "ao", "", "batch", now); err != nil {
		t.Fatal(err)
	}
	check(false)
	if n, err := store.AcknowledgeReportBatch(ctx, "ao", "batch", now); err != nil || n != 1 {
		t.Fatalf("ack = %d, %v", n, err)
	}
	check(true)
	for _, state := range []domain.ActivityState{domain.ActivityActive, domain.ActivityBlocked, domain.ActivityWaitingInput, domain.ActivityIdle} {
		current.Activity.State = state
		if err := store.UpdateSession(ctx, current); err != nil {
			t.Fatal(err)
		}
		check(state == domain.ActivityIdle)
	}
	if ok, err := store.RecordSessionLatestUserPrompt(ctx, rec.ID, "next task", now.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("next task: %v, %v", ok, err)
	}
	check(false)
}
