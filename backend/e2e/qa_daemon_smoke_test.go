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
	var cwd, firstHead, firstBranch string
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
			head, _ := exec.Command("git", "-C", cwd, "rev-parse", "HEAD").Output()
			branch, _ := exec.Command("git", "-C", cwd, "branch", "--show-current").Output()
			firstHead, firstBranch = strings.TrimSpace(string(head)), strings.TrimSpace(string(branch))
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
			fmt.Fprintf(f, "%s HEAD=%s branch=%q %s\n", cwd, firstHead, firstBranch, scanner.Bytes())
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
	// only used to inject the unavailable external SCM/review facts.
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
	makeFixture := func(mode string) fixture {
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
		// Wait for the worker's asynchronous branch rename before committing.
		deadline := time.Now().Add(10 * time.Second)
		for worker.BranchNaming && time.Now().Before(deadline) {
			time.Sleep(30 * time.Millisecond)
			worker, ok, err = st.GetSession(ctx, worker.ID)
			if err != nil || !ok {
				t.Fatalf("worker rename: %v", err)
			}
		}
		base := runGit(ws, "rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(ws, "qa-fixture.txt"), []byte("synthetic acceptance fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(ws, "add", "qa-fixture.txt")
		runGit(ws, "commit", "-m", "test fixture only")
		head := runGit(ws, "rev-parse", "HEAD")
		url := "https://github.com/example-invalid/qa-fixture/pull/1"
		if mode == "auto" {
			url = "https://github.com/example-invalid/qa-fixture/pull/2"
		}
		now := time.Now().UTC()
		pr := domain.PullRequest{URL: url, SessionID: worker.ID, Number: 1, Title: "Synthetic local QA test", Description: "Acceptance criterion: verify the synthetic output", HeadSHA: head, BaseSHA: base, SourceBranch: worker.Metadata.Branch, TargetBranch: "main"}
		if err := injectQAObservation(ctx, func() error {
			return st.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve)
		}); err != nil {
			t.Fatal(err)
		}
		rv := domain.Review{ID: "qa-review-" + string(worker.ID), SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now}
		if err := st.UpsertReview(ctx, rv); err != nil {
			t.Fatal(err)
		}
		rr := domain.ReviewRun{ID: "approved-" + string(worker.ID), ReviewID: rv.ID, SessionID: worker.ID, Harness: domain.ReviewerClaudeCode, PRURL: url, TargetSHA: head, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: now}
		if err := st.InsertReviewRun(ctx, rr); err != nil {
			t.Fatal(err)
		}
		return fixture{worker, project, url, base, head}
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
	checkLinked := func(f fixture, expectedHead string) domain.QARun {
		t.Helper()
		res := list(f)
		if len(res.Runs) != 1 || res.Runs[0].TargetSHA != expectedHead || res.Runs[0].QASessionID == "" {
			t.Fatalf("missing single exact run/link: %+v\n%s", res, d.tailLog())
		}
		qa, ok, err := st.GetSession(ctx, res.Runs[0].QASessionID)
		if err != nil || !ok || qa.ID == f.worker.ID || !qa.ReviewOnly || qa.QATargetSHA != expectedHead || qa.AutoReviewEnabled || qa.Metadata.WorkspacePath == "" || qa.Metadata.WorkspacePath == f.worker.Metadata.WorkspacePath {
			t.Fatalf("invalid QA worker record: %+v %v %v", qa, ok, err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			data, _ := os.ReadFile(callsPath)
			if strings.Contains(string(data), qa.Metadata.WorkspacePath) && strings.Contains(string(data), res.Runs[0].ID) && strings.Contains(string(data), expectedHead) {
				var firstCall string
				for _, line := range strings.Split(string(data), "\n") {
					if strings.HasPrefix(line, qa.Metadata.WorkspacePath+" HEAD=") {
						firstCall = line
						break
					}
				}
				for _, want := range []string{"Synthetic implementation fixture", "Synthetic local QA test", "Acceptance criterion: verify the synthetic output", res.Runs[0].ID, expectedHead} {
					if !strings.Contains(firstCall, want) {
						t.Fatalf("QA prompt missing %q in %s", want, firstCall)
					}
				}
				if !strings.HasPrefix(firstCall, qa.Metadata.WorkspacePath+" HEAD="+expectedHead+` branch="" `) {
					t.Fatalf("first ACP session/new was not detached at %s (current HEAD %s)", expectedHead, runGit(qa.Metadata.WorkspacePath, "rev-parse", "HEAD"))
				}
				t.Logf("first ACP session/new detached: %s at %s", qa.ID, expectedHead)
				return res.Runs[0]
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("QA provider never received exact prompt: %s\n%s", qa.ID, d.tailLog())
		return domain.QARun{}
	}
	manual := makeFixture("manual")
	if res := list(manual); len(res.Runs) != 0 || res.Mode != "manual" {
		t.Fatalf("manual fixture unexpectedly started: %+v", res)
	}
	out, err := cli(manual.worker.Metadata.WorkspacePath, "", "qa", "trigger", string(manual.worker.ID))
	if err != nil || !strings.Contains(out, "started QA pass") {
		t.Fatalf("real CLI trigger: %v\n%s\n%s", err, out, d.tailLog())
	}
	mrun := checkLinked(manual, manual.head)
	out, err = cli(manual.worker.Metadata.WorkspacePath, "", "qa", "trigger", string(manual.worker.ID))
	if err != nil || !strings.Contains(out, "already holds") {
		t.Fatalf("duplicate CLI trigger: %v %s", err, out)
	}
	checkLinked(manual, manual.head)
	qa, _, _ := st.GetSession(ctx, mrun.QASessionID)
	ws := qa.Metadata.WorkspacePath
	t.Run("reject nested CLI spawn from QA", func(t *testing.T) {
		t.Setenv("AO_SESSION_ID", string(qa.ID))
		before, err := st.ListAllSessions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cli(ws, "", "spawn", "--name", "must never start", "--project", manual.project, "--harness", "opencode-v2", "--mode", "chat", "--prompt", "must never start")
		if err == nil || !strings.Contains(out, "QA_SESSION_RESTRICTED") {
			t.Fatalf("nested spawn: %v %s", err, out)
		}
		after, err := st.ListAllSessions(ctx)
		if err != nil || len(before) != len(after) {
			t.Fatalf("spawn created a child: %v", err)
		}
	})
	// Exercise the CLI guard from an unrelated checkout. Never prepare the QA checkout for the daemon.
	other := t.TempDir()
	runGit(other, "clone", "--local", ws, ".")
	runGit(other, "checkout", "--detach", manual.base)
	report := `[{"title":"fixture","action":"read qa-fixture.txt","expected":"synthetic acceptance fixture","actual":"synthetic acceptance fixture","evidence":"local file content verified","outcome":"passed"}]`
	args := []string{"qa", "submit", string(manual.worker.ID), "--run", mrun.ID, "--pr", manual.pr, "--sha", manual.head, "--report", "-"}
	out, err = cli(other, report, args...)
	if err == nil || !strings.Contains(out, "submit from the exact commit") {
		t.Fatalf("wrong SHA accepted: %v %s", err, out)
	}
	content, err := os.ReadFile(filepath.Join(ws, "qa-fixture.txt"))
	if err != nil || string(content) != "synthetic acceptance fixture\n" {
		t.Fatalf("actual fixture read %q %v", content, err)
	}
	// The CLI sees the right commit here. Only the daemon can catch this dirty worktree.
	if err := os.WriteFile(filepath.Join(ws, "qa-fixture.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := cli(ws, report, args...); err == nil || !strings.Contains(out, "QA_INVALID") {
		t.Fatalf("accepted modified QA workspace: %v %s", err, out)
	}
	// The offline Codex shell cannot dial AO. Exercise the same production
	// stdio server the harness launches, including the daemon checkout guard.
	submitTool := func(t *testing.T, session domain.SessionID, want string) {
		t.Helper()
		t.Setenv("AO_SESSION_ID", string(session))
		request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"qa_submit","arguments":{"workerId":%q,"runId":%q,"scenarios":%s}}}`, manual.worker.ID, mrun.ID, report)
		response, err := cli(ws, request+"\n", "mcp", "--qa-sha", manual.head)
		if err != nil || !strings.Contains(response, want) {
			t.Fatalf("qa_submit: %v %s", err, response)
		}
	}
	t.Run("offline tool rejects changed worktree", func(t *testing.T) {
		submitTool(t, qa.ID, "QA_INVALID")
	})
	if err := os.WriteFile(filepath.Join(ws, "qa-fixture.txt"), content, 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("offline tool rejects another session", func(t *testing.T) {
		submitTool(t, manual.worker.ID, "not linked")
	})
	t.Run("offline tool submits once for the pinned session", func(t *testing.T) {
		submitTool(t, qa.ID, "recorded passed QA result")
	})
	// A repeat over the operator CLI must return the same recorded result.
	out, err = cli(ws, report, args...)
	if err != nil || !strings.Contains(out, "recorded passed QA result") {
		t.Fatalf("exact SHA submission failed: %v %s", err, out)
	}
	if res := list(manual); len(res.Runs) != 1 || res.Runs[0].Verdict != domain.QAVerdictPassed {
		t.Fatalf("PASS not durable: %+v", res)
	}
	t.Log("manual spawn, exact SHA reject/accept, duplicate pass: PASS")
	auto := makeFixture("auto")
	// Coordinator cadence is one minute; a started launch receives its own
	// ordinary 60-second daemon request budget rather than subtracting the sweep
	// wait. Distinguish no auto trigger, a failed launch, and a stuck launch.
	deadline := time.Now().Add(75 * time.Second)
	var seen string
	for time.Now().Before(deadline) {
		res := list(auto)
		if len(res.Runs) > 0 {
			r := res.Runs[0]
			if seen == "" {
				seen = r.ID
				deadline = r.CreatedAt.Add(60 * time.Second)
				t.Logf("auto coordinator reserved pass %s at %s", r.ID, r.CreatedAt)
			}
			if r.QASessionID != "" || r.Status != domain.ReviewRunRunning {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	arun := checkLinked(auto, auto.head)
	if arun.TriggerSource != domain.ReviewTriggerAuto {
		t.Fatalf("auto trigger source %s", arun.TriggerSource)
	}
	t.Log("auto launch exactly one by real coordinator: PASS")
	// Restart only this test daemon (killAllSessions avoids orphaned test provider
	// processes). The completed manual report is durable; the active auto run must
	// either remain linked or reconcile to a failure, never spawn a duplicate.
	d.killAllSessions()
	d.stop()
	d = startDaemon(t, dataDir)
	if res := list(manual); len(res.Runs) != 1 || res.Runs[0].Verdict != domain.QAVerdictPassed {
		t.Fatalf("PASS lost on daemon restart: %+v", res)
	}
	if res := list(auto); len(res.Runs) != 1 || res.Runs[0].ID != arun.ID {
		t.Fatalf("auto run duplicated on restart: %+v", res)
	}
	t.Log("completed PASS persists across restart; auto run identity not duplicated: PASS")
}
