package conpty

// Tests and benchmarks for issue #455: daemon/pty-host overload from status
// probes and long no-newline output. The status path must not carry scrollback;
// the ring must bound retained bytes (including the unterminated fragment)
// without rescanning the whole prefix per append.

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// floodNoLF writes synthetic TUI redraws (carriage returns + ANSI cursor
// control, no LF) until the ring retains at least target bytes.
func floodNoLF(t *testing.T, fx *serveFixture, target int) {
	t.Helper()
	chunk := []byte("\r\x1b[2K\x1b[1;1Hbuilding: " + strings.Repeat("x", 64))
	for total := 0; total < target; {
		n, err := fx.pty.WriteOutput(chunk)
		if err != nil {
			t.Fatalf("pty write: %v", err)
		}
		total += n
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(fx.ring.Replay()) < target {
		if time.Now().After(deadline) {
			t.Fatalf("ring did not retain %d bytes (has %d)", target, len(fx.ring.Replay()))
		}
		time.Sleep(time.Millisecond)
	}
}

// statusProbeBytes dials a fresh connection, sends one MsgStatusReq, reads
// until MsgStatusRes arrives, and reports the total bytes received. Mirrors
// clientStatusContext's read loop: it must chew through everything the host
// sends before the status response.
func statusProbeBytes(t *testing.T, addr string) (total int, elapsed time.Duration) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	req, _ := EncodeMessage(MsgStatusReq, nil)
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("write status req: %v", err)
	}

	var sawStatus atomic.Bool
	parser := NewMessageParser(func(msgType byte, _ []byte) {
		if msgType == MsgStatusRes {
			sawStatus.Store(true)
		}
	})
	start := time.Now()
	buf := make([]byte, 4096)
	deadline := time.Now().Add(5 * time.Second)
	_ = conn.SetReadDeadline(deadline)
	for {
		n, err := conn.Read(buf)
		total += n
		if n > 0 {
			parser.Feed(buf[:n])
		}
		if sawStatus.Load() {
			return total, time.Since(start)
		}
		if err != nil {
			t.Fatalf("read before status res: %v", err)
		}
		if total > 64<<20 {
			t.Fatalf("status probe read %d bytes without a status response", total)
		}
	}
}

// TestStatusProbeDoesNotCarryScrollback pins the #455 fix: a status-only probe
// must be answered without receiving terminal history, whatever the ring
// retains (a TUI redraw flood leaves one huge unterminated line).
func TestStatusProbeDoesNotCarryScrollback(t *testing.T) {
	fx := startServe(t, 4242)
	defer fx.cancel()

	floodNoLF(t, fx, 512<<10)
	retained := len(fx.ring.Replay())
	if retained < 512<<10 {
		t.Fatalf("precondition: ring retained only %d bytes", retained)
	}

	total, elapsed := statusProbeBytes(t, fx.addr)
	t.Logf("status probe: %d bytes received for a %d-byte scrollback in %v", total, retained, elapsed)
	// The status response is a ~70-byte frame. Anything proportional to the
	// retained scrollback (or even one read buffer of terminal data) means the
	// status-only connection is being handed a replay.
	if total > 4096 {
		t.Errorf("status-only probe received %d bytes (scrollback is %d bytes) — replay leaked to the status path", total, retained)
	}
}

// BenchmarkStatusProbeLargeNoLFScrollback measures the per-probe cost the
// reaper pays twice per session per tick: bytes moved, allocations, time.
func BenchmarkStatusProbeLargeNoLFScrollback(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen: %v", err)
	}
	pty := newFakePTY(4243)
	ring := NewRing()
	h := newHost(ServeConfig{SessionID: "bench", Listener: ln, PTY: pty, Ring: ring})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	defer func() {
		cancel()
		_ = ln.Close()
		<-done
	}()

	chunk := []byte("\r\x1b[2K\x1b[1;1Hbuilding: " + strings.Repeat("x", 64))
	// Flood well past the ring's byte cap: the retained window settles at the
	// cap, so wait for the capped level, not for everything that was written.
	for total := 0; total < 3<<20; {
		n, err := pty.WriteOutput(chunk)
		if err != nil {
			b.Fatalf("pty write: %v", err)
		}
		total += n
	}
	for len(ring.Replay()) < MaxOutputBytes/2 {
		time.Sleep(time.Millisecond)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		total, _ := benchStatusProbe(ln.Addr().String())
		b.SetBytes(int64(total))
	}
}

// benchStatusProbe is the testing.T-free probe used by benchmarks.
func benchStatusProbe(addr string) (int, time.Duration) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return 0, 0
	}
	defer func() { _ = conn.Close() }()
	req, _ := EncodeMessage(MsgStatusReq, nil)
	if _, err := conn.Write(req); err != nil {
		return 0, 0
	}
	var sawStatus atomic.Bool
	parser := NewMessageParser(func(msgType byte, _ []byte) {
		if msgType == MsgStatusRes {
			sawStatus.Store(true)
		}
	})
	start := time.Now()
	total := 0
	buf := make([]byte, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		n, err := conn.Read(buf)
		total += n
		if n > 0 {
			parser.Feed(buf[:n])
		}
		if sawStatus.Load() || err != nil {
			return total, time.Since(start)
		}
	}
}

// BenchmarkRingAppendNoLFFlood shows Append's cost as the unterminated
// fragment grows: the #455 shape (cursor redraws, no LF) must not rescan or
// re-copy the whole fragment on every chunk.
func BenchmarkRingAppendNoLFFlood(b *testing.B) {
	r := NewRing()
	chunk := []byte("\r\x1b[2Kprogress: 000123 padding-padding-padding")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Append(chunk)
	}
}

// BenchmarkRingAppendLFLines is the LF-delimited baseline for comparison.
func BenchmarkRingAppendLFLines(b *testing.B) {
	r := NewRing()
	chunk := []byte("line of scrollback text with a newline\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Append(chunk)
	}
}
