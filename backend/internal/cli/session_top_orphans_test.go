package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/procmem"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
)

type topOwners struct{}

func (topOwners) ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error) {
	panic("unexpected project filter")
}
func (topOwners) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return []domain.SessionRecord{{ID: "active"}, {ID: "gone", IsTerminated: true}}, nil
}
func (topOwners) ListLiveReviewerHandles(context.Context) ([]domain.ReviewerHandle, error) {
	return []domain.ReviewerHandle{{HandleID: "ptyhost-v1:review-x"}}, nil
}

func TestSessionTopOrphans(t *testing.T) {
	entries := []ptyregistry.Entry{
		{SessionID: "gone", PtyHostPID: 10, LaunchID: "g1", PipePath: "local"},
		{SessionID: "active", PtyHostPID: 20, LaunchID: "g2", PipePath: "local"},
		{SessionID: "review-x", PtyHostPID: 30, LaunchID: "g3", PipePath: "local"},
		{SessionID: "stale", PtyHostPID: 40, LaunchID: "old", PipePath: "local"},
		{SessionID: "unknown", PtyHostPID: 60, LaunchID: "g6", PipePath: "local"},
	}
	table, err := procmem.Parse(`
10 1 1 /AO App/ao pty-host --surface=lazy gone /dir /AO App/ao
11 10 2 /AO App/ao agent-process supervise --session gone --launch g1 -- agent
12 11 4 agent
20 1 1 ao pty-host active /dir ao
21 20 2 ao agent-process supervise --session active --launch g2 -- agent
30 1 1 ao pty-host review-x /dir ao
31 30 2 ao agent-process supervise --session review-x --activity-review r --launch g3 -- agent
40 1 1 ao pty-host stale /dir ao
41 40 2 ao agent-process supervise --session stale --launch other -- agent
50 1 1 ao pty-host foreign /dir ao
51 50 2 ao agent-process supervise --session foreign --launch g5 -- agent
60 1 1 ao pty-host unknown /dir ao
61 60 2 agent
70 1 2 unrelated
`)
	if err != nil {
		t.Fatal(err)
	}
	checkOrphanReport(t, entries, table)
}

func TestSessionTopOrphansWindows(t *testing.T) {
	// Toolhelp supplies an image name only. Even adjacent FILETIME ticks
	// (which round to the same float64) must distinguish reused PIDs.
	const start = 134114400000000000
	entries := []ptyregistry.Entry{
		{SessionID: "gone", PtyHostPID: 10, LaunchID: "g1", PipePath: "local", CreationFiletime: start},
		{SessionID: "active", PtyHostPID: 20, LaunchID: "g2", PipePath: "local", CreationFiletime: start},
		{SessionID: "review-x", PtyHostPID: 30, LaunchID: "g3", PipePath: "local", CreationFiletime: start},
		{SessionID: "reused", PtyHostPID: 40, LaunchID: "g4", PipePath: "local", CreationFiletime: start},
		{SessionID: "legacy", PtyHostPID: 60, LaunchID: "g6", PipePath: "local"},
		{SessionID: "inaccessible", PtyHostPID: 80, LaunchID: "g8", PipePath: "local", CreationFiletime: start},
		{SessionID: "bad-parent", PtyHostPID: 90, LaunchID: "g9", PipePath: "local", CreationFiletime: start},
	}
	rows := []procmem.Process{}
	for _, pid := range []int{10, 20, 30, 40, 50, 60, 80, 90} {
		created := uint64(start)
		if pid == 40 {
			created++
		}
		if pid == 80 {
			created = 0
		}
		rows = append(rows, procmem.Process{PID: pid, PPID: 1, Command: "ao.exe", CreationFiletime: created, RSSBytes: 1024},
			procmem.Process{PID: pid + 1, PPID: pid, Command: "ao.exe", CreationFiletime: start + 2, RSSBytes: 2048})
	}
	rows = append(rows, procmem.Process{PID: 12, PPID: 11, Command: "agent.exe", CreationFiletime: start + 3, RSSBytes: 4096},
		procmem.Process{PID: 70, PPID: 1, Command: "unrelated.exe", CreationFiletime: start, RSSBytes: 8192},
		procmem.Process{PID: 92, PPID: 91, Command: "earlier.exe", CreationFiletime: start + 1, RSSBytes: 8192})
	checkOrphanReport(t, entries, procmem.NewTable(rows...))
}

func checkOrphanReport(t *testing.T, entries []ptyregistry.Entry, table *procmem.Table) {
	t.Helper()
	cfg := setConfigEnv(t)
	ptyregistry.SetRunFilePath(cfg.runFile)
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	data, err := json.Marshal(append(entries, entries[0]))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(cfg.runFile), "windows-pty-hosts.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	reader := usage.NewMemoryReader(usage.MemoryReaderDeps{Store: topOwners{}, Reviewers: topOwners{}, VerifiedTrees: conpty.VerifiedTrees,
		Snapshot: func(context.Context) (*procmem.Table, error) {
			return table, nil
		}})
	router := chi.NewRouter()
	api := chi.NewRouter()
	(&controllers.UsageController{Memory: reader}).Register(api)
	router.Mount("/api/v1", api)
	srv := httptest.NewServer(router)
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	deps := Deps{ProcessAlive: func(int) bool { return true }}
	out, stderr, err := executeCLI(t, deps, "session", "top", "--orphans", "--json")
	if err != nil || strings.Join(strings.Fields(out), "") != `{"data":[{"id":"gone","rootPid":10,"rssBytes":7168}]}` {
		t.Fatalf("%v %s %s", err, stderr, out)
	}
	out, stderr, err = executeCLI(t, deps, "session", "top", "--orphans")
	if err != nil || len(strings.Split(strings.TrimSpace(out), "\n")) != 2 || !strings.Contains(out, "gone") || !strings.Contains(out, "10") || !strings.Contains(out, "7.0 KB") {
		t.Fatalf("%v %s %s", err, stderr, out)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(data) {
		t.Fatalf("registry changed: %v", err)
	}
}

func TestSessionTopRemovedPS(t *testing.T) {
	setConfigEnv(t)
	cmd := NewRootCommand(Deps{})
	if _, _, err := cmd.Find([]string{"ps"}); err == nil {
		t.Fatal("ps still registered")
	}
}

func TestSessionTopOrphansRequiresDaemonSupport(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := sessionTopServer(t, 200, topMemoryBody)
	writeRunFileFor(t, cfg, srv)
	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "session", "top", "--orphans")
	if err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("expected unsupported daemon error, got %v", err)
	}
}
