package conpty

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// scriptedHost is a loopback listener that answers MsgStatusReq with a fixed
// status and, unless silent, MsgGetStyledOutputReq with a fixed screen. It
// records every request type it receives.
type scriptedHost struct {
	addr     string
	status   string
	screen   string
	silent   bool
	mu       sync.Mutex
	requests []byte
}

func startScriptedHost(t *testing.T, status, screen string) *scriptedHost {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &scriptedHost{addr: listener.Addr().String(), status: status, screen: screen}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go h.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return h
}

func (h *scriptedHost) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	parser := NewMessageParser(func(msgType byte, _ []byte) {
		h.mu.Lock()
		h.requests = append(h.requests, msgType)
		h.mu.Unlock()
		switch msgType {
		case MsgStatusReq:
			frame, _ := EncodeMessage(MsgStatusRes, []byte(h.status))
			_, _ = conn.Write(frame)
		case MsgGetStyledOutputReq:
			if h.silent {
				return
			}
			frame, _ := EncodeMessage(MsgGetStyledOutputRes, []byte(h.screen))
			_, _ = conn.Write(frame)
		}
	})
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			parser.Feed(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (h *scriptedHost) got() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]byte(nil), h.requests...)
}

// closedPort returns a loopback address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestObserveReadsStatusThenScreenAndNothingElse(t *testing.T) {
	host := startScriptedHost(t, `{"alive":true,"pid":4242,"protocolVersion":3}`, "screen text")
	view := Observe(context.Background(), host.addr, 12)
	if !view.Reachable || !view.ChildAlive || view.Refused || !view.ScreenRead || view.Screen != "screen text" || view.Err != nil {
		t.Fatalf("Observe = %+v", view)
	}
	if want := []byte{MsgStatusReq, MsgGetStyledOutputReq}; string(host.got()) != string(want) {
		t.Fatalf("requests = %v, want %v", host.got(), want)
	}
}

func TestObserveReportsAHostThatIsGone(t *testing.T) {
	view := Observe(context.Background(), closedPort(t), 12)
	if view.Reachable || !view.Refused || view.ScreenRead || view.Err != nil {
		t.Fatalf("Observe = %+v, want refused without an error", view)
	}
}

func TestObserveReportsAHostTooOldToRender(t *testing.T) {
	host := startScriptedHost(t, `{"alive":true,"pid":4242,"protocolVersion":1}`, "never read")
	view := Observe(context.Background(), host.addr, 12)
	if !view.Reachable || view.ScreenRead || !errors.Is(view.Err, ports.ErrStyledTerminalOutputUnavailable) {
		t.Fatalf("Observe = %+v, want ErrStyledTerminalOutputUnavailable", view)
	}
	if got := host.got(); len(got) != 1 || got[0] != MsgStatusReq {
		t.Fatalf("a host that cannot render must not be asked for a screen: %v", got)
	}
}

func TestClientReadOutputStrictReportsWhatClientReadOutputSwallows(t *testing.T) {
	addr := closedPort(t)
	if _, err := clientReadOutputStrict(context.Background(), addr, 2, MsgGetOutputReq, MsgGetOutputRes); err == nil {
		t.Fatal("the strict read must report a refused dial")
	}
	if text, err := clientReadOutput(context.Background(), addr, 2, MsgGetOutputReq, MsgGetOutputRes); err != nil || text != "" {
		t.Fatalf("clientReadOutput = %q, %v, want the legacy empty result", text, err)
	}
}

func TestClientReadOutputStrictReportsATimeout(t *testing.T) {
	// The host answers nothing at all.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 4096)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	view := Observe(context.Background(), listener.Addr().String(), 2)
	if view.Reachable || view.Refused || view.ScreenRead || view.Err == nil || !isTimeout(view.Err) {
		t.Fatalf("Observe = %+v, want a timed-out probe that is not a refusal", view)
	}
}
