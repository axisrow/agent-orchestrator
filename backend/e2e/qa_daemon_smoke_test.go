//go:build !windows

package e2e

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// External OpenCode ACP is a deterministic offline double, never a model call.
func TestFakeQAACP(t *testing.T) {
	if os.Getenv("AO_E2E_FAKE_QA_ACP") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 8192), 8<<20)
	var cwd string
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cwd string `json:"cwd"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		if req.Method == "session/new" {
			cwd = req.Params.Cwd
		}
		switch req.Method {
		case "initialize":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{}}},"authMethods":[]}}`+"\n", req.ID)
		case "session/new", "session/load", "session/resume":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"fake-qa-provider"}}`+"\n", req.ID)
		case "session/prompt":
			f, err := os.OpenFile(os.Getenv("AO_E2E_QA_CALLS"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				os.Exit(3)
			}
			fmt.Fprintln(f, cwd, string(scanner.Bytes()))
			f.Close()
			msg := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fake-qa-provider","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"QA synthetic fixture"}}}}`
			if strings.Contains(filepath.ToSlash(cwd), "/background-tasks/") {
				msg = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fake-qa-provider","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"{\"title\":\"QA fixture\",\"slug\":\"qa-fixture\"}"}}}}`
			}
			fmt.Fprintln(os.Stdout, msg)
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", req.ID)
		default:
			if len(req.ID) > 0 {
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", req.ID)
			}
		}
	}
	os.Exit(0)
}

// injectQAObservation retries only SQLite's stale-snapshot promotion failure.
// The smoke fixture deliberately has a second Store while the real daemon is
// writing. Its deferred transaction can read an old WAL snapshot, which
// busy_timeout cannot repair. WriteSCMObservation rolls back before returning;
// rerunning the whole fixture observation starts a fresh snapshot. This is
// not a general production retry or permission to ignore DB errors.
func injectQAObservation(ctx context.Context, write func() error) error {
	const busySnapshot = 517 // SQLITE_BUSY_SNAPSHOT (extended SQLite result)
	const maxAttempts = 5
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := write()
		var coded interface{ Code() int }
		if err == nil || attempt == maxAttempts || !errors.As(err, &coded) || coded.Code() != busySnapshot {
			return err
		}
	}
}

type qaSQLiteTestError int

func (e qaSQLiteTestError) Code() int     { return int(e) }
func (e qaSQLiteTestError) Error() string { return fmt.Sprintf("sqlite code %d", e) }

func TestInjectQAObservationRetriesOnlyStaleSnapshot(t *testing.T) {
	stale := qaSQLiteTestError(517)
	for _, tc := range []struct {
		name      string
		results   []error
		wantCalls int
		wantErr   error
	}{
		{"fresh", []error{nil}, 1, nil},
		{"stale snapshot then fresh", []error{fmt.Errorf("write PR: %w", stale), nil}, 2, nil},
		{"ordinary BUSY not retried", []error{qaSQLiteTestError(5), nil}, 1, qaSQLiteTestError(5)},
		{"other constraint not retried", []error{qaSQLiteTestError(19), nil}, 1, qaSQLiteTestError(19)},
		{"bounded stale snapshot", []error{stale, stale, stale, stale, stale}, 5, stale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := injectQAObservation(context.Background(), func() error {
				result := tc.results[calls]
				calls++
				return result
			})
			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) {
				t.Fatalf("calls=%d err=%v; want %d %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
	t.Run("cancel before retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		err := injectQAObservation(ctx, func() error {
			calls++
			cancel()
			return stale
		})
		if calls != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
}

// Exercise the real SQLite driver with independent writer pools and an
// explicitly ordered competing commit, rather than relying on daemon timing.
func TestInjectQAObservationWithSQLiteWAL(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "fixture.db") + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open(sqlite.DriverName, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	daemon, fixture := open(), open()
	for _, statement := range []string{
		"CREATE TABLE observation (head TEXT PRIMARY KEY)",
		"CREATE TABLE worker (n INTEGER)",
		"INSERT INTO worker VALUES (0)",
	} {
		if _, err := daemon.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	attempts := 0
	err := injectQAObservation(ctx, func() error {
		attempts++
		tx, err := fixture.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM observation").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("unexpected observation count %d", count)
		}
		if attempts == 1 {
			if _, err := daemon.ExecContext(ctx, "UPDATE worker SET n=n+1"); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO observation VALUES ('exact-head')"); err != nil {
			return fmt.Errorf("write observation: %w", err)
		}
		return tx.Commit()
	})
	if err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v; want exactly one retry after stale snapshot", attempts, err)
	}
	var head string
	var n int
	if err := fixture.QueryRowContext(ctx, "SELECT head FROM observation").Scan(&head); err != nil || head != "exact-head" {
		t.Fatalf("head=%q err=%v", head, err)
	}
	if err := fixture.QueryRowContext(ctx, "SELECT n FROM worker").Scan(&n); err != nil || n != 1 {
		t.Fatalf("daemon update=%d err=%v", n, err)
	}
}

func TestQARealDaemonOffline(t *testing.T) {
	// This is a new HOME with no credentials, a fake ACP binary, blocked outbound
	// HTTP and local Git remotes only. No real model or SCM request is needed.
	home, binDir := t.TempDir(), t.TempDir()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	for _, kv := range os.Environ() {
		key := strings.SplitN(kv, "=", 2)[0]
		u := strings.ToUpper(key)
		if strings.Contains(u, "TOKEN") || strings.Contains(u, "API_KEY") || strings.Contains(u, "APIKEY") || strings.Contains(u, "PASSWORD") || strings.Contains(u, "SECRET") || strings.HasPrefix(u, "ANTHROPIC_") || strings.HasPrefix(u, "OPENAI_") || strings.HasPrefix(u, "GITHUB_") || strings.HasPrefix(u, "GH_") || strings.HasPrefix(u, "AO_") {
			t.Setenv(key, "")
		}
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, "http://127.0.0.1:1")
	}
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")
	t.Setenv("no_proxy", "localhost,127.0.0.1")
	t.Setenv("AO_HARNESS_UPDATE_CHECKS", "off")
	for _, key := range []string{"AO_UPDATE_WHILE_RUNNING", "AO_UPDATE_WHEN_IDLE", "AO_VERSION_REFRESH", "AO_TUI_VERSION_REFRESH", "AO_MANAGED_HARNESS_INSTALLS"} {
		t.Setenv(key, "off")
	}
	t.Setenv("AO_TELEMETRY_REMOTE", "off")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("OPENCODE_DATA_DIR", t.TempDir())
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	t.Setenv("AO_E2E_TEST_BINARY", testBin)
	t.Setenv("AO_E2E_FAKE_QA_ACP", "1")
	callsPath := filepath.Join(t.TempDir(), "qa-provider.log")
	t.Setenv("AO_E2E_QA_CALLS", callsPath)
	shim := "#!/bin/sh\ncase \"$1\" in\n  acp) exec \"$AO_E2E_TEST_BINARY\" -test.run='^TestFakeQAACP$' ;;\n  auth) printf '0 credentials\\n' ;;\n  --version) printf '2.0.0\\n' ;;\n  *) exit 2 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(binDir, "opencode"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gh", "glab", "codex", "claude", "gemini", "pi", "agy", "omp", "deepseek", "mimo"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 91\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dataDir := t.TempDir()
	d := startDaemon(t, dataDir)
	defer func() {
		if t.Failed() {
			t.Logf("test daemon log tail:\n%s", d.tailLog())
		}
	}()
	d.mustCall("PATCH", "/settings/session-interface", http.StatusOK, map[string]any{"defaultSessionMode": "chat"}, nil)
	ctx := context.Background()
	// The actual daemon and actual launcher own session creation. The store is
	// only used to inject synthetic external SCM facts. No approval is seeded.
	st, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=qa-test", "GIT_AUTHOR_EMAIL=qa@example.invalid", "GIT_COMMITTER_NAME=qa-test", "GIT_COMMITTER_EMAIL=qa@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	type fixture struct {
		worker                  domain.SessionRecord
		project, pr, base, head string
	}
	makeFixture := func(mode string, draft bool) fixture {
		t.Helper()
		project := seedProject(t, d, "qa-"+mode)
		d.mustCall("PUT", "/projects/"+project+"/config", http.StatusOK, map[string]any{"config": map[string]any{"qaMode": mode, "worker": map[string]any{"agent": "opencode-v2"}, "orchestrator": map[string]any{"agent": "opencode-v2"}}}, nil)
		impl := spawn(t, d, map[string]any{"projectId": project, "kind": "worker", "harness": "opencode-v2", "mode": "chat", "prompt": "Synthetic implementation fixture"})
		worker, ok, err := st.GetSession(ctx, domain.SessionID(impl.Session.ID))
		if err != nil || !ok {
			t.Fatalf("worker read: %v %v", ok, err)
		}
		if worker.Metadata.WorkspacePath == "" {
			t.Fatalf("worker workspace missing: %s", worker.ID)
		}
		ws := worker.Metadata.WorkspacePath
		base := runGit(ws, "rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(ws, "qa-fixture.txt"), []byte("synthetic acceptance fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(ws, "add", "qa-fixture.txt")
		runGit(ws, "commit", "-m", "test fixture only")
		head := runGit(ws, "rev-parse", "HEAD")
		number := 1
		if mode == "auto" {
			number = 2
		}
		url := fmt.Sprintf("https://github.com/example-invalid/qa-fixture/pull/%d", number)
		now := time.Now().UTC()
		pr := domain.PullRequest{
			URL: url, SessionID: worker.ID, Number: number, Title: "Synthetic local QA test",
			HeadSHA: head, BaseSHA: base, SourceBranch: worker.Metadata.Branch, TargetBranch: "main",
			Provider: "github", Host: "github.com", Repo: "example-invalid/qa-fixture", ProviderID: fmt.Sprintf("%d", 100000+number),
			Draft: draft, CI: domain.CIPending, Review: domain.ReviewRequired, Mergeability: domain.MergeBlocked,
			UpdatedAt: now, ObservedAt: now,
		}
		if err := injectQAObservation(ctx, func() error {
			return st.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve)
		}); err != nil {
			t.Fatal(err)
		}
		if err := injectQAObservation(ctx, func() error { return st.TouchPRSeen(ctx, url, now) }); err != nil {
			t.Fatal(err)
		}
		return fixture{worker, project, url, base, head}
	}
	observe := func(f fixture, update func(*domain.PullRequest)) domain.PullRequest {
		t.Helper()
		prs, err := st.ListPRsBySession(ctx, f.worker.ID)
		if err != nil || len(prs) != 1 || prs[0].URL != f.pr {
			t.Fatalf("read fixture PR: %+v %v", prs, err)
		}
		pr := prs[0]
		update(&pr)
		now := time.Now().UTC()
		pr.UpdatedAt, pr.ObservedAt = now, now
		// Commit two equal observations, including the same Ready/head identity.
		// A repeated observation must not reserve another QA pass.
		for i := 0; i < 2; i++ {
			if err := injectQAObservation(ctx, func() error {
				return st.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve)
			}); err != nil {
				t.Fatal(err)
			}
			if err := injectQAObservation(ctx, func() error { return st.TouchPRSeen(ctx, pr.URL, now) }); err != nil {
				t.Fatal(err)
			}
		}
		return pr
	}
	checkNoApproval := func(f fixture, head string) {
		t.Helper()
		runs, err := st.ListReviewRunsBySession(ctx, f.worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs {
			if run.PRURL == f.pr && run.TargetSHA == head && run.Status == domain.ReviewRunComplete && run.Verdict == domain.VerdictApproved {
				t.Fatalf("QA fixture must not have a prior approval for %s", head)
			}
		}
	}
	cli := func(workingDir, report string, args ...string) (string, error) {
		cmd := exec.Command(buildDaemon(t), args...)
		cmd.Dir = workingDir
		cmd.Env = append(os.Environ(), "AO_DATA_DIR="+d.dataDir, "AO_RUN_FILE="+filepath.Join(d.dataDir, "running.json"), fmt.Sprintf("AO_PORT=%d", d.port))
		cmd.Stdin = strings.NewReader(report)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	list := func(f fixture) controllers.ListQAResponse {
		t.Helper()
		var res controllers.ListQAResponse
		d.mustCall("GET", "/sessions/"+string(f.worker.ID)+"/qa", http.StatusOK, nil, &res)
		return res
	}
	checkLinked := func(f fixture, expectedHead string, expectedRuns int) domain.QARun {
		t.Helper()
		res := list(f)
		var exact domain.QARun
		matches := 0
		for _, run := range res.Runs {
			if run.TargetSHA == expectedHead {
				exact = run
				matches++
			}
		}
		if len(res.Runs) != expectedRuns || matches != 1 || exact.QASessionID == "" {
			t.Fatalf("missing single exact run/link for %s: %+v\n%s", expectedHead, res, d.tailLog())
		}
		qa, ok, err := st.GetSession(ctx, exact.QASessionID)
		if err != nil || !ok || qa.ID == f.worker.ID || !qa.ReviewOnly || qa.AutoReviewEnabled || qa.Metadata.WorkspacePath == "" || qa.Metadata.WorkspacePath == f.worker.Metadata.WorkspacePath {
			t.Fatalf("invalid QA worker record: %+v %v %v", qa, ok, err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			data, _ := os.ReadFile(callsPath)
			for _, line := range strings.Split(string(data), "\n") {
				if strings.Contains(line, qa.Metadata.WorkspacePath) && strings.Contains(line, exact.ID) && strings.Contains(line, expectedHead) {
					t.Logf("actual QA ACP prompt and worktree: %s at %s", qa.ID, expectedHead)
					return exact
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("QA provider never received exact prompt: %s\n%s", qa.ID, d.tailLog())
		return domain.QARun{}
	}
	manual := makeFixture("manual", false)
	checkNoApproval(manual, manual.head)
	if res := list(manual); len(res.Runs) != 0 || res.Mode != "manual" || len(res.PRs) != 1 || !res.PRs[0].CanStart {
		t.Fatalf("manual fixture should be eligible without approval but not started: %+v", res)
	}
	out, err := cli(manual.worker.Metadata.WorkspacePath, "", "qa", "trigger", string(manual.worker.ID))
	if err != nil || !strings.Contains(out, "started QA pass") {
		t.Fatalf("real CLI trigger: %v\n%s\n%s", err, out, d.tailLog())
	}
	mrun := checkLinked(manual, manual.head, 1)
	out, err = cli(manual.worker.Metadata.WorkspacePath, "", "qa", "trigger", string(manual.worker.ID))
	if err != nil || !strings.Contains(out, "already holds") {
		t.Fatalf("duplicate CLI trigger: %v %s", err, out)
	}
	checkLinked(manual, manual.head, 1)
	checkNoApproval(manual, manual.head)
	qa, _, _ := st.GetSession(ctx, mrun.QASessionID)
	ws := qa.Metadata.WorkspacePath
	runGit(ws, "checkout", "--detach", manual.base)
	report := `[{"title":"fixture","action":"read qa-fixture.txt","expected":"synthetic acceptance fixture","actual":"synthetic acceptance fixture","evidence":"local file content verified","outcome":"passed"}]`
	args := []string{"qa", "submit", string(manual.worker.ID), "--run", mrun.ID, "--pr", manual.pr, "--sha", manual.head, "--report", "-"}
	out, err = cli(ws, report, args...)
	if err == nil || !strings.Contains(out, "submit from the exact commit") {
		t.Fatalf("wrong SHA accepted: %v %s", err, out)
	}
	runGit(ws, "checkout", "--detach", manual.head)
	content, err := os.ReadFile(filepath.Join(ws, "qa-fixture.txt"))
	if err != nil || string(content) != "synthetic acceptance fixture\n" {
		t.Fatalf("actual fixture read %q %v", content, err)
	}
	out, err = cli(ws, report, args...)
	if err != nil || !strings.Contains(out, "recorded passed QA result") {
		t.Fatalf("exact SHA submission failed: %v %s", err, out)
	}
	if res := list(manual); len(res.Runs) != 1 || res.Runs[0].Verdict != domain.QAVerdictPassed {
		t.Fatalf("PASS not durable: %+v", res)
	}
	t.Log("manual spawn, exact SHA reject/accept, duplicate pass: PASS")
	auto := makeFixture("auto", true)
	checkNoApproval(auto, auto.head)
	if res := list(auto); len(res.Runs) != 0 || len(res.PRs) != 1 || res.PRs[0].CanStart || res.PRs[0].Reason != "ineligible" {
		t.Fatalf("draft fixture must not be eligible or started: %+v", res)
	}
	out, err = cli(auto.worker.Metadata.WorkspacePath, "", "qa", "trigger", string(auto.worker.ID))
	if err == nil || !strings.Contains(out, "QA_GATE_CLOSED") || !strings.Contains(out, "ineligible") {
		t.Fatalf("draft trigger was not refused: %v %s", err, out)
	}
	// The provider marks the same head Ready. Do not commit/push again or
	// fabricate a review/CI event. A real daemon must admit QA on this exact H.
	ready := observe(auto, func(pr *domain.PullRequest) { pr.Draft = false })
	if ready.HeadSHA != auto.head {
		t.Fatalf("Ready observation unexpectedly changed head: %s", ready.HeadSHA)
	}
	waitAuto := func(f fixture, head string, count int) domain.QARun {
		t.Helper()
		// The minute sweep remains a recovery path. This test proves actual QA
		// admission and deduplication, not causality of a particular wake source.
		deadline := time.Now().Add(75 * time.Second)
		var seen string
		for time.Now().Before(deadline) {
			res := list(f)
			for _, run := range res.Runs {
				if run.TargetSHA != head {
					continue
				}
				if seen == "" {
					seen = run.ID
					deadline = run.CreatedAt.Add(60 * time.Second)
					t.Logf("auto coordinator reserved pass %s at %s", run.ID, run.CreatedAt)
				}
				if run.QASessionID != "" || run.Status != domain.ReviewRunRunning {
					return checkLinked(f, head, count)
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		return checkLinked(f, head, count)
	}
	arun := waitAuto(auto, auto.head, 1)
	if arun.TriggerSource != domain.ReviewTriggerAuto {
		t.Fatalf("auto trigger source %s", arun.TriggerSource)
	}
	checkNoApproval(auto, auto.head)
	out, err = cli(auto.worker.Metadata.WorkspacePath, "", "qa", "trigger", string(auto.worker.ID))
	if err != nil || !strings.Contains(out, "already holds") {
		t.Fatalf("duplicate Ready QA trigger: %v %s", err, out)
	}
	checkLinked(auto, auto.head, 1)
	t.Log("Draft to Ready same head; actual auto QA without approval; one linked pass: PASS")

	// H2 is a real second local commit. A known eligible PR with failed CI and
	// changes requested is still eligible for independent QA, not for merge.
	aws := auto.worker.Metadata.WorkspacePath
	if err := os.WriteFile(filepath.Join(aws, "qa-fixture.txt"), []byte("synthetic acceptance fixture head two\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(aws, "add", "qa-fixture.txt")
	runGit(aws, "commit", "-m", "second synthetic fixture head")
	h2 := runGit(aws, "rev-parse", "HEAD")
	if h2 == auto.head {
		t.Fatal("second fixture head did not change")
	}
	observe(auto, func(pr *domain.PullRequest) {
		pr.HeadSHA, pr.CI, pr.Review, pr.Mergeability = h2, domain.CIFailing, domain.ReviewChangesRequest, domain.MergeUnstable
	})
	h2run := waitAuto(auto, h2, 2)
	if h2run.ID == arun.ID || h2run.TriggerSource != domain.ReviewTriggerAuto {
		t.Fatalf("new head did not receive its own automatic QA pass: %+v", h2run)
	}
	checkNoApproval(auto, h2)
	res := list(auto)
	stale := false
	for _, run := range res.Runs {
		if run.ID == arun.ID && run.TargetSHA == auto.head && run.Status == domain.ReviewRunFailed && run.FailureReason == "superseded by a newer commit" {
			stale = true
		}
	}
	if !stale {
		t.Fatalf("old QA not marked superseded: %+v", res)
	}
	// Exercise the actual daemon submit route directly. A valid synthetic
	// report for H1 cannot update either H1 or H2 after H2 is observed.
	var scenarios []domain.QAScenario
	if err := json.Unmarshal([]byte(report), &scenarios); err != nil {
		t.Fatal(err)
	}
	var rejected map[string]any
	d.mustCall("POST", "/sessions/"+string(auto.worker.ID)+"/qa/submit", http.StatusConflict,
		map[string]any{"runId": arun.ID, "prUrl": auto.pr, "targetSha": auto.head, "scenarios": scenarios}, &rejected)
	if rejected["code"] != "QA_STALE" {
		t.Fatalf("wrong stale report refusal: %+v", rejected)
	}
	current := checkLinked(auto, h2, 2)
	if current.Verdict != "" {
		t.Fatalf("rejected H1 report changed H2 verdict: %+v", current)
	}
	storedH1, ok, err := st.GetQARun(ctx, arun.ID)
	if err != nil || !ok || storedH1.Status != domain.ReviewRunFailed || storedH1.FailureReason != "superseded by a newer commit" || storedH1.Verdict != "" {
		t.Fatalf("rejected H1 report changed stale result: %+v %v %v", storedH1, ok, err)
	}
	t.Log("actual H2 QA independent of failed CI/changes requested; H1 stale report refused: PASS")
	// Restart only this test daemon (killAllSessions avoids orphaned test provider
	// processes). The completed manual report is durable; the active auto run must
	// either remain linked or reconcile to a failure, never spawn a duplicate.
	d.killAllSessions()
	d.stop()
	d = startDaemon(t, dataDir)
	if res := list(manual); len(res.Runs) != 1 || res.Runs[0].Verdict != domain.QAVerdictPassed {
		t.Fatalf("PASS lost on daemon restart: %+v", res)
	}
	// Historical and current pass identity survive this isolated restart.
	// Reconcile may mark the interrupted H2 session failed, but auto never
	// repeats an existing pass merely because its session ended.
	checkAutoHistory := func() {
		t.Helper()
		res := list(auto)
		seen := map[string]string{}
		for _, run := range res.Runs {
			seen[run.ID] = run.TargetSHA
		}
		if len(res.Runs) != 2 || seen[arun.ID] != auto.head || seen[h2run.ID] != h2 {
			t.Fatalf("auto run identity duplicated or lost on restart: %+v", res)
		}
	}
	checkAutoHistory()
	observe(auto, func(pr *domain.PullRequest) { pr.CI = domain.CIPending })
	checkAutoHistory()
	t.Log("completed PASS persists across restart; H1/H2 auto run identities not duplicated: PASS")
}
