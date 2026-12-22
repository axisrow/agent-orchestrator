package sessionmanager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/workspace/gitworktree"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// This benchmark isolates the synchronous spawn path from a spawn request up to
// (but excluding) the real agent process: project resolve, seed record, the
// default-branch refresh and fetch, worktree creation, provisioning, and the
// runtime handoff against a fake runtime. It exists to attribute spawn latency
// to stages under one reproducible condition: a remote that accepts the TCP
// connection and then never answers, the stall a spawn hits against an
// unreachable remote before its fetch is killed at the deadline.
//
// The stall listener never speaks HTTP, so every fetch through it hangs until
// the caller's context kills it. Same-conditions before/after runs must use the
// same benchtime and the same machine state; the numbers are local, not CI.

type spawnBenchEnv struct {
	manager *Manager
	store   *fakeStore
	project domain.ProjectRecord
}

func benchGit(b *testing.B, dir string, args ...string) string {
	b.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		b.Fatalf("git -C %s %s: %v\n%s", dir, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// newSpawnBenchEnv builds one repository whose origin accepts connections and
// stalls, plus a manager wired exactly like the cleanup integration test: real
// gitworktree adapter, fake store, fake runtime. No real agent starts.
func newSpawnBenchEnv(b *testing.B) *spawnBenchEnv {
	b.Helper()
	root := b.TempDir()

	// A listener that accepts and never responds: the deterministic stall.
	stall, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("stall listener: %v", err)
	}
	done := make(chan struct{})
	go func() {
		for {
			conn, err := stall.Accept()
			if err != nil {
				return
			}
			// Hold the connection open without ever writing to it.
			_ = conn
		}
	}()
	b.Cleanup(func() {
		close(done)
		stall.Close()
	})

	origin := filepath.Join(root, "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		b.Fatal(err)
	}
	benchGit(b, origin, "init")
	benchGit(b, origin, "config", "user.email", "ao@example.com")
	benchGit(b, origin, "config", "user.name", "AO Bench")
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("bench\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	benchGit(b, origin, "add", ".")
	benchGit(b, origin, "commit", "-m", "initial")
	benchGit(b, origin, "branch", "-M", "main")

	work := filepath.Join(root, "work")
	benchGit(b, root, "clone", origin, work)
	// Repoint origin at the stall. The cached remote-tracking refs and the
	// symbolic origin/HEAD stay, so resolution answers locally and only the
	// fetch reaches the network.
	benchGit(b, work, "remote", "set-url", "origin", fmt.Sprintf("http://127.0.0.1:%d/stall.git", stall.Addr().(*net.TCPAddr).Port))
	if out := benchGit(b, work, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); out == "" {
		// symbolic-ref prints the target; an empty output means no cached HEAD.
		b.Fatalf("fixture clone lacks refs/remotes/origin/HEAD; output %q", out)
	}

	gw, err := gitworktree.New(gitworktree.Options{
		ManagedRoot:  filepath.Join(root, "managed"),
		RepoResolver: gitworktree.StaticRepoResolver{"bench": work},
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		b.Fatal(err)
	}
	st := newFakeStore()
	cfg := testRoleAgents()
	st.projects["bench"] = domain.ProjectRecord{ID: "bench", Path: work, Config: cfg}
	m := New(Deps{
		Runtime:   &fakeRuntime{},
		Agents:    fakeAgents{},
		Workspace: gw,
		Store:     st,
		Messenger: &fakeMessenger{},
		Lifecycle: &fakeLCM{store: st},
		LookPath:  func(string) (string, error) { return "/bin/true", nil },
		DataDir:   filepath.Join(root, "data"),
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return &spawnBenchEnv{
		manager: m,
		store:   st,
		project: st.projects["bench"],
	}
}

func reportSpawnPercentiles(b *testing.B, samples []float64) {
	b.Helper()
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	pick := func(p float64) float64 {
		idx := int(p * float64(len(sorted)-1))
		return sorted[idx]
	}
	b.ReportMetric(pick(0.50), "p50-ms")
	b.ReportMetric(pick(0.95), "p95-ms")
	b.ReportMetric(sorted[len(sorted)-1], "max-ms")
}

// BenchmarkSpawnPathToReady measures one full synchronous spawn request with a
// stalled origin, the steady state the daemon telemetry showed: back-to-back
// spawns against a remote that never answers.
func BenchmarkSpawnPathToReady(b *testing.B) {
	env := newSpawnBenchEnv(b)
	benchCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	samples := make([]float64, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		started := time.Now()
		rec, _, _, err := env.manager.Spawn(benchCtx, ports.SpawnConfig{
			ProjectID: "bench",
			Kind:      domain.KindWorker,
			Prompt:    "bench spawn",
		})
		samples = append(samples, float64(time.Since(started).Milliseconds()))
		if err != nil {
			b.Fatalf("spawn %d: %v", i, err)
		}
		if rec.ID == "" {
			b.Fatalf("spawn %d produced no record", i)
		}
	}
	b.StopTimer()
	reportSpawnPercentiles(b, samples)
}
