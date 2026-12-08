package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

// serveProbeServer serves the /healthz and /readyz payloads inspectDaemon
// reads, reporting pid as this test process (alive) and the given data dir.
// bootPollsAfter flips /readyz to "ready" after that many booting responses,
// so a test can walk the daemon from booting to ready deterministically.
func serveProbeServer(t *testing.T, workingDirectory string, bootPollsBeforeReady int32) *httptest.Server {
	t.Helper()
	var readyzCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = fmt.Fprintf(w, `{"status":"ok","service":"agent-orchestrator-daemon","pid":%d,"workingDirectory":%q}`, os.Getpid(), workingDirectory)
		case "/readyz":
			calls := atomic.AddInt32(&readyzCalls, 1)
			status := "ready"
			if calls <= bootPollsBeforeReady {
				status = "booting"
			}
			_, _ = fmt.Fprintf(w, `{"status":%q,"service":"agent-orchestrator-daemon","pid":%d}`, status, os.Getpid())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveCommandDeps(t *testing.T) (Deps, *[]processStartConfig) {
	t.Helper()
	started := &[]processStartConfig{}
	deps := Deps{
		Executable: func() (string, error) { return "/tmp/ao-under-test", nil },
		StartProcess: func(cfg processStartConfig) error {
			*started = append(*started, cfg)
			return nil
		},
	}.withDefaults()
	return deps, started
}

// TestServeReusesReadyDaemon: the first-class headless path must hand back the
// daemon that already serves this data dir instead of starting a second one
// (issue #411): a second daemon on the same data dir would block on its lock.
func TestServeReusesReadyDaemon(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := serveProbeServer(t, cfg.dataDir, 0)
	writeRunFileFor(t, cfg, srv)

	deps, started := serveCommandDeps(t)
	out, _, err := executeCLI(t, deps, "serve", "--json")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(*started) != 0 {
		t.Fatalf("serve started %d daemons behind a ready one", len(*started))
	}
	var res serveResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	if !res.Reused || res.Status != "ready" || res.PID != os.Getpid() || res.Port != serverPort(t, srv.URL) {
		t.Fatalf("reused result = %+v", res)
	}
	if res.RunFile != cfg.runFile || res.DataDir != cfg.dataDir {
		t.Fatalf("result paths = %+v, want run file %s data dir %s", res, cfg.runFile, cfg.dataDir)
	}
	if !strings.Contains(res.URL, fmt.Sprintf(":%d", serverPort(t, srv.URL))) {
		t.Fatalf("result URL %q does not point at the daemon port", res.URL)
	}
}

// TestServeStartsDetachedDaemon: with nothing serving, serve starts `daemon`
// detached, sends its output to the data dir's daemon.log, and reports the
// daemon that came up.
func TestServeStartsDetachedDaemon(t *testing.T) {
	cfg := setConfigEnv(t)
	ready := serveProbeServer(t, cfg.dataDir, 0)

	deps, started := serveCommandDeps(t)
	deps.StartProcess = func(pc processStartConfig) error {
		*started = append(*started, pc)
		// The child writes its handshake once up; point it at the ready probe.
		return runfile.Write(cfg.runFile, runfile.Info{PID: os.Getpid(), Port: serverPort(t, ready.URL), StartedAt: time.Unix(100, 0).UTC()})
	}

	out, _, err := executeCLI(t, deps, "serve", "--json")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(*started) != 1 {
		t.Fatalf("StartProcess calls = %d, want 1", len(*started))
	}
	if got := (*started)[0].Args; len(got) != 1 || got[0] != "daemon" {
		t.Fatalf("child args = %v, want [daemon]", got)
	}
	var res serveResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	if res.Reused {
		t.Fatalf("fresh start reported as reused: %+v", res)
	}
	if res.Port != serverPort(t, ready.URL) || res.PID != os.Getpid() {
		t.Fatalf("started result = %+v", res)
	}
}

// TestServeRefusesDaemonThatTurnsUnhealthyWhileBooting: a daemon that goes
// sick during the booting wait must be refused, not reported as reused ready
// (review of #418).
func TestServeRefusesDaemonThatTurnsUnhealthyWhileBooting(t *testing.T) {
	cfg := setConfigEnv(t)
	var healthzCalls, readyzCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			if atomic.AddInt32(&healthzCalls, 1) > 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"ok","service":"agent-orchestrator-daemon","pid":%d,"workingDirectory":%q}`, os.Getpid(), cfg.dataDir)
		case "/readyz":
			status := "booting"
			if atomic.AddInt32(&readyzCalls, 1) > 1 {
				status = "ready"
			}
			_, _ = fmt.Fprintf(w, `{"status":%q,"service":"agent-orchestrator-daemon","pid":%d}`, status, os.Getpid())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	deps, started := serveCommandDeps(t)
	_, _, err := executeCLI(t, deps, "serve")
	if err == nil || !strings.Contains(err.Error(), "not healthy") {
		t.Fatalf("err = %v, want not-healthy refusal after the booting wait", err)
	}
	if len(*started) != 0 {
		t.Fatalf("serve started a daemon despite a live one")
	}
}

// TestServeRefusesForeignDataDir: a ready daemon serving another data dir must
// not be reported as reusable — every later command would hit the wrong daemon.
func TestServeRefusesForeignDataDir(t *testing.T) {
	cfg := setConfigEnv(t)
	other := t.TempDir() // an existing distinct directory for os.SameFile
	srv := serveProbeServer(t, other, 0)
	writeRunFileFor(t, cfg, srv)

	deps, started := serveCommandDeps(t)
	_, errOut, err := executeCLI(t, deps, "serve", "--json")
	if err == nil {
		t.Fatal("serve reused a foreign-data-dir daemon")
	}
	if len(*started) != 0 {
		t.Fatalf("serve started a daemon despite a live one: %v", *started)
	}
	if !strings.Contains(err.Error(), "serves data dir") || !strings.Contains(err.Error(), cfg.dataDir) {
		t.Fatalf("error %q does not name the foreign data dir", err)
	}
	if strings.Contains(errOut, "Orchestrator daemon") {
		t.Fatalf("stderr claimed success: %s", errOut)
	}
}

// TestServeUnhealthy: a live but unwell daemon is refused with a stop hint, so
// serve never reports a broken daemon as ready.
func TestServeUnhealthy(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	deps, _ := serveCommandDeps(t)
	_, _, err := executeCLI(t, deps, "serve")
	if err == nil || !strings.Contains(err.Error(), "not healthy") {
		t.Fatalf("err = %v, want not-healthy refusal", err)
	}
}

// TestServeWaitsForBootingDaemon: a live daemon still booting is waited out,
// not raced with a second daemon.
func TestServeWaitsForBootingDaemon(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := serveProbeServer(t, cfg.dataDir, 1) // first readyz says booting, then ready
	writeRunFileFor(t, cfg, srv)

	deps, started := serveCommandDeps(t)
	out, _, err := executeCLI(t, deps, "serve", "--json")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(*started) != 0 {
		t.Fatalf("serve started a daemon while one was booting")
	}
	var res serveResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	if !res.Reused {
		t.Fatalf("booting daemon became ready but was not reported reused: %+v", res)
	}
}

// TestServeForegroundRunsDaemonInProcess: --foreground delegates to the daemon
// runner and its exit code, which is the contract a service manager relies on.
func TestServeForegroundRunsDaemonInProcess(t *testing.T) {
	cfg := setConfigEnv(t) // config env must be set even though Run is faked
	_ = cfg

	original := serveForegroundDaemon
	t.Cleanup(func() { serveForegroundDaemon = original })

	serveForegroundDaemon = func() error { return nil }
	deps, started := serveCommandDeps(t)
	if _, _, err := executeCLI(t, deps, "serve", "--foreground"); err != nil {
		t.Fatalf("clean stop: %v", err)
	}
	if len(*started) != 0 {
		t.Fatal("foreground serve must run the daemon in-process, not detached")
	}

	serveForegroundDaemon = func() error { return context.DeadlineExceeded }
	deps, _ = serveCommandDeps(t)
	if _, _, err := executeCLI(t, deps, "serve", "--foreground"); err == nil {
		t.Fatal("foreground serve swallowed the daemon runner's error; a service manager would never restart on crash")
	}
}

// TestServeTimeoutWhenNothingComesUp: a started daemon that never becomes
// ready fails the command instead of hanging forever.
func TestServeTimeoutWhenNothingComesUp(t *testing.T) {
	cfg := setConfigEnv(t) // no run file, no probe server
	_ = cfg

	deps, started := serveCommandDeps(t)
	_, _, err := executeCLI(t, deps, "serve", "--timeout", "1ms")
	if err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("err = %v, want readiness timeout", err)
	}
	if len(*started) != 1 {
		t.Fatalf("StartProcess calls = %d, want 1", len(*started))
	}
}

// TestServeWarnsIgnoredPort: an explicit --port that an already-serving daemon
// overrode is called out, so the user does not hunt for a daemon on 9999.
func TestServeWarnsIgnoredPort(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := serveProbeServer(t, cfg.dataDir, 0)
	writeRunFileFor(t, cfg, srv)

	deps, _ := serveCommandDeps(t)
	_, errOut, err := executeCLI(t, deps, "serve", "--port", "9999")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(errOut, "already serving on port") || !strings.Contains(errOut, "--port 9999 was ignored") {
		t.Fatalf("stderr = %q, want ignored-port warning", errOut)
	}
}

// TestServePortFlagOutOfRange: misuse exits as a usage error, not a mystery.
func TestServePortFlagOutOfRange(t *testing.T) {
	deps, _ := serveCommandDeps(t)
	if _, _, err := executeCLI(t, deps, "serve", "--port", "0"); err == nil {
		t.Fatal("--port 0 must be rejected: it reads as use-AO_PORT in every other position")
	}
}
