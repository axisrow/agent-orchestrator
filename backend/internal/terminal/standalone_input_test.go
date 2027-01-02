package terminal

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestRevocableStandaloneDropsHeldInputAfterCancel(t *testing.T) {
	handle := "shellterm-1234567890abcdef"
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: handle}, SessionID: domain.SessionID(handle), Generation: domain.StandaloneShellInputGeneration(handle, "run", time.Unix(100, 0))}
	generic := &fakeSource{alive: true}
	mgr := NewManager(generic, nil, testLogger(), WithHeartbeat(0))
	defer mgr.Close()
	pty := newFakePTY()
	defer pty.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	valid := func(c context.Context) bool { return c.Err() == nil }
	src := standaloneInputSource{ref: ref, valid: valid, attach: func(context.Context) (ports.Stream, error) { return pty, nil }}
	a := newAttachment(handle, ref.Handle, src, nil, nil, nil, testLogger())
	a.bound = ref
	a.inputContext = ctx
	a.noPendingInput = true
	a.pty = pty
	a.opened = true
	a.inputReady = true
	mgr.writeInput(handle, a, []byte("x"), func() {})
	if got := string(pty.writtenBytes()); got != "x" {
		t.Fatalf("valid key lost: %q", got)
	}
	_, releaseFence := mgr.HoldInput(handle)
	done := make(chan struct{})
	go func() { mgr.writeInput(handle, a, []byte("y"), func() {}); close(done) }()
	cancel()
	releaseFence()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("held write did not settle")
	}
	if got := string(pty.writtenBytes()); got != "x" {
		t.Fatalf("revoked input wrote: %q", got)
	}
}

func TestStandaloneDoesNotQueueBeforeReady(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pty := newFakePTY()
	defer pty.Close()
	var a *attachment
	opened := false
	a = newAttachment("shell", ports.RuntimeHandle{ID: "shell"}, nil, func() {
		if !standaloneInputReady(a) {
			t.Fatal("opened before ready")
		}
		opened = true
	}, nil, nil, testLogger())
	a.inputContext = ctx
	a.noPendingInput = true
	a.pty = pty
	a.opened = true
	// Reproduce the actual previous interval: a live stream was installed
	// and opened set, but the pending replay loop was not ready.
	if standaloneInputReady(a) {
		t.Fatal("premature data admission")
	}
	releases := 0
	if err := a.writeLeased([]byte("forbidden"), func() { releases++ }); err == nil {
		t.Fatal("pre-ready data accepted by writer")
	}
	if releases != 1 || len(a.pendingInput) != 0 {
		t.Fatal("pre-ready data queued or leased")
	}
	a.opened = false
	if !a.setPTY(pty) || !opened {
		t.Fatal("ready stream not opened")
	}
	if err := a.writeLeased([]byte("first"), func() { releases++ }); err != nil {
		t.Fatal(err)
	}
	if releases != 2 || string(pty.writtenBytes()) != "first" {
		t.Fatal("pre-ready bytes replayed or first key lost")
	}
}
