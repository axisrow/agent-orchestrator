package sessionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/reaper"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// Exercise real ConPTY registry resolution, SQLite, startup reconciliation,
// the daemon's periodic reaper and the unavailable-session Resume retry.
// No PTY host/provider is spawned, and no existing AO paths are read.
func TestDirectRegistryMissingStartupReaperAndResumePreserveNativeIdentity(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	dir := t.TempDir()
	registry := filepath.Join(dir, "windows-pty-hosts.json")
	if err := os.WriteFile(registry, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	spawns := 0
	runtime := conpty.New(conpty.Options{RunFilePath: filepath.Join(dir, "running.json"), Spawner: func(context.Context, string, string, []string, map[string]string, conpty.HostOptions) (string, int, error) {
		spawns++
		return "", 0, errors.New("unexpected fixture spawn")
	}})
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/repo", Config: testRoleAgents(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []domain.SessionID{"mer-idle", "mer-active"} {
		state := domain.ActivityIdle
		if id == "mer-active" {
			state = domain.ActivityActive
		}
		launch := "launch-" + string(id)
		_, err := st.CreateSession(ctx, domain.SessionRecord{
			ID: id, ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeTUI,
			Activity:      domain.Activity{State: state, LastActivityAt: now.Add(-time.Hour)},
			FirstSignalAt: now, CreatedAt: now, UpdatedAt: now,
			Metadata: domain.SessionMetadata{WorkspacePath: "/ws/" + string(id), Branch: "ao/" + string(id),
				RuntimeHandleID: string(id), RuntimeLaunchID: launch, AgentSessionID: "native-" + string(id), AgentSessionIDLaunchID: launch,
				Prompt: "historical task must never be replayed"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if alive, err := runtime.IsAlive(ctx, ports.RuntimeHandle{ID: string(id)}); alive || err != nil {
			t.Fatalf("legacy absence control = %v, %v", alive, err)
		}
	}
	dataDir := t.TempDir()
	// A historical startup attempt already mislabeled a direct generation
	// Exited+released. Only its exact durable recovery marker distinguishes
	// it from a deliberately stopped session. Keep that marker across failed
	// explicit Resume attempts; do not authorize an automatic launch.
	for _, id := range []domain.SessionID{"mer-historical", "mer-deliberate", "mer-aged", "mer-unreleased"} {
		launch := "launch-" + string(id)
		lastActivity := now.Add(-time.Hour)
		if id == "mer-aged" {
			lastActivity = now.Add(-25 * time.Hour)
		}
		created := lastActivity.Add(-time.Hour)
		if _, err := st.CreateSession(ctx, domain.SessionRecord{
			ID: id, ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeTUI,
			Activity: domain.Activity{State: domain.ActivityExited, LastActivityAt: lastActivity}, FirstSignalAt: created, CreatedAt: created, UpdatedAt: now,
			Metadata: domain.SessionMetadata{WorkspacePath: "/ws/" + string(id), Branch: "ao/" + string(id), RuntimeHandleID: string(id), RuntimeLaunchID: launch, AgentSessionID: "native-" + string(id), AgentSessionIDLaunchID: launch, Prompt: "historical task must never be replayed"},
		}); err != nil {
			t.Fatal(err)
		}
		if id != "mer-unreleased" {
			if applied, err := st.SetSessionRuntimeReleased(ctx, id, launch); err != nil || !applied {
				t.Fatalf("seed release %s: %v %v", id, applied, err)
			}
		}
		if id == "mer-historical" || id == "mer-aged" {
			if err := os.MkdirAll(filepath.Join(dataDir, "startup-interrupted"), 0o700); err != nil {
				t.Fatal(err)
			}
			marker, err := json.Marshal(interruptedRecoveryIntent{CreatedAt: created, LaunchID: launch, LastActivityAt: lastActivity})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dataDir, "startup-interrupted", string(id)), marker, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	lcm := lifecycle.New(st, nil)
	ws := &fakeWorkspace{}
	m := New(Deps{
		Runtime: runtime, Agents: singleAgent{agent: launchArgvAgent{argv: []string{"fixture"}}}, Workspace: ws,
		Store: st, Messenger: &fakeMessenger{}, Lifecycle: lcm, DataDir: dataDir,
	})
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := reaper.New(lcm, st, runtime, reaper.Config{}).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []domain.SessionID{"mer-idle", "mer-active"} {
		want := domain.ActivityIdle
		if id == "mer-active" {
			want = domain.ActivityActive
		}
		launch := "launch-" + string(id)
		if _, err := m.ResumeAgentWithMode(ctx, id); !errors.Is(err, ports.ErrRuntimeProbeInconclusive) {
			t.Fatalf("unavailable Resume must not relaunch: %v", err)
		}
		rec, found, err := st.GetSession(ctx, id)
		if err != nil || !found {
			t.Fatalf("read preserved session %s: %v", id, err)
		}
		if rec.IsTerminated || rec.Activity.State != want || rec.Metadata.RuntimeReleasedLaunchID != "" || rec.Metadata.RuntimeHandleID != string(id) || rec.Metadata.RuntimeLaunchID != launch || rec.Metadata.AgentSessionID != "native-"+string(id) || rec.Metadata.AgentSessionIDLaunchID != launch || rec.Metadata.Prompt != "historical task must never be replayed" || m.SessionStatusReadiness(rec) != "unavailable" {
			t.Fatalf("preserved session changed: %+v", rec)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "startup-interrupted", string(id))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unknown runtime unexpectedly reserved automatic recovery: %v", err)
		}
	}
	old, found, err := st.GetSession(ctx, "mer-historical")
	if err != nil || !found || !m.interruptedRecoveryIntentMatches(old) || m.interruptedRecovery(old) || m.dueLaunchAttempt(old) != 0 || m.SessionStatusReadiness(old) != "unavailable" {
		t.Fatalf("historical recovery not fenced: %+v found=%v err=%v", old, found, err)
	}
	markerPath := filepath.Join(dataDir, "startup-interrupted", "mer-historical")
	marker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := m.ResumeAgentWithMode(ctx, "mer-historical"); !errors.Is(err, ports.ErrPersistedSessionRuntimeUnproven) {
			t.Fatalf("historical Resume = %v", err)
		}
		if after, err := os.ReadFile(markerPath); err != nil || string(after) != string(marker) {
			t.Fatal("failed Resume cleared the exact recovery marker")
		}
	}
	old, found, err = st.GetSession(ctx, "mer-historical")
	if err != nil || !found || old.IsTerminated || old.Activity.State != domain.ActivityExited || old.Metadata.RuntimeReleasedLaunchID != "launch-mer-historical" || old.Metadata.RuntimeLaunchID != "launch-mer-historical" || old.Metadata.AgentSessionID != "native-mer-historical" || old.Metadata.AgentSessionIDLaunchID != old.Metadata.RuntimeLaunchID || m.dueLaunchAttempt(old) != 0 {
		t.Fatalf("historical identity changed: %+v err=%v", old, err)
	}
	// Markerless and aged historical rows are indistinguishable from an
	// ordinary release. This test preserves the old explicit affordance; it
	// does NOT prove that any such row was deliberately stopped.
	stopped, found, err := st.GetSession(ctx, "mer-deliberate")
	if err != nil || !found || m.interruptedRecoveryIntentMatches(stopped) || m.SessionStatusReadiness(stopped) != "ready" || m.dueLaunchAttempt(stopped) != 0 {
		t.Fatalf("deliberate released row changed: %+v err=%v", stopped, err)
	}
	if handled, err := m.verifyInterruptedDirectRuntimeStopped(ctx, stopped); handled || err != nil {
		t.Fatalf("new historical gate wrongly covers ordinary deliberate release: %v %v", handled, err)
	}
	aged, found, err := st.GetSession(ctx, "mer-aged")
	if err != nil || !found || m.interruptedRecoveryIntentMatches(aged) || m.SessionStatusReadiness(aged) != "ready" || m.dueLaunchAttempt(aged) != 0 {
		t.Fatalf("aged marker unexpectedly reclassified: %+v err=%v", aged, err)
	}
	// The old startup would release an already-Exited, unreleased missing
	// runtime, suppressing the ordinary retry. We must not introduce a new
	// automatic retry merely because strict observation leaves that row intact.
	unreleased, found, err := st.GetSession(ctx, "mer-unreleased")
	if err != nil || !found || unreleased.Metadata.RuntimeReleasedLaunchID != "" || !launchRetryEligible(unreleased) || !m.directRuntimeEvidenceUnproven(unreleased) || m.dueLaunchAttempt(unreleased) != 0 {
		t.Fatalf("markerless newly observed uncertainty could retry: %+v err=%v", unreleased, err)
	}
	if _, err := m.resumeAgentWithOperation(ctx, unreleased.ID, false, "launch retry", false); !errors.Is(err, ports.ErrPersistedSessionRuntimeUnproven) {
		t.Fatalf("automatic retry must refuse exact unknown generation: %v", err)
	}
	if spawns != 0 || len(ws.restoreConfigs) != 0 {
		t.Fatalf("unknown runtime spawned resources: spawns=%d restores=%d", spawns, len(ws.restoreConfigs))
	}
	if b, err := os.ReadFile(registry); err != nil || string(b) != "[]" {
		t.Fatal("observation modified the fixture registry")
	}
}

// A registry can disappear after startup positively observed the direct host.
// The actual automatic Resume boundary must reread the exact evidence rather
// than rely on an earlier ready state or on a previous retry reservation.
func TestAutomaticDirectRetryRechecksRegistryAfterPositiveStartup(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	dir := t.TempDir()
	registry := filepath.Join(dir, "windows-pty-hosts.json")
	spawns := 0
	rt := conpty.New(conpty.Options{RunFilePath: filepath.Join(dir, "running.json"), Spawner: func(context.Context, string, string, []string, map[string]string, conpty.HostOptions) (string, int, error) {
		spawns++
		return "", 0, errors.New("unexpected fixture spawn")
	}})
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	now := time.Now().UTC().Truncate(time.Millisecond)
	id := domain.SessionID("mer-race")
	launch := "launch-race"
	entry := ptyregistry.Entry{SessionID: string(id), LaunchID: launch, PtyHostPID: os.Getpid(), PipePath: ln.Addr().String(), RegisteredAt: now.Format(time.RFC3339)}
	data, err := json.Marshal([]ptyregistry.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Synthetic in-process loopback protocol response only; no provider or
	// real PTY is launched. The positive startup observation is actual code.
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16)
		if _, err := conn.Read(buf); err != nil {
			done <- err
			return
		}
		payload, err := json.Marshal(conpty.StatusPayload{Alive: true, PID: os.Getpid()})
		if err != nil {
			done <- err
			return
		}
		frame, err := conpty.EncodeMessage(conpty.MsgStatusRes, payload)
		if err != nil {
			done <- err
			return
		}
		_, err = conn.Write(frame)
		done <- err
	}()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/repo", Config: testRoleAgents(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(ctx, domain.SessionRecord{ID: id, ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeTUI,
		Activity: domain.Activity{State: domain.ActivityExited, LastActivityAt: now}, FirstSignalAt: now, CreatedAt: now, UpdatedAt: now,
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/race", Branch: "ao/race", RuntimeHandleID: string(id), RuntimeLaunchID: launch, AgentSessionID: "native-race", AgentSessionIDLaunchID: launch, Prompt: "never replay this task"},
	}); err != nil {
		t.Fatal(err)
	}
	ws := &fakeWorkspace{}
	m := New(Deps{Runtime: rt, Agents: singleAgent{agent: launchArgvAgent{argv: []string{"fixture"}}}, Workspace: ws, Store: st, Messenger: &fakeMessenger{}, Lifecycle: lifecycle.New(st, nil), DataDir: t.TempDir()})
	rec, found, err := st.GetSession(ctx, id)
	if err != nil || !found {
		t.Fatalf("read fixture: %v", err)
	}
	if err := m.checkSessionHealth(ctx, rec); err != nil {
		t.Fatalf("positive startup: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("positive status fixture not reached")
	}
	m.finishStatusRecovery(ctx, rec, nil)
	if m.SessionStatusReadiness(rec) != "ready" || m.directRuntimeEvidenceUnproven(rec) {
		t.Fatal("positive startup was not ready")
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if _, err := m.resumeAgentWithOperation(ctx, id, false, "launch retry", false); !errors.Is(err, ports.ErrPersistedSessionRuntimeUnproven) {
		t.Fatalf("fresh automatic Resume: %v", err)
	}
	current, found, err := st.GetSession(ctx, id)
	if err != nil || !found || current.Metadata.RuntimeLaunchID != launch || current.Metadata.AgentSessionID != "native-race" || current.Metadata.RuntimeReleasedLaunchID != "" || !m.directRuntimeEvidenceUnproven(current) || m.dueLaunchAttempt(current) != 0 || spawns != 0 || len(ws.restoreConfigs) != 0 {
		t.Fatalf("race changed generation or spawned: %+v err=%v spawns=%d", current, err, spawns)
	}
}
