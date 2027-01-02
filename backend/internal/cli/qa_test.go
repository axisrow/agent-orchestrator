package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	qaTestPR  = "https://github.com/example/repo/pull/7"
	qaTestSHA = "2222222222222222222222222222222222222222"
)

// newQAFakeDaemon points the CLI at a stub daemon and returns a function that
// records what the last API call was.
func newQAFakeDaemon(t *testing.T, reply http.HandlerFunc) *string {
	t.Helper()
	t.Setenv("AO_PROJECT_ID", "")
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(raw)
		reply(w, r)
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)
	return &got
}

// headAt stands in for the git checkout ao qa submit runs from.
func headAt(sha string) func(context.Context, string, ...string) ([]byte, error) {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "git" {
			return []byte(sha + "\n"), nil
		}
		return commandOutput(context.Background(), name, args...)
	}
}

func runQA(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	return executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }, CommandOutput: headAt(qaTestSHA)}, args...)
}

// The report describes the commit it is submitted from: a checkout at another
// commit, or no checkout at all, is refused before anything reaches the
// daemon.
func TestQASubmitRefusesACheckoutThatIsNotThePassCommit(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(report, []byte(`[]`), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	for _, tc := range []struct {
		name string
		git  func(context.Context, string, ...string) ([]byte, error)
	}{
		{"another commit", headAt("9999999999999999999999999999999999999999")},
		{"no checkout", func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("fatal: not a git repository")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newQAFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Errorf("a submit for the wrong commit reached the daemon")
				w.WriteHeader(http.StatusInternalServerError)
			})
			deps := Deps{ProcessAlive: func(int) bool { return true }, CommandOutput: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "git" {
					return tc.git(ctx, name, args...)
				}
				return commandOutput(ctx, name, args...)
			}}
			_, _, err := executeCLI(t, deps, "qa", "submit", "mer-1", "--run", "qa-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", report)
			if err == nil || ExitCode(err) != 2 || *got != "" {
				t.Fatalf("submit err=%v exit=%d daemon=%q, want a usage error and no request", err, ExitCode(err), *got)
			}
		})
	}
}

func TestQASubmitPostsTheReportBoundToRunPRAndCommit(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.json")
	raw := `[{"title":"Open the card","action":"Click the PR","expected":"The card opens","actual":"Nothing happened","evidence":"card.png","outcome":"failed"}]`
	if err := os.WriteFile(report, []byte(raw), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	got := newQAFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"run":{"id":"qa-1","prUrl":"`+qaTestPR+`","targetSha":"`+qaTestSHA+`","status":"complete","verdict":"failed"}}`)
	})

	out, stderr, err := runQA(t, "qa", "submit", "mer-1", "--run", "qa-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", report)
	if err != nil {
		t.Fatalf("submit: %v stderr=%s", err, stderr)
	}
	var body struct {
		RunID     string           `json:"runId"`
		PRURL     string           `json:"prUrl"`
		TargetSHA string           `json:"targetSha"`
		Scenarios []map[string]any `json:"scenarios"`
	}
	_, rest, _ := strings.Cut(*got, " ")
	_, sent, _ := strings.Cut(rest, " ")
	if err := json.Unmarshal([]byte(sent), &body); err != nil {
		t.Fatalf("decode sent body %q: %v", *got, err)
	}
	if !strings.HasPrefix(*got, "POST /api/v1/sessions/mer-1/qa/submit ") || body.RunID != "qa-1" || body.PRURL != qaTestPR ||
		body.TargetSHA != qaTestSHA || len(body.Scenarios) != 1 || body.Scenarios[0]["outcome"] != "failed" || body.Scenarios[0]["evidence"] != "card.png" {
		t.Fatalf("daemon got %q", *got)
	}
	if !strings.Contains(out, "recorded failed QA result for "+qaTestPR+" at 2222222") {
		t.Fatalf("output = %q", out)
	}
}

func TestQASubmitKeepsTheDaemonErrorAndRejectsBadUsage(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(report, []byte(`[]`), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	got := newQAFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"conflict","code":"QA_STALE","message":"qa: pass is for a commit that is no longer the PR head","requestId":"request-1"}`)
	})
	_, _, err := runQA(t, "qa", "submit", "mer-1", "--run", "qa-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", report)
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "QA_STALE") || !strings.Contains(err.Error(), "request-1") {
		t.Fatalf("stale submit err=%v exit=%d", err, ExitCode(err))
	}

	missing := filepath.Join(t.TempDir(), "missing.json")
	for _, args := range [][]string{
		{"qa", "submit", "mer-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", report},
		{"qa", "submit", "mer-1", "--run", "qa-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", missing},
		{"qa", "submit", "mer-1", "--run", "qa-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", "-"},
		{"qa", "submit", "--run", "qa-1", "--pr", qaTestPR, "--sha", qaTestSHA, "--report", report},
	} {
		before := *got
		if _, _, err := runQA(t, args...); err == nil || ExitCode(err) != 2 {
			t.Fatalf("%v err=%v exit=%d, want a usage error", args, err, ExitCode(err))
		}
		if *got != before {
			t.Fatalf("%v reached the daemon: %q", args, *got)
		}
	}
}

func TestQATriggerPostsThePRAndPrintsThePass(t *testing.T) {
	got := newQAFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"pr":{"prUrl":"`+qaTestPR+`","targetSha":"`+qaTestSHA+`"},"run":{"id":"qa-2","prUrl":"`+qaTestPR+`","targetSha":"`+qaTestSHA+`"},"created":true}`)
	})
	out, stderr, err := runQA(t, "qa", "trigger", "--session", "mer-1", "--pr", qaTestPR)
	if err != nil {
		t.Fatalf("trigger: %v stderr=%s", err, stderr)
	}
	if *got != "POST /api/v1/sessions/mer-1/qa/trigger "+`{"prUrl":"`+qaTestPR+`"}` {
		t.Fatalf("daemon got %q", *got)
	}
	if !strings.Contains(out, "started QA pass qa-2 for "+qaTestPR+" at 2222222") {
		t.Fatalf("output = %q", out)
	}

	newQAFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"conflict","code":"QA_GATE_CLOSED","message":"QA gate closed: ineligible","requestId":"request-2"}`)
	})
	_, _, err = runQA(t, "qa", "trigger", "mer-1")
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "QA_GATE_CLOSED") || !strings.Contains(err.Error(), "ineligible") {
		t.Fatalf("closed gate err=%v exit=%d", err, ExitCode(err))
	}
	if _, _, err := runQA(t, "qa", "trigger"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("trigger without a worker err=%v exit=%d, want a usage error", err, ExitCode(err))
	}
}

func TestQAListPrintsModeDecisionsAndPasses(t *testing.T) {
	newQAFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"mode":"manual","prs":[
			{"prUrl":"`+qaTestPR+`","targetSha":"`+qaTestSHA+`","reason":"ineligible","staleRun":{"id":"qa-1","targetSha":"1111111111111111111111111111111111111111","status":"failed","failureReason":"superseded by a newer commit"}},
			{"prUrl":"https://github.com/example/repo/pull/8","targetSha":"3333333333333333333333333333333333333333","reason":"run_exists","run":{"id":"qa-3","targetSha":"3333333333333333333333333333333333333333","status":"complete","verdict":"blocked","scenarios":[{}]}},
			{"prUrl":"https://github.com/example/repo/pull/9","targetSha":"4444444444444444444444444444444444444444","canStart":true}
		],"runs":[]}`)
	})
	out, stderr, err := runQA(t, "qa", "list", "mer-1")
	if err != nil {
		t.Fatalf("list: %v stderr=%s", err, stderr)
	}
	for _, want := range []string{
		"qa mode manual",
		qaTestPR + " at 222222222222: no pass; stale pass for 111111111111: failed (superseded by a newer commit) (ineligible)",
		"https://github.com/example/repo/pull/8 at 333333333333: blocked (1 scenario(s)) (run_exists)",
		"https://github.com/example/repo/pull/9 at 444444444444: no pass (can start)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output = %q, want a line %q", out, want)
		}
	}
}
