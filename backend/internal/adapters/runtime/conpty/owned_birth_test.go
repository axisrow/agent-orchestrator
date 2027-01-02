package conpty

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func fixtureBirthScope() ports.RuntimeBirthScope {
	return ports.RuntimeBirthScope{HostID: "host", DaemonIncarnation: "daemon", DatabaseIncarnation: "db"}
}

func TestOwnedBirthCaptureUsesHandleAndReadyIdentity(t *testing.T) {
	const session = "worker"
	const address = "127.0.0.1:1234"
	for _, tc := range []struct {
		name         string
		owned, ready int
		addr         string
		calls        int
		start        string
		handleErr    error
		valid        bool
		returnedPID  int
		returnedAddr string
		succeeded    bool
		duplicate    bool
	}{
		{"exact", 42, 42, address, 1, "birth", nil, true, 42, address, true, false},
		{"wrong READY PID", 42, 43, address, 1, "birth", nil, false, 42, address, true, false},
		{"remote READY address", 42, 42, "192.0.2.1:1234", 1, "birth", nil, false, 42, address, true, false},
		{"unknown handle", 42, 42, address, 0, "birth", errors.New("fixture"), false, 42, address, true, false},
		{"handle callback failure", 42, 42, address, 1, "birth", errors.New("fixture"), false, 42, address, true, false},
		{"multiple handle callbacks", 42, 42, address, 2, "birth", nil, false, 42, address, true, false},
		{"missing creation time", 42, 42, address, 1, "", nil, false, 42, address, true, false},
		{"changed returned PID", 42, 42, address, 1, "birth", nil, false, 43, address, true, false},
		{"changed returned address", 42, 42, address, 1, "birth", nil, false, 42, "127.0.0.1:9999", true, false},
		{"spawn failed", 42, 42, address, 1, "birth", nil, false, 42, address, false, false},
		{"duplicate capture", 42, 42, address, 1, "birth", nil, false, 42, address, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &ownedBirthCapture{scope: fixtureBirthScope()}
			held := false
			handleReads := 0
			withHandle := func(f func(uintptr)) error {
				for i := 0; i < tc.calls; i++ {
					held = true
					f(77)
					held = false
				}
				return tc.handleErr
			}
			readStart := func(handle uintptr) (string, bool) {
				handleReads++
				if !held || handle != 77 {
					t.Fatal("creation time was not read through owned handle")
				}
				return tc.start, tc.start != ""
			}
			captureOwnedHostBirth(c, session, tc.addr, tc.owned, tc.ready, withHandle, readStart)
			if tc.duplicate {
				captureOwnedHostBirth(c, session, tc.addr, tc.owned, tc.ready, withHandle, readStart)
			}
			b, ok := c.seal(session, "launch", tc.returnedAddr, tc.returnedPID, tc.succeeded)
			if ok != tc.valid {
				t.Fatalf("receipt %+v known=%v want=%v", b, ok, tc.valid)
			}
			if ok && (b.Scope != fixtureBirthScope() || b.PID != 42 || b.Start != "birth" || b.Address != address || b.Generation != "launch" || b.SessionID != session || b.HandleID != session || handleReads != 1) {
				t.Fatalf("receipt %+v reads=%d", b, handleReads)
			}
			if tc.owned != tc.ready && handleReads != 0 {
				t.Fatal("wrong READY PID reached held handle")
			}
			// A late callback (including after a failed seal) cannot reopen the
			// capture or manufacture a replacement receipt.
			captureOwnedHostBirth(c, session, address, 42, 42, withHandle, readStart)
			if _, ok := c.seal(session, "launch", address, 42, true); ok {
				t.Fatal("sealed capture reopened")
			}
		})
	}
	// Existing callers have no opt-in capture and must never query a handle.
	captureOwnedHostBirth(nil, session, address, 42, 42, func(func(uintptr)) error { t.Fatal("disabled capture opened handle"); return nil }, func(uintptr) (string, bool) { t.Fatal("disabled birth probe"); return "", false })
	bad := &ownedBirthCapture{}
	captureOwnedHostBirth(bad, session, address, 42, 42, func(func(uintptr)) error { t.Fatal("unbound scope opened handle"); return nil }, func(uintptr) (string, bool) { t.Fatal("unbound birth probe"); return "", false })
	if _, ok := bad.seal(session, "launch", address, 42, true); ok {
		t.Fatal("missing captured scope accepted")
	}
}

func TestRuntimeOwnedBirthAccessRequiresCurrentGeneration(t *testing.T) {
	const address = "127.0.0.1:1234"
	birth := ports.OwnedRuntimeBirth{Scope: fixtureBirthScope(), SessionID: "worker", HandleID: "worker", Generation: "launch", PID: 42, Address: address, Start: "birth"}
	ref := ports.FencedRuntimeRef{SessionID: "worker", Handle: ports.RuntimeHandle{ID: "worker"}, Generation: "launch"}
	current := fixtureBirthScope()
	rt := &Runtime{captureOwnedBirth: true, currentBirthScope: func(context.Context) (ports.RuntimeBirthScope, bool) { return current, true }, sessions: map[string]*hostSession{"worker": {addr: address, pid: 42, launchID: "launch", currentOwner: true, ownedBirth: birth}}}
	if b, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref); !ok || b != birth {
		t.Fatalf("exact receipt %+v %v", b, ok)
	}
	for _, tc := range []ports.FencedRuntimeRef{
		{SessionID: "worker", Handle: ports.RuntimeHandle{ID: "worker"}, Generation: "other"},
		{SessionID: "other", Handle: ports.RuntimeHandle{ID: "worker"}, Generation: "launch"},
		{SessionID: "worker", Handle: ports.RuntimeHandle{ID: "other"}, Generation: "launch"},
	} {
		if b, ok := rt.ReadOwnedRuntimeBirth(t.Context(), tc); ok || b != (ports.OwnedRuntimeBirth{}) {
			t.Fatalf("foreign ref returned birth %+v", b)
		}
	}
	// Same session/generation after store reopen cannot rebind the old birth.
	current.DatabaseIncarnation = "db-new"
	if _, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref); ok {
		t.Fatal("old birth rebound to reopened store")
	}
	current = fixtureBirthScope()
	rt.sessions["worker"].currentOwner = false
	if _, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref); ok {
		t.Fatal("recovered ownership accepted")
	}
	rt.sessions["worker"] = &hostSession{addr: address, pid: 42, launchID: "launch", currentOwner: true}
	if _, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref); ok {
		t.Fatal("missing recorded birth inferred from cached PID")
	}
	rt.sessions["worker"] = &hostSession{addr: address, pid: 43, launchID: "launch", currentOwner: true, ownedBirth: birth}
	if _, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref); ok {
		t.Fatal("different host PID accepted")
	}
}

func TestCreateOptInBirthOnlyAfterSuccessfulRegistration(t *testing.T) {
	for _, tc := range []struct {
		name                                       string
		enabled, match, scopeChanged, missingScope bool
	}{
		{"opt-in exact", true, true, false, false}, {"default off", false, true, false, false}, {"wrong READY PID", true, false, false, false},
		{"store changed during spawn", true, true, true, false}, {"identity provider missing", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateRegistry(t)
			const address = "127.0.0.1:1234"
			ref := ports.FencedRuntimeRef{SessionID: "worker", Handle: ports.RuntimeHandle{ID: "worker"}, Generation: "launch"}
			current := fixtureBirthScope()
			var scope func(context.Context) (ports.RuntimeBirthScope, bool)
			if !tc.missingScope {
				scope = func(context.Context) (ports.RuntimeBirthScope, bool) { return current, true }
			}
			rt := New(Options{CaptureOwnedBirth: tc.enabled, CurrentBirthScope: scope, Spawner: func(_ context.Context, id, _ string, _ []string, _ map[string]string, opts HostOptions) (string, int, error) {
				if (opts.birth != nil) != (tc.enabled && !tc.missingScope) {
					t.Fatal("wrong opt-in capture")
				}
				ready := 42
				if !tc.match {
					ready++
				}
				captureOwnedHostBirth(opts.birth, id, address, 42, ready, func(f func(uintptr)) error { f(77); return nil }, func(uintptr) (string, bool) { return "birth", true })
				if tc.scopeChanged {
					current.DatabaseIncarnation = "reopened"
				}
				return address, 42, nil
			}})
			// The disposable registry is empty. Replace the registration writer
			// with a fake so the test touches neither a real PID nor a host.
			registers := 0
			rt.registerHost = func(_ context.Context, _ ptyregistry.Entry) error {
				registers++
				if _, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref); ok {
					t.Fatal("receipt visible before registry success")
				}
				return nil
			}
			_, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "worker", WorkspacePath: t.TempDir(), Argv: []string{"fixture"}, Env: map[string]string{runtimeLaunchIDEnv: "launch"}})
			if err != nil || registers != 2 {
				t.Fatalf("fake create err=%v registers=%d", err, registers)
			}
			b, ok := rt.ReadOwnedRuntimeBirth(t.Context(), ref)
			if ok != (tc.enabled && tc.match && !tc.scopeChanged && !tc.missingScope) || (ok && (b.Start != "birth" || b.PID != 42 || b.Generation != "launch")) {
				t.Fatalf("receipt %+v known=%v", b, ok)
			}
		})
	}
}
