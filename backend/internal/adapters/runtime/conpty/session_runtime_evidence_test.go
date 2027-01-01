package conpty

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestPersistedRuntimeEvidenceMissingRegistryDoesNotConcludeDeath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "windows-pty-hosts.json")
	runFile := filepath.Join(dir, "running.json")
	hosts := map[string]*inProcHost{}
	rt := New(Options{RunFilePath: runFile, Spawner: fakeSpawnerFor(t, hosts, livePID())})
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	handle, err := rt.Create(t.Context(), ports.RuntimeConfig{
		SessionID: "mer-1", WorkspacePath: t.TempDir(), Argv: []string{"fixture"},
		Env: map[string]string{runtimeLaunchIDEnv: "launch-current"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := hosts["mer-1"]
	t.Cleanup(func() { h.cleanup(t) })
	ref := ports.FencedRuntimeRef{Handle: handle, SessionID: "mer-1", Generation: "launch-current"}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	facts, handled, err := rt.ObserveSessionRuntimeEvidence(t.Context(), ref)
	if err != nil || !handled || facts.Runtime != ports.ProbeAlive || facts.Workload != ports.ProbeAlive {
		t.Fatalf("owned live runtime = %+v, %v, %v", facts, handled, err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(original, after) {
		t.Fatal("observation rewrote the registry")
	}
	// The actual incident: live detached host and persisted AO generation,
	// but a fresh daemon sees a missing or empty sideband registry.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	recovered := New(Options{RunFilePath: runFile})
	if alive, err := recovered.IsAlive(t.Context(), handle); err != nil || alive {
		t.Fatalf("legacy missing registry control = %v, %v", alive, err)
	}
	for _, runtime := range []*Runtime{rt, recovered} {
		facts, handled, err := runtime.ObserveSessionRuntimeEvidence(t.Context(), ref)
		if !handled || !errors.Is(err, ports.ErrRuntimeProbeInconclusive) || facts.Runtime != ports.ProbeFailed || facts.Workload != ports.ProbeFailed {
			t.Fatalf("missing registry = %+v, %v, %v", facts, handled, err)
		}
	}
	if alive, err := rt.IsAlive(t.Context(), handle); err != nil || !alive {
		t.Fatalf("existing live host changed = %v, %v", alive, err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	facts, handled, err = recovered.ObserveSessionRuntimeEvidence(t.Context(), ref)
	if err != nil || !handled || facts.Runtime != ports.ProbeAlive || facts.Workload != ports.ProbeAlive {
		t.Fatalf("restored positive observation = %+v, %v, %v", facts, handled, err)
	}
	recovered.mu.Lock()
	_, adopted := recovered.sessions[handle.ID]
	recovered.mu.Unlock()
	if adopted {
		t.Fatal("read-only observer adopted the runtime")
	}
	// Preserve the genuine exit receipt of the currently owned host; do not
	// use that negative receipt as new authority on a recovered descriptor.
	h.pty.signalExit(42)
	deadline := time.Now().Add(time.Second)
	for {
		facts, _, err := rt.ObserveSessionRuntimeEvidence(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		if facts.Runtime == ports.ProbeAlive && facts.Workload == ports.ProbeDead {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owned exit receipt missing: %+v", facts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	facts, handled, err = recovered.ObserveSessionRuntimeEvidence(t.Context(), ref)
	if err != nil || !handled || facts.Runtime != ports.ProbeAlive || facts.Workload != ports.ProbeFailed {
		t.Fatalf("recovered negative child receipt must be unknown: %+v, %v, %v", facts, handled, err)
	}
	if alive, err := ports.SessionRuntimeIsAlive(t.Context(), recovered, ref); alive || !errors.Is(err, ports.ErrPersistedSessionRuntimeUnproven) {
		t.Fatalf("unknown recovered child must not finish startup ready: %v, %v", alive, err)
	}
}

func TestPersistedRuntimeEvidenceRejectsMissingForeignAndMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "windows-pty-hosts.json")
	rt := New(Options{RunFilePath: filepath.Join(dir, "running.json")})
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: "mer-1"}, SessionID: "mer-1", Generation: "launch-current"}
	entry := ptyregistry.Entry{SessionID: "mer-1", LaunchID: "launch-foreign", PtyHostPID: livePID(), PipePath: "127.0.0.1:1"}
	foreign, _ := json.Marshal([]ptyregistry.Entry{entry})
	entry.LaunchID = ref.Generation
	duplicate, _ := json.Marshal([]ptyregistry.Entry{entry, entry})
	entry.PipePath = "192.0.2.1:1234" // must refuse without a network dial
	nonlocal, _ := json.Marshal([]ptyregistry.Entry{entry})
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", []byte("[]")},
		{"null", []byte("null")},
		{"malformed", []byte("{")},
		{"foreign generation", foreign},
		{"duplicate", duplicate},
		{"nonlocal address", nonlocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			facts, handled, err := rt.ObserveSessionRuntimeEvidence(t.Context(), ref)
			if !handled || !errors.Is(err, ports.ErrRuntimeProbeInconclusive) || facts.Runtime != ports.ProbeFailed || facts.Workload != ports.ProbeFailed {
				t.Fatalf("unproven registry = %+v, %v, %v", facts, handled, err)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(tc.data, after) {
				t.Fatal("observer changed invalid registry")
			}
		})
	}
}

func TestPersistedRuntimeEvidenceRegistryChangesDuringStatus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "windows-pty-hosts.json")
	rt := New(Options{RunFilePath: filepath.Join(dir, "running.json")})
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: "mer-1"}, SessionID: "mer-1", Generation: "launch-current"}
	entry := ptyregistry.Entry{SessionID: "mer-1", LaunchID: ref.Generation, PtyHostPID: livePID(), PipePath: ln.Addr().String()}
	raw, _ := json.Marshal([]ptyregistry.Entry{entry})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 8)
		if _, err := conn.Read(buf); err != nil {
			done <- err
			return
		}
		if err := os.WriteFile(path, []byte("[]"), 0o600); err != nil {
			done <- err
			return
		}
		_, err = conn.Write(statusFrame(true, livePID(), nil))
		done <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	facts, handled, err := rt.ObserveSessionRuntimeEvidence(ctx, ref)
	if !handled || !errors.Is(err, ports.ErrRuntimeProbeInconclusive) || facts.Runtime != ports.ProbeFailed || facts.Workload != ports.ProbeFailed {
		t.Fatalf("stale receipt = %+v, %v, %v", facts, handled, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("did not exercise registry mutation during status")
	}
}
