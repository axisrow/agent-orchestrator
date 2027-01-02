package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeMacLaunchd struct {
	spec           macServiceSpec
	loaded         bool
	pid            int
	state          string
	loadedOverride string
	kickstartErr   bool
	path           string
	bootstrapErr   bool
	loadOnError    bool
	queryErr       bool
	bootoutErr     bool
	calls          []string
}

func (f *fakeMacLaunchd) command(_ context.Context, name string, args ...string) ([]byte, error) {
	if name != "launchctl" {
		return nil, fmt.Errorf("unexpected command %s", name)
	}
	f.calls = append(f.calls, strings.Join(args, " "))
	switch args[0] {
	case "print":
		if f.queryErr {
			return nil, errors.New("query unavailable")
		}
		if !f.loaded {
			return []byte("Could not find service"), errors.New("exit status 113")
		}
		p := f.path
		if p == "" {
			p = f.spec.status.File
		}
		out := fmt.Sprintf("path = %s\n", p)
		state := f.state
		if state == "" {
			state = "not running"
			if f.pid > 1 {
				state = "running"
			}
		}
		out += "state = " + state + "\n"
		if f.pid > 1 {
			out += fmt.Sprintf("pid = %d\n", f.pid)
		}
		if f.loadedOverride != "" {
			out += f.loadedOverride
		} else {
			out += "program = " + f.spec.args[0] + "\narguments = {\n" + strings.Join(f.spec.args, "\n") + "\n}\nenvironment = {\n"
			keys := make([]string, 0, len(f.spec.env))
			for k := range f.spec.env {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				out += k + " => " + f.spec.env[k] + "\n"
			}
			out += "}\n"
		}
		return []byte(out), nil
	case "bootstrap":
		if len(args) != 3 || args[1] != macServiceDomain() || args[2] != f.spec.status.File {
			return nil, errors.New("wrong bootstrap target")
		}
		if f.bootstrapErr {
			f.loaded = f.loadOnError
			return nil, errors.New("bootstrap failed")
		}
		f.loaded = true
		return nil, nil
	case "kickstart":
		if len(args) != 2 || args[1] != macServiceTarget(f.spec) || !f.loaded || f.pid > 1 {
			return nil, errors.New("unsafe kickstart")
		}
		if f.kickstartErr {
			return nil, errors.New("kickstart failed")
		}
		return nil, nil
	case "bootout":
		if len(args) != 2 || args[1] != macServiceTarget(f.spec) {
			return nil, errors.New("wrong bootout target")
		}
		if f.bootoutErr {
			return nil, errors.New("bootout failed")
		}
		f.loaded = false
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected launchctl operation %v", args)
	}
}

func macServiceFixture(t *testing.T) (*commandContext, *fakeMacLaunchd, testConfig) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix temp paths")
	}
	cfg := setConfigEnv(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("AO_OWNER", "")
	t.Setenv("AO_FAKE_SECRET", "must-not-be-carried")
	deps, _ := serveCommandDeps(t)
	now := time.Now()
	deps.Now = func() time.Time { return now }
	deps.Sleep = func(d time.Duration) { now = now.Add(d) }
	f := &fakeMacLaunchd{}
	deps.CommandOutput = f.command
	c := &commandContext{deps: deps}
	spec, err := c.macServiceSpec(0)
	if err != nil {
		t.Fatal(err)
	}
	f.spec = spec
	return c, f, cfg
}

func TestMacServicePlistAndIdentity(t *testing.T) {
	c, f, cfg := macServiceFixture(t)
	spec := f.spec
	if !strings.HasPrefix(spec.status.Name, "dev.agent-orchestrator.serve-") || spec.status.Daemon.DataDir != canonicalPath(cfg.dataDir) || spec.status.Daemon.RunFile != canonicalPath(cfg.runFile) {
		t.Fatalf("bad spec %+v", spec)
	}
	content := renderMacServicePlist(spec)
	for _, s := range []string{"<string>/tmp/ao-under-test</string>", "<string>serve</string>", "<string>--foreground</string>", "<key>RunAtLoad</key>", "<key>SuccessfulExit</key>", "<key>ThrottleInterval</key>", "<integer>10</integer>", "<key>AbandonProcessGroup</key>", "<key>AO_DATA_DIR</key>", "<key>AO_RUN_FILE</key>"} {
		if !bytes.Contains(content, []byte(s)) {
			t.Fatalf("missing %s", s)
		}
	}
	if bytes.Contains(content, []byte("AO_FAKE_SECRET")) || bytes.Contains(content, []byte("AO_OWNER")) || !ownedMacServicePlist(content, spec.status.Name) || ownedMacServicePlist(content, "other") {
		t.Fatal("invalid ownership or carried env")
	}
	t.Setenv("AO_DATA_DIR", filepath.Join(spec.env["HOME"], ".ao", "data"))
	t.Setenv("AO_RUN_FILE", filepath.Join(spec.env["HOME"], ".ao", "running.json"))
	def, err := c.macServiceSpec(0)
	if err != nil || def.status.Name != "dev.agent-orchestrator.serve" {
		t.Fatalf("default label %s %v", def.status.Name, err)
	}
}

func TestMacServiceInstallUninstallOwnedOnly(t *testing.T) {
	c, f, _ := macServiceFixture(t)
	opts := macServiceOptions{noWait: true, timeout: time.Second}
	st, err := c.installMacService(t.Context(), opts)
	if err != nil || !st.Installed || !st.Loaded {
		t.Fatalf("install %+v %v", st, err)
	}
	info, err := os.Stat(f.spec.status.File)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v %v", info, err)
	}
	// An already-running exact job must not be restarted.
	f.pid = os.Getpid() + 100
	first := len(f.calls)
	if _, err = c.installMacService(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.calls[first:] {
		if strings.HasPrefix(call, "bootstrap") || strings.HasPrefix(call, "bootout") || strings.HasPrefix(call, "kickstart") {
			t.Fatalf("repeat tried to mutate: %s", call)
		}
	}
	f.pid = 0
	st, err = c.uninstallMacService(t.Context(), opts)
	if err != nil || st.Installed || st.Loaded {
		t.Fatalf("uninstall %+v %v", st, err)
	}
	if _, err = os.Lstat(f.spec.status.File); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned definition retained: %v", err)
	}
	if _, err = os.Stat(filepath.Dir(f.spec.status.Daemon.RunFile)); err != nil {
		t.Fatal("state directory removed")
	}
}

func TestMacServiceForeignAndUnknownRefuse(t *testing.T) {
	for _, name := range []string{"foreign-file", "symlink", "foreign-loaded", "foreign-loaded-with-owned-file", "query-unknown", "changed-config"} {
		t.Run(name, func(t *testing.T) {
			c, f, _ := macServiceFixture(t)
			path := f.spec.status.File
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			original := []byte("foreign")
			switch name {
			case "foreign-file":
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), path); err != nil {
					t.Fatal(err)
				}
			case "foreign-loaded":
				f.loaded = true
				f.path = filepath.Join(t.TempDir(), "foreign.plist")
			case "foreign-loaded-with-owned-file":
				f.loaded = true
				f.path = filepath.Join(t.TempDir(), "foreign.plist")
				original = renderMacServicePlist(f.spec)
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			case "query-unknown":
				f.queryErr = true
			case "changed-config":
				other := f.spec
				other.args = append([]string(nil), other.args...)
				other.args[0] = "/different/ao"
				original = renderMacServicePlist(other)
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			opts := macServiceOptions{noWait: true, timeout: time.Second}
			if _, err := c.installMacService(t.Context(), opts); err == nil {
				t.Fatal("unsafe install succeeded")
			}
			if name != "changed-config" {
				if _, err := c.uninstallMacService(t.Context(), opts); err == nil {
					t.Fatal("unsafe uninstall succeeded")
				}
			}
			for _, call := range f.calls {
				if strings.HasPrefix(call, "bootstrap") || strings.HasPrefix(call, "bootout") || strings.HasPrefix(call, "kickstart") {
					t.Fatalf("mutated foreign/unknown service: %v", f.calls)
				}
			}
			if name == "foreign-file" || name == "foreign-loaded-with-owned-file" || name == "changed-config" {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, original) {
					t.Fatal("definition overwritten")
				}
			}
			if name == "symlink" {
				info, err := os.Lstat(path)
				if err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatal("foreign symlink changed")
				}
			}
		})
	}
}

func TestMacServiceBootstrapFailurePreservesUncertainty(t *testing.T) {
	for _, loaded := range []bool{false, true} {
		t.Run(fmt.Sprint(loaded), func(t *testing.T) {
			c, f, _ := macServiceFixture(t)
			f.bootstrapErr = true
			f.loadOnError = loaded
			if _, err := c.installMacService(t.Context(), macServiceOptions{noWait: true, timeout: time.Second}); err == nil {
				t.Fatal("bootstrap failure swallowed")
			}
			_, err := os.Stat(f.spec.status.File)
			if loaded && err != nil {
				t.Fatal("possibly loaded service lost its definition")
			}
			if !loaded && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("proved unloaded new file not rolled back")
			}
		})
	}
}

func TestMacServiceUninstallRefusesActiveWorkerStop(t *testing.T) {
	c, f, cfg := macServiceFixture(t)
	shutdownCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			fmt.Fprintf(w, "{\"status\":\"ok\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d,\"workingDirectory\":%q}", os.Getpid(), cfg.dataDir)
		case "/readyz":
			fmt.Fprintf(w, "{\"status\":\"ready\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d}", os.Getpid())
		case "/shutdown":
			shutdownCalls++
			if r.URL.Query().Get("checkActiveWorkers") != "true" {
				t.Error("active worker guard missing")
			}
			w.WriteHeader(http.StatusConflict)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("AO_PORT", fmt.Sprint(serverPort(t, srv.URL)))
	writeRunFileFor(t, cfg, srv)
	spec, err := c.macServiceSpec(0)
	if err != nil {
		t.Fatal(err)
	}
	f.spec = spec
	f.loaded = true
	f.pid = os.Getpid()
	if err := createMacServiceFile(spec.status.File, renderMacServicePlist(spec)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.uninstallMacService(t.Context(), macServiceOptions{timeout: time.Second}); err == nil {
		t.Fatal("active worker stop bypassed")
	}
	if shutdownCalls != 1 || !f.loaded {
		t.Fatalf("shutdown=%d loaded=%v", shutdownCalls, f.loaded)
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "bootout") {
			t.Fatal("bootout after refused guarded stop")
		}
	}
	if _, err := os.Stat(spec.status.File); err != nil {
		t.Fatal("definition discarded")
	}
}

func TestMacServiceWaitsForVerifiedAdoption(t *testing.T) {
	c, f, cfg := macServiceFixture(t)
	srv := serveProbeServer(t, cfg.dataDir, 0)
	t.Setenv("AO_PORT", fmt.Sprint(serverPort(t, srv.URL)))
	writeRunFileFor(t, cfg, srv)
	spec, err := c.macServiceSpec(0)
	if err != nil {
		t.Fatal(err)
	}
	f.spec = spec
	f.pid = os.Getpid() + 100
	oldCommand := f.command
	c.deps.CommandOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := oldCommand(ctx, name, args...)
		if err == nil && args[0] == "bootstrap" {
			cleanup, err := createServeWatchMarker(cfg.runFile, f.pid)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
		}
		return out, err
	}
	st, err := c.installMacService(t.Context(), macServiceOptions{timeout: time.Second})
	if err != nil || !st.Loaded || st.Daemon.PID != os.Getpid() || st.Daemon.State != stateReady {
		t.Fatalf("adoption %+v %v", st, err)
	}
	// Uninstall this watcher, not the independently existing daemon.
	if _, err = c.uninstallMacService(t.Context(), macServiceOptions{timeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	if ds, err := c.inspectDaemon(t.Context()); err != nil || ds.State != stateReady || ds.PID != os.Getpid() {
		t.Fatalf("foreign daemon changed %+v %v", ds, err)
	}
}

func TestMacServiceReadinessAndBootoutUncertainty(t *testing.T) {
	c, f, _ := macServiceFixture(t)
	opts := macServiceOptions{timeout: time.Second}
	if _, err := c.installMacService(t.Context(), opts); err == nil {
		t.Fatal("unready service reported ready")
	}
	if !f.loaded {
		t.Fatal("test setup did not load service")
	}
	if _, err := os.Stat(f.spec.status.File); err != nil {
		t.Fatal("unready service lost its definition")
	}
	f.bootoutErr = true
	if _, err := c.uninstallMacService(t.Context(), opts); err == nil {
		t.Fatal("bootout failure swallowed")
	}
	if _, err := os.Stat(f.spec.status.File); err != nil {
		t.Fatal("uncertain removal lost definition")
	}
	f.bootoutErr = false
	if _, err := c.uninstallMacService(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
}

func TestMacServiceRefusesForeignDaemonBeforeInstall(t *testing.T) {
	c, f, cfg := macServiceFixture(t)
	srv := serveProbeServer(t, t.TempDir(), 0)
	t.Setenv("AO_PORT", fmt.Sprint(serverPort(t, srv.URL)))
	writeRunFileFor(t, cfg, srv)
	spec, err := c.macServiceSpec(0)
	if err != nil {
		t.Fatal(err)
	}
	f.spec = spec
	if _, err = c.installMacService(t.Context(), macServiceOptions{noWait: true, timeout: time.Second}); err == nil {
		t.Fatal("adopted foreign data dir")
	}
	if _, err = os.Stat(spec.status.File); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("foreign daemon caused a service definition")
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "bootstrap") {
			t.Fatal("foreign daemon caused bootstrap")
		}
	}
}

func TestMacServiceInstallRestartsOnlyVerifiedInactiveJob(t *testing.T) {
	for _, tc := range []struct {
		name, state                       string
		pid                               int
		kickErr, drift, wantKick, wantErr bool
	}{
		{name: "clean-stop", wantKick: true},
		{name: "already-running", pid: 1234},
		{name: "unknown-state", state: "waiting", wantErr: true},
		{name: "unknown-pid", state: "running", wantErr: true},
		{name: "kickstart-error", kickErr: true, wantKick: true, wantErr: true},
		{name: "definition-changed-before-kickstart", drift: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f, _ := macServiceFixture(t)
			original := renderMacServicePlist(f.spec)
			if err := createMacServiceFile(f.spec.status.File, original); err != nil {
				t.Fatal(err)
			}
			f.loaded, f.pid, f.state, f.kickstartErr = true, tc.pid, tc.state, tc.kickErr
			if tc.drift {
				old := f.command
				c.deps.CommandOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					out, err := old(ctx, name, args...)
					if len(f.calls) == 1 {
						if e := os.WriteFile(f.spec.status.File, []byte("foreign mutation"), 0600); e != nil {
							t.Fatal(e)
						}
					}
					return out, err
				}
			}
			st, err := c.installMacService(t.Context(), macServiceOptions{noWait: true, timeout: time.Second})
			if (err != nil) != tc.wantErr {
				t.Fatalf("status=%+v err=%v, calls=%v", st, err, f.calls)
			}
			kicks := 0
			for _, call := range f.calls {
				if strings.HasPrefix(call, "kickstart ") {
					kicks++
					if call != "kickstart "+macServiceTarget(f.spec) {
						t.Fatal(call)
					}
				}
				if strings.HasPrefix(call, "bootstrap ") || strings.HasPrefix(call, "bootout ") {
					t.Fatalf("unexpected mutation %s", call)
				}
			}
			if (kicks == 1) != tc.wantKick || kicks > 1 {
				t.Fatalf("kicks=%d calls=%v", kicks, f.calls)
			}
			want := original
			if tc.drift {
				want = []byte("foreign mutation")
			}
			got, err := os.ReadFile(f.spec.status.File)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("definition lost or modified: %v", err)
			}
		})
	}
}

func TestMacServiceLoadedIdentityAndUninstallRefusal(t *testing.T) {
	for _, name := range []string{"foreign-program", "foreign-argv", "foreign-env", "missing-identity", "unknown-pid-zero", "watcher-unproved"} {
		t.Run(name, func(t *testing.T) {
			c, f, cfg := macServiceFixture(t)
			f.loaded = true
			if name == "watcher-unproved" {
				srv := serveProbeServer(t, cfg.dataDir, 0)
				t.Setenv("AO_PORT", fmt.Sprint(serverPort(t, srv.URL)))
				writeRunFileFor(t, cfg, srv)
				spec, err := c.macServiceSpec(0)
				if err != nil {
					t.Fatal(err)
				}
				f.spec = spec
				f.pid = os.Getpid() + 100
			}
			original := renderMacServicePlist(f.spec)
			if err := createMacServiceFile(f.spec.status.File, original); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "foreign-program":
				f.loadedOverride = "program = /foreign/ao\n"
			case "foreign-argv":
				f.loadedOverride = "program = " + f.spec.args[0] + "\narguments = {\n/foreign/ao\n}\n"
			case "foreign-env":
				f.loadedOverride = "program = " + f.spec.args[0] + "\narguments = {\n" + strings.Join(f.spec.args, "\n") + "\n}\nenvironment = {\nAO_DATA_DIR => /foreign\n}\n"
			case "missing-identity":
				f.loadedOverride = "other = unknown\n"
			case "unknown-pid-zero":
				f.state = "waiting"
			}
			opts := macServiceOptions{noWait: true, timeout: time.Second}
			if name != "watcher-unproved" {
				if _, err := c.installMacService(t.Context(), opts); err == nil {
					t.Fatal("unproved install succeeded")
				}
			}
			if _, err := c.uninstallMacService(t.Context(), opts); err == nil {
				t.Fatal("unproved uninstall succeeded")
			}
			for _, call := range f.calls {
				if strings.HasPrefix(call, "bootstrap ") || strings.HasPrefix(call, "kickstart ") || strings.HasPrefix(call, "bootout ") {
					t.Fatalf("unproved mutation %s", call)
				}
			}
			got, err := os.ReadFile(f.spec.status.File)
			if err != nil || !bytes.Equal(got, original) {
				t.Fatalf("owned definition changed %v", err)
			}
		})
	}
}

func TestMacServiceUninstallRefusesRunfileReplacement(t *testing.T) {
	c, f, cfg := macServiceFixture(t)
	shutdownCalls := 0
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/shutdown" {
			shutdownCalls++
		}
		fmt.Fprintf(w, "{\"status\":\"ok\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d,\"workingDirectory\":%q}", os.Getpid(), cfg.dataDir)
	}))
	defer replacement.Close()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			fmt.Fprintf(w, "{\"status\":\"ok\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d,\"workingDirectory\":%q}", os.Getpid(), cfg.dataDir)
		case "/readyz":
			writeRunFileFor(t, cfg, replacement)
			fmt.Fprintf(w, "{\"status\":\"ready\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d}", os.Getpid())
		case "/shutdown":
			shutdownCalls++
		}
	}))
	defer old.Close()
	t.Setenv("AO_PORT", fmt.Sprint(serverPort(t, old.URL)))
	writeRunFileFor(t, cfg, old)
	spec, err := c.macServiceSpec(0)
	if err != nil {
		t.Fatal(err)
	}
	f.spec, f.loaded, f.pid = spec, true, os.Getpid()
	if err = createMacServiceFile(spec.status.File, renderMacServicePlist(spec)); err != nil {
		t.Fatal(err)
	}
	if _, err = c.uninstallMacService(t.Context(), macServiceOptions{timeout: time.Second}); err == nil {
		t.Fatal("replacement uninstall succeeded")
	}
	if shutdownCalls != 0 {
		t.Fatalf("shutdown requests=%d", shutdownCalls)
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "bootout ") {
			t.Fatalf("bootout after replacement %s", call)
		}
	}
	if _, err = os.Stat(spec.status.File); err != nil {
		t.Fatal("definition lost")
	}
}

func TestMacServiceUninstallRefusesReappearedDirectDaemon(t *testing.T) {
	for _, name := range []string{"same-pid", "new-pid", "unknown", "inactive", "unloaded"} {
		t.Run(name, func(t *testing.T) {
			c, f, cfg := macServiceFixture(t)
			var stopped atomic.Bool
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/healthz":
					fmt.Fprintf(w, "{\"status\":\"ok\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d,\"workingDirectory\":%q}", os.Getpid(), cfg.dataDir)
				case "/readyz":
					fmt.Fprintf(w, "{\"status\":\"ready\",\"service\":\"agent-orchestrator-daemon\",\"pid\":%d}", os.Getpid())
				case "/shutdown":
					if r.URL.Query().Get("checkActiveWorkers") != "true" {
						t.Error("active worker guard missing")
					}
					requests.Add(1)
					if err := os.Remove(cfg.runFile); err != nil {
						t.Error(err)
					}
					stopped.Store(true)
				}
			}))
			defer srv.Close()
			t.Setenv("AO_PORT", fmt.Sprint(serverPort(t, srv.URL)))
			writeRunFileFor(t, cfg, srv)
			spec, err := c.macServiceSpec(0)
			if err != nil {
				t.Fatal(err)
			}
			f.spec, f.loaded, f.pid = spec, true, os.Getpid()
			if err = createMacServiceFile(spec.status.File, renderMacServicePlist(spec)); err != nil {
				t.Fatal(err)
			}
			c.deps.ProcessAlive = func(pid int) bool { return pid == os.Getpid() && !stopped.Load() }
			old := f.command
			c.deps.CommandOutput = func(ctx context.Context, n string, args ...string) ([]byte, error) {
				if stopped.Load() && f.loaded && args[0] == "print" {
					switch name {
					case "same-pid":
						f.pid = os.Getpid()
					case "new-pid":
						f.pid = os.Getpid() + 100
					case "unknown":
						f.pid = 0
						f.state = "waiting"
					case "inactive":
						f.pid = 0
					case "unloaded":
						f.loaded = false
					}
				}
				return old(ctx, n, args...)
			}
			_, err = c.uninstallMacService(t.Context(), macServiceOptions{timeout: time.Second})
			success := name == "inactive" || name == "unloaded"
			if (err == nil) != success {
				t.Fatalf("uninstall success=%v err=%v", success, err)
			}
			if requests.Load() != 1 {
				t.Fatalf("shutdown count=%d", requests.Load())
			}
			bootouts := 0
			for _, call := range f.calls {
				if strings.HasPrefix(call, "bootout ") {
					bootouts++
				}
			}
			want := 0
			if name == "inactive" {
				want = 1
			}
			if bootouts != want {
				t.Fatalf("bootouts=%d want=%d", bootouts, want)
			}
			_, err = os.Stat(spec.status.File)
			if success && !errors.Is(err, os.ErrNotExist) || !success && err != nil {
				t.Fatalf("definition loss or retention mismatch: %v", err)
			}
		})
	}
}

func TestMacServicePlistRejectsUntrustedXML(t *testing.T) {
	_, f, _ := macServiceFixture(t)
	valid := renderMacServicePlist(f.spec)
	if !ownedMacServicePlist(valid, f.spec.status.Name) {
		t.Fatal("generated plist rejected")
	}
	extra := func(v string) []byte {
		return bytes.Replace(valid, []byte("</dict>\n</plist>"), []byte("<key>Unexpected</key>"+v+"\n</dict>\n</plist>"), 1)
	}
	directive := bytes.Replace(valid, []byte(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`), []byte(`<!DOCTYPE plist [<!ENTITY injected "malicious">]>`), 1)
	tests := map[string][]byte{
		"deep":                   extra(strings.Repeat("<array>", 12) + "<string>x</string>" + strings.Repeat("</array>", 12)),
		"excess-tokens":          extra("<array>" + strings.Repeat("<string>x</string>", 300) + "</array>"),
		"custom-directive":       directive,
		"custom-entity":          extra("<string>&injected;</string>"),
		"processing-instruction": bytes.Replace(valid, []byte("<plist version="), []byte("<?unexpected do-not-process?><plist version="), 1),
		"foreign-namespace":      bytes.Replace(valid, []byte("<plist version="), []byte(`<plist xmlns="urn:foreign" version=`), 1),
		"trailing-root":          append(append([]byte(nil), valid...), []byte("<plist version=\"1.0\"/>")...),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if ownedMacServicePlist(input, f.spec.status.Name) {
				t.Fatal("untrusted XML accepted")
			}
		})
	}
	spec := f.spec
	spec.env["PATH"] = "/safe & <escaped> /bin"
	if !ownedMacServicePlist(renderMacServicePlist(spec), spec.status.Name) {
		t.Fatal("valid escaped content rejected")
	}
}

func TestMacServicePlistCanonicalEscapesAndIdentity(t *testing.T) {
	_, f, _ := macServiceFixture(t)
	spec := f.spec
	spec.env["PATH"] = "/qa &lt; &amp; <safe> \"quoted\" 'apostrophe'\t\n\r /bin"
	spec.args = append([]string(nil), spec.args...)
	spec.args[0] = "/qa &lt; \"quoted\"/ao"
	content := renderMacServicePlist(spec)
	restored, err := installedMacServiceSpec(spec, content)
	if err != nil || !slices.Equal(restored.args, spec.args) || restored.env["PATH"] != spec.env["PATH"] {
		t.Fatalf("escaped value changed: %v", err)
	}
	if ownedMacServicePlist(content, "foreign-label") {
		t.Fatal("foreign label accepted")
	}
	for _, tc := range []struct{ name, old, new string }{
		{"noncanonical-entity", "&#34;", "&quot;"},
		{"unknown-entity", "&amp;lt;", "&example;"},
		{"custom-nested-entity", "&amp;lt;", "&#x26;lt;"},
		{"changed-policy", "<integer>10</integer>", "<integer>1</integer>"},
		{"noncanonical-whitespace", "\t<key>Label</key>", "  <key>Label</key>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := bytes.Replace(content, []byte(tc.old), []byte(tc.new), 1)
			if bytes.Equal(content, changed) {
				t.Fatal("mutation not applied")
			}
			if ownedMacServicePlist(changed, spec.status.Name) {
				t.Fatal("noncanonical definition accepted")
			}
			if _, err := installedMacServiceSpec(spec, changed); err == nil {
				t.Fatal("mutating owner accepted")
			}
		})
	}
}
