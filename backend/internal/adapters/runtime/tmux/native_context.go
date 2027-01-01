package tmux

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/envfilter"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.NativeContextExclusiveCreator = (*Runtime)(nil)

// CreateNativeContextIfAbsent uses tmux's exclusive new-session operation, not
// respawn-pane -k or new-session -A. A concurrent same-name pane wins without
// being stopped. Required detach safety is bound to the exact creation marker
// inside one server command queue; no post-call name mutation or cleanup.
func (r *Runtime) CreateNativeContextIfAbsent(ctx context.Context, ref ports.FencedRuntimeRef, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	id, err := tmuxSessionName(cfg.SessionID)
	if err != nil || ref.SessionID != cfg.SessionID || ref.Handle.ID != id || strings.TrimSpace(ref.Generation) == "" || cfg.WorkspacePath == "" || strings.ContainsAny(cfg.WorkspacePath, "\r\n\t\x00") || len(cfg.Argv) == 0 || cfg.Env[envfilter.StandaloneRunID] != "" {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	if err := validateEnvKeys(cfg.Env); err != nil {
		return ports.RuntimeHandle{}, err
	}
	// Existing handle routing is authoritative. Never migrate across sockets or
	// open a separate private reviewer server on this explicit path.
	socket, err := r.socketForSession(ctx, id)
	if err != nil || socket != r.socketName {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	if probe := r.ProbeFencedRuntime(ctx, ref); probe.Liveness != ports.FencedDead || probe.Reason != ports.FencedReasonExactAbsent {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	// Only the already verified bundled server release supports this strict
	// command/receipt contract. System 3.6 actually rejected the receipt in
	// hosted testing; later format fixes are not proof for other versions.
	// Query the selected server, not a cached client version. Unsupported or
	// unknown versions fail before launching anything.
	version, err := r.runOnSocket(ctx, socket, "display-message", "-p", "#{version}")
	if err != nil || strings.TrimSpace(string(version)) != nativeContextVerifiedTmuxVersion {
		return ports.RuntimeHandle{}, fmt.Errorf("exclusive native context requires verified tmux %s: %w", nativeContextVerifiedTmuxVersion, ports.ErrRuntimeProbeInconclusive)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	marker := hex.EncodeToString(nonce[:])
	if err := runPane(ctx, cfg, r.shell, func(command string) error {
		out, err := r.runOnSocket(ctx, socket, nativeContextCreateArgs(id, cfg.WorkspacePath, command, marker)...)
		if err != nil {
			return err
		}
		return verifyNativeContextCreateReceipt(out, id, cfg.WorkspacePath, marker)
	}); err != nil {
		return ports.RuntimeHandle{}, tmuxPossibleCreateFailure(fmt.Errorf("exclusive native context creation: %w", err), ports.RuntimeHandle{ID: id}, ports.RuntimeCleanupNotAttempted)
	}
	r.rememberSessionSocket(id, socket)
	return ports.RuntimeHandle{ID: id}, nil
}

const nativeContextCreateMarker = "AO_NATIVE_CONTEXT_CREATE"
const nativeContextVerifiedTmuxVersion = "3.6b"

var nativeContextSessionID = regexp.MustCompile(`^\$\d+$`)

// tmux 3.6b detached new-session does not update the queue's default target.
// A duplicate aborts the same command group. After its new-session hook, the
// synchronous if-shell -F checks the exact target AND a random session-local
// marker before inserting the immediate option command; cmdq_next has no event
// yield between the successful condition and that synchronous mutation. The
// second receipt also detects an after-set-option hook undoing the safety guard.
// Source: tmux 3.6b cmd-new-session.c, cmd-if-shell.c, cmd-queue.c, format.c.
func nativeContextCreateArgs(id, cwd, command, marker string) []string {
	target := "=" + id + ":"
	args := newSessionArgs(id, cwd, "/bin/sh", command)
	args = slices.Insert(args, 2, "-e", nativeContextCreateMarker+"="+marker)
	condition := "#{&&:#{==:#{version}," + nativeContextVerifiedTmuxVersion + "},#{&&:#{==:#{session_name}," + id + "},#{==:#{" + nativeContextCreateMarker + "}," + marker + "}}}"
	set := "set-option -t " + target + " detach-on-destroy on"
	format := "#{" + nativeContextCreateMarker + "}\t#{session_name}\t#{session_id}\t#{detach-on-destroy}\t#{pane_current_path}\t#{version}"
	return append(args, ";", "if-shell", "-F", "-t", target, condition, set, ";", "display-message", "-p", "-t", target, format)
}

func verifyNativeContextCreateReceipt(out []byte, id, cwd, marker string) error {
	fields := strings.Split(strings.TrimSuffix(string(out), "\n"), "\t")
	if len(fields) != 6 || fields[5] != nativeContextVerifiedTmuxVersion || fields[0] != marker || fields[1] != id || !nativeContextSessionID.MatchString(fields[2]) || fields[3] != "on" || strings.ContainsAny(fields[4], "\r\n\x00") || !sameDirectory(fields[4], cwd) {
		return ports.ErrRuntimeProbeInconclusive
	}
	return nil
}
