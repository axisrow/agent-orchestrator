package cli

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

func TestServeForegroundAdoptsExistingDaemon(t *testing.T) {
	for _, tc := range []struct {
		name, owner    string
		crash, wantErr bool
	}{
		{"persistent clean stop", "persistent", false, false},
		{"headless clean stop", "", false, false},
		{"crash", "persistent", true, true},
		{"app quits", "app", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			srv := serveProbeServer(t, cfg.dataDir, 0)
			writeRunFileFor(t, cfg, srv)
			info, err := runfile.Read(cfg.runFile)
			if err != nil || info == nil {
				t.Fatalf("fixture: %v %v", info, err)
			}
			info.Owner = tc.owner
			if err = runfile.Write(cfg.runFile, *info); err != nil {
				t.Fatal(err)
			}
			orig := serveForegroundDaemon
			t.Cleanup(func() { serveForegroundDaemon = orig })
			serveForegroundDaemon = func() error { t.Fatal("existing daemon replaced"); return nil }
			deps, started := serveCommandDeps(t)
			now := time.Now()
			first := true
			alive := true
			deps.Now = func() time.Time { return now }
			deps.ProcessAlive = func(int) bool { return alive }
			deps.Sleep = func(d time.Duration) {
				now = now.Add(d)
				if first {
					first = false
					if !verifiedServeWatchMarker(cfg.runFile, os.Getpid(), time.Time{}) {
						t.Fatal("adoption marker missing")
					}
					if tc.crash {
						alive = false
					} else {
						if err := runfile.Remove(cfg.runFile); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			c := &commandContext{deps: deps}
			var out bytes.Buffer
			err = c.serveForeground(t.Context(), &out, serveOptions{foreground: true, timeout: time.Second})
			if (err != nil) != tc.wantErr {
				t.Fatalf("watch result %v, want err=%v", err, tc.wantErr)
			}
			if len(*started) != 0 {
				t.Fatal("started detached duplicate")
			}
			if verifiedServeWatchMarker(cfg.runFile, os.Getpid(), time.Time{}) {
				t.Fatal("adoption marker left after watch")
			}
		})
	}
}

func TestServeForegroundFollowsVerifiedReplacement(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		name := "same data dir"
		if foreign {
			name = "foreign data dir"
		}
		t.Run(name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			firstServer := serveProbeServer(t, cfg.dataDir, 0)
			secondDir := cfg.dataDir
			if foreign {
				secondDir = t.TempDir()
			}
			secondServer := serveProbeServer(t, secondDir, 0)
			writeRunFileFor(t, cfg, firstServer)
			info, err := runfile.Read(cfg.runFile)
			if err != nil || info == nil {
				t.Fatal(err)
			}
			info.Owner = "app"
			if err = runfile.Write(cfg.runFile, *info); err != nil {
				t.Fatal(err)
			}
			orig := serveForegroundDaemon
			t.Cleanup(func() { serveForegroundDaemon = orig })
			serveForegroundDaemon = func() error { t.Fatal("watch tried to start another daemon"); return nil }
			deps, started := serveCommandDeps(t)
			now := time.Now()
			samples := 0
			deps.Now = func() time.Time { return now }
			deps.ProcessAlive = func(int) bool { return true }
			deps.Sleep = func(d time.Duration) {
				now = now.Add(d)
				samples++
				switch samples {
				case 1:
					if err := runfile.Remove(cfg.runFile); err != nil {
						t.Fatal(err)
					}
				case 2:
					writeRunFileFor(t, cfg, secondServer)
					next, err := runfile.Read(cfg.runFile)
					if err != nil || next == nil {
						t.Fatal(err)
					}
					next.Owner = "persistent"
					next.StartedAt = info.StartedAt.Add(time.Second)
					if err = runfile.Write(cfg.runFile, *next); err != nil {
						t.Fatal(err)
					}
				case 3:
					if err := runfile.Remove(cfg.runFile); err != nil {
						t.Fatal(err)
					}
				}
			}
			c := &commandContext{deps: deps}
			var out bytes.Buffer
			err = c.serveForeground(t.Context(), &out, serveOptions{foreground: true, timeout: time.Second})
			if (err != nil) != foreign {
				t.Fatalf("replacement result %v foreign=%v", err, foreign)
			}
			if len(*started) != 0 || samples < 2 {
				t.Fatalf("did not observe replacement: %v %d", *started, samples)
			}
		})
	}
}

func TestServeForegroundCancellationDoesNotKillOrSpawn(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := serveProbeServer(t, cfg.dataDir, 0)
	writeRunFileFor(t, cfg, srv)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deps, started := serveCommandDeps(t)
	deps.Sleep = func(time.Duration) { cancel() }
	c := &commandContext{deps: deps}
	var out bytes.Buffer
	if err := c.serveForeground(ctx, &out, serveOptions{foreground: true, timeout: time.Second}); err == nil {
		t.Fatal("cancellation lost")
	}
	if len(*started) != 0 || verifiedServeWatchMarker(cfg.runFile, os.Getpid(), time.Time{}) {
		t.Fatal("cancellation spawned or left marker")
	}
	if st, err := c.inspectDaemon(t.Context()); err != nil || st.State != stateReady {
		t.Fatalf("daemon stopped by watcher: %+v %v", st, err)
	}
}
