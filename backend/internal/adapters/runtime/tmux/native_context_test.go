package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type nativeContextCommandRunner struct {
	fakeRunner
	mode string
}

func (f *nativeContextCommandRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, runnerCall{env: env, name: name, args: append([]string(nil), args...)})
	if len(f.calls) == 1 {
		return []byte("can't find session: sess-1"), &exec.ExitError{}
	}
	if len(f.calls) == 2 {
		switch f.mode {
		case "unsupported-version":
			return []byte("3.6\n"), nil
		case "unknown-version":
			return nil, context.DeadlineExceeded
		default:
			return []byte(nativeContextVerifiedTmuxVersion + "\n"), nil
		}
	}
	if f.mode == "duplicate-at-create" {
		return nil, errors.New("duplicate session")
	}
	if f.mode == "uncertain-create" {
		return nil, context.DeadlineExceeded
	}
	var marker string
	for _, arg := range args {
		if strings.HasPrefix(arg, nativeContextCreateMarker+"=") {
			marker = strings.TrimPrefix(arg, nativeContextCreateMarker+"=")
		}
	}
	guard := "on"
	if f.mode == "guard-off" {
		guard = "off"
	}
	if f.mode == "wrong-marker" {
		marker = "foreign"
	}
	if f.mode == "missing-receipt" {
		return nil, nil
	}
	receiptVersion := nativeContextVerifiedTmuxVersion
	if f.mode == "changed-version" {
		receiptVersion = "3.6"
	}
	receipt := fmt.Sprintf("%s\tsess-1\t$12\t%s\t/tmp/ws\t%s\n", marker, guard, receiptVersion)
	if f.mode == "wrong-cwd" {
		receipt = strings.ReplaceAll(receipt, "/tmp/ws", "/unknown")
	}
	if f.mode == "extra-output" {
		receipt += "extra\n"
	}
	return []byte(receipt), nil
}

func TestNativeContextExclusiveNewSessionBoundary(t *testing.T) {
	for _, name := range []string{"absent-success", "duplicate-at-create", "uncertain-create", "guard-off", "wrong-marker", "missing-receipt", "wrong-cwd", "extra-output", "unsupported-version", "unknown-version", "changed-version"} {
		t.Run(name, func(t *testing.T) {
			r, _ := newTestRuntime(0)
			fr := &nativeContextCommandRunner{mode: name}
			r.runner = fr
			r.rememberSessionSocket("sess-1", r.socketName)
			cfg := ports.RuntimeConfig{SessionID: "sess-1", WorkspacePath: "/tmp/ws", Argv: []string{"resume", "native"}}
			h, err := r.CreateNativeContextIfAbsent(t.Context(), ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: "sess-1"}, SessionID: "sess-1", Generation: "old"}, cfg)
			if name == "absent-success" {
				if err != nil || h.ID != "sess-1" {
					t.Fatalf("create=%+v %v", h, err)
				}
			} else if err == nil || h.ID != "" {
				t.Fatal("claimed uncertain creation")
			}
			if name == "unsupported-version" || name == "unknown-version" {
				if len(fr.calls) != 2 {
					t.Fatalf("unverified version attempted create: %d calls", len(fr.calls))
				}
				return
			}
			if len(fr.calls) != 3 {
				t.Fatalf("unexpected targeted setup or cleanup: %d calls", len(fr.calls))
			}
			args := strings.Join(fr.calls[2].args, " ")
			if !strings.Contains(args, "new-session -d -e "+nativeContextCreateMarker+"=") || !strings.Contains(args, "-s sess-1") || !strings.Contains(args, "if-shell -F -t =sess-1:") || !strings.Contains(args, "#{==:#{session_name},sess-1}") || !strings.Contains(args, "set-option -t =sess-1: detach-on-destroy on") || slices.Contains(fr.calls[2].args, "-A") || strings.Contains(args, "respawn-pane") || strings.Contains(args, "kill-session") {
				t.Fatalf("not guarded exclusive creation: %q", args)
			}
		})
	}
}

// This must actually run against tmux 3.6b before release. Ordinary package CI
// can exercise the same command on its available supported tmux; the exact
// version is logged and absence is an explicit skip, not native acceptance.
func TestNativeContextExclusiveCreateTmuxIntegration(t *testing.T) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		if os.Getenv("AO_REQUIRE_NATIVE_CONTEXT_TMUX") == "1" {
			t.Fatalf("required pinned tmux unavailable: %v", err)
		}
		t.Skip("tmux unavailable; native guard test not executed")
	}
	version, err := exec.CommandContext(t.Context(), bin, "-V").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("native tmux: %s", strings.TrimSpace(string(version)))
	socket := fmt.Sprintf("ao-context-test-%d", time.Now().UnixNano())
	run := func(args ...string) ([]byte, error) {
		return exec.CommandContext(t.Context(), bin, append([]string{"-L", socket, "-f", "/dev/null"}, args...)...).CombinedOutput()
	}
	t.Cleanup(func() { _, _ = exec.Command(bin, "-L", socket, "kill-server").CombinedOutput() })
	if out, err := run("new-session", "-d", "-s", "unrelated", "/bin/sh", "-c", "sleep 60"); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	if out, err := run("set-option", "-g", "detach-on-destroy", "off"); err != nil {
		t.Fatalf("fixture setting: %v %s", err, out)
	}
	r := New(Options{Binary: bin, SocketName: socket, Shell: "/bin/sh", Timeout: 5 * time.Second})
	r.rememberSessionSocket("restore-target", socket)
	cwd := t.TempDir()
	cfg := ports.RuntimeConfig{SessionID: "restore-target", WorkspacePath: cwd, Argv: []string{"/bin/sh", "-c", "sleep 60"}}
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: "restore-target"}, SessionID: "restore-target", Generation: "old"}
	// General CI may run with a system tmux. It must prove refusal BEFORE
	// creation, not skip or weaken the pinned positive case. The dedicated
	// gate explicitly requires the verified version and cannot accept this
	// negative branch after a bundle pin change.
	if strings.TrimSpace(string(version)) != "tmux "+nativeContextVerifiedTmuxVersion {
		if os.Getenv("AO_REQUIRE_NATIVE_CONTEXT_TMUX") == "1" {
			t.Fatalf("required pinned positive tmux case unavailable: %s", strings.TrimSpace(string(version)))
		}
		if _, err := r.CreateNativeContextIfAbsent(t.Context(), ref, cfg); !errors.Is(err, ports.ErrRuntimeProbeInconclusive) {
			t.Fatalf("unsupported version must refuse: %v", err)
		}
		if out, err := run("has-session", "-t", "=restore-target"); err == nil || !sessionMissingOutput(string(out)) {
			t.Fatalf("unsupported version target absence not confirmed: %v %q", err, out)
		}
		out, err := run("display-message", "-p", "-t", "=unrelated:", "#{detach-on-destroy}")
		if err != nil || strings.TrimSpace(string(out)) != "off" {
			t.Fatalf("foreign session changed: %v %q", err, out)
		}
		return
	}
	if _, err := r.CreateNativeContextIfAbsent(t.Context(), ref, cfg); err != nil {
		t.Fatal(err)
	}
	out, err := run("display-message", "-p", "-t", "=restore-target:", "#{detach-on-destroy}")
	if err != nil || strings.TrimSpace(string(out)) != "on" {
		t.Fatalf("guard not effective: %v %q", err, out)
	}
	out, err = run("display-message", "-p", "-t", "=unrelated:", "#{detach-on-destroy}")
	if err != nil || strings.TrimSpace(string(out)) != "off" {
		t.Fatalf("foreign session changed: %v %q", err, out)
	}
	oldID, err := run("display-message", "-p", "-t", "=restore-target:", "#{session_id}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateNativeContextIfAbsent(t.Context(), ref, cfg); err == nil {
		t.Fatal("existing pane replaced")
	}
	out, err = run("display-message", "-p", "-t", "=restore-target:", "#{session_id}")
	if err != nil || string(out) != string(oldID) {
		t.Fatalf("existing pane changed: %v %q", err, out)
	}
}
