package sessionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A fake provider with persisted native decisions and one completed action.
// This models a new daemon reading the same provider-owned history after a
// reboot; it does not start a real provider or replay any action.
type nativeContextFixtureAgent struct {
	fakeAgent
	historyFile                string
	chosen                     string
	exists                     bool
	probeErr                   error
	launches, restores         int
	restoredID, restoredPrompt string
}

type nativeContextFixture struct {
	ID               string   `json:"id"`
	Decision         string   `json:"decision"`
	CompletedActions []string `json:"completedActions"`
}

func (a *nativeContextFixtureAgent) NativeConversationExists(_ context.Context, ref ports.SessionRef, id string, _ map[string]string) (bool, error) {
	if a.probeErr != nil || !a.exists {
		return false, a.probeErr
	}
	b, err := os.ReadFile(a.historyFile)
	if err != nil {
		return false, err
	}
	var f nativeContextFixture
	if err := json.Unmarshal(b, &f); err != nil {
		return false, err
	}
	return f.ID == id && ref.Metadata[ports.MetadataKeyAgentSessionID] == id && f.Decision == "keep prior decision" && reflect.DeepEqual(f.CompletedActions, []string{"action-already-completed"}), nil
}
func (a *nativeContextFixtureAgent) GetLaunchCommand(context.Context, ports.LaunchConfig) ([]string, error) {
	a.launches++
	return []string{"fresh"}, nil
}
func (a *nativeContextFixtureAgent) GetRestoreCommand(ctx context.Context, cfg ports.RestoreConfig) ([]string, bool, error) {
	argv, _, ok, err := a.GetRestoreCommandWithSessionID(ctx, cfg)
	return argv, ok, err
}
func (a *nativeContextFixtureAgent) GetRestoreCommandWithSessionID(_ context.Context, cfg ports.RestoreConfig) ([]string, string, bool, error) {
	a.restores++
	a.restoredID = cfg.Session.Metadata[ports.MetadataKeyAgentSessionID]
	a.restoredPrompt = cfg.Prompt
	chosen := a.chosen
	if chosen == "" {
		chosen = a.restoredID
	}
	return []string{"resume", chosen}, chosen, true, nil
}

func newNativeContextFixture(t *testing.T, agent ports.Agent, rt runtimeController) (*Manager, *fakeStore) {
	t.Helper()
	m, st, _ := newExitedResumeManager(t, rt, agent)
	old := st.sessions["mer-1"]
	old.CreatedAt = time.Now().Add(-time.Hour)
	old.Mode = domain.SessionModeTUI
	old.ProvisionState = domain.SessionProvisionReady
	old.Metadata.AgentSessionIDLaunchID = old.Metadata.RuntimeLaunchID
	old.Metadata.RuntimeReleasedLaunchID = old.Metadata.RuntimeLaunchID
	old.Metadata.Prompt = "original task must not be replayed"
	// Simulate persistence through restart, not an already-live controller.
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var recovered domain.SessionRecord
	if err := json.Unmarshal(raw, &recovered); err != nil {
		t.Fatal(err)
	}
	// SessionRecord hides this storage-only binding from its API JSON; preserve
	// the durable metadata as the actual store loader does, not JSON projection.
	recovered.Metadata = old.Metadata
	st.sessions[old.ID] = recovered
	m.startupBackgroundReconcileOnce.Do(func() { close(m.startupBackgroundReconcileDone) })
	return m, st
}

// The adapter boundary is exclusive: a same-name pane that exists at this
// instant must win, including one created after the manager's final probe.
type exclusiveContextFixtureRuntime struct {
	*fakeRestartRuntime
	beforeExclusive func()
	failure         error
	attempts        int
}

func (r *exclusiveContextFixtureRuntime) CreateNativeContextIfAbsent(ctx context.Context, ref ports.FencedRuntimeRef, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	r.attempts++
	if r.beforeExclusive != nil {
		r.beforeExclusive()
	}
	if r.failure != nil {
		return ports.RuntimeHandle{}, r.failure
	}
	if r.aliveByHandle[ref.Handle.ID] {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	return r.Create(ctx, cfg)
}

func TestNativeContextResumeSameHistoryOnce(t *testing.T) {
	history := filepath.Join(t.TempDir(), "native-history.json")
	original := []byte(`{"id":"agent-x","decision":"keep prior decision","completedActions":["action-already-completed"]}`)
	if err := os.WriteFile(history, original, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &nativeContextFixtureAgent{historyFile: history, exists: true}
	rt := &exclusiveContextFixtureRuntime{fakeRestartRuntime: &fakeRestartRuntime{fakeRuntime: &fakeRuntime{}}}
	m, st := newNativeContextFixture(t, a, rt)
	result, err := m.ResumeAgentNativeContext(t.Context(), "mer-1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Mode != RestoreModeNative || a.launches != 0 || a.restores != 1 || a.restoredID != "agent-x" || a.restoredPrompt != "" || rt.created != 1 || rt.restarted != 0 || !reflect.DeepEqual(rt.lastCfg.Argv, []string{"resume", "agent-x"}) {
		t.Fatal("not a single native context resume")
	}
	got := st.sessions["mer-1"]
	if got.Metadata.AgentSessionID != "agent-x" || got.Metadata.AgentSessionIDLaunchID != "launch-new" || got.Metadata.Prompt != "original task must not be replayed" {
		t.Fatal("durable native identity or original saved task changed")
	}
	if _, err := m.ResumeAgentNativeContext(t.Context(), "mer-1"); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("duplicate resume: %v", err)
	}
	b, err := os.ReadFile(history)
	if err != nil || !reflect.DeepEqual(b, original) || rt.created != 1 || rt.restarted != 0 || a.launches != 0 || a.restores != 1 {
		t.Fatal("native context/action journal changed or replayed")
	}
}

func TestNativeContextResumeRejectsUnprovenSource(t *testing.T) {
	for _, name := range []string{"missing-probe", "missing-history", "probe-error", "changed-native-id", "stale-binding", "missing-id", "unknown-runtime", "live-runtime", "direct-registry-unproven", "archive-pending", "terminated", "not-exited", "not-ready", "unreleased", "pending-retry", "reserved-retry"} {
		t.Run(name, func(t *testing.T) {
			a := &nativeContextFixtureAgent{exists: true, historyFile: filepath.Join(t.TempDir(), "native-history.json")}
			if err := os.WriteFile(a.historyFile, []byte(`{"id":"agent-x","decision":"keep prior decision","completedActions":["action-already-completed"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var agent ports.Agent = a
			if name == "missing-probe" {
				agent = fakeAgent{}
			}
			rt := &exclusiveContextFixtureRuntime{fakeRestartRuntime: &fakeRestartRuntime{fakeRuntime: &fakeRuntime{}}}
			m, st := newNativeContextFixture(t, agent, rt)
			rec := st.sessions["mer-1"]
			switch name {
			case "missing-history":
				a.exists = false
			case "probe-error":
				a.probeErr = errors.New("fixture unknown history")
			case "changed-native-id":
				a.chosen = "other-conversation"
			case "stale-binding":
				rec.Metadata.AgentSessionIDLaunchID = "previous-launch"
			case "missing-id":
				rec.Metadata.AgentSessionID = ""
			case "unknown-runtime":
				rt.fencedResult = ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonRegistryUnreadable}
			case "live-runtime":
				rt.fencedResult = ports.FencedProbeResult{Liveness: ports.FencedAlive, Reason: ports.FencedReasonExactMatch}
			case "direct-registry-unproven":
				rec.Metadata.RuntimeHandleID = "ptyhost-v1:mer-1"
			case "archive-pending":
				rec.ProvisionAttempts = &domain.SessionProvisionAttempts{ArchiveRequested: true, Done: true, Limit: launchRetryLimit}
			case "terminated":
				rec.IsTerminated = true
			case "not-exited":
				rec.Activity.State = domain.ActivityIdle
			case "not-ready":
				m.beginStatusRecovery(rec.ID)
			case "unreleased":
				rec.Metadata.RuntimeReleasedLaunchID = ""
			case "pending-retry":
				claim := m.claimLaunchAttempt(rec.ID, 1)
				if claim == nil {
					t.Fatal("missing automatic retry claim")
				}
				t.Cleanup(func() { m.releaseLaunchAttempt(claim) })
			case "reserved-retry":
				rec.ProvisionAttempts = &domain.SessionProvisionAttempts{Attempts: 1, Limit: launchRetryLimit}
			}
			st.sessions[rec.ID] = rec
			if _, err := m.ResumeAgentNativeContext(t.Context(), rec.ID); !errors.Is(err, ErrNotResumable) {
				t.Fatalf("want fail-closed, got %v", err)
			}
			if rt.created != 0 || rt.restarted != 0 || rt.destroyed != 0 || a.launches != 0 {
				t.Fatal("unproven native context attempted runtime work or fresh launch")
			}
			if got := st.sessions[rec.ID]; got.Metadata.AgentSessionID != rec.Metadata.AgentSessionID || got.IsTerminated != rec.IsTerminated {
				t.Fatal("unproven context changed durable identity or termination")
			}
		})
	}
}

// A successful create restores tmux availability, exactly as restarting its
// infrastructure does after a cold boot.
type coldTmuxFixtureRuntime struct{ *fakeRestartRuntime }

func (r *coldTmuxFixtureRuntime) Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	handle, err := r.fakeRestartRuntime.Create(ctx, cfg)
	if err == nil {
		r.aliveErr = nil
	}
	return handle, err
}

// A cold tmux boot loses the server socket. Existing startup considers the
// ErrRuntimeUnavailable outcome absent, while the strict fenced probe reports
// unknown. Do not silently give the automatic startup caller the new explicit
// action's stricter contract or consume its retry budget on that discrepancy.
func TestNativeContextDoesNotChangeColdTmuxStartupRecovery(t *testing.T) {
	history := filepath.Join(t.TempDir(), "native-history.json")
	if err := os.WriteFile(history, []byte(`{"id":"agent-x","decision":"keep prior decision","completedActions":["action-already-completed"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := &nativeContextFixtureAgent{historyFile: history, exists: true}
	rt := &coldTmuxFixtureRuntime{&fakeRestartRuntime{fakeRuntime: &fakeRuntime{aliveErr: ports.ErrRuntimeUnavailable}}}
	m, st := newNativeContextFixture(t, agent, rt)
	rec := st.sessions["mer-1"]
	before := rec
	before.Activity.State = domain.ActivityActive
	before.Activity.LastActivityAt = m.clock()
	before.Metadata.RuntimeReleasedLaunchID = ""
	if err := m.noteInterruptedTerminalRecovery(before); err != nil {
		t.Fatal(err)
	}
	rec.Activity.LastActivityAt = before.Activity.LastActivityAt
	st.sessions[rec.ID] = rec
	if !m.interruptedRecovery(rec) {
		t.Fatal("fixture did not record startup recovery intent")
	}
	probe := rt.ProbeFencedRuntime(t.Context(), ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: rec.Metadata.RuntimeHandleID}, SessionID: rec.ID, Generation: rec.Metadata.RuntimeLaunchID})
	if probe.Liveness != ports.FencedUnknown || probe.Reason != ports.FencedReasonProbeFailed {
		t.Fatalf("cold tmux fence: %+v", probe)
	}
	claim := m.claimLaunchAttempt(rec.ID, 1)
	if claim == nil {
		t.Fatal("missing automatic retry claim")
	}
	defer m.releaseLaunchAttempt(claim)
	result, err := m.resumeWithLaunchRetry(t.Context(), claim, 1, true)
	if err != nil {
		t.Fatalf("existing startup retry rejected: %v", err)
	}
	if result.Mode != RestoreModeNative || rt.created != 1 || rt.restarted != 0 || agent.launches != 0 || agent.restores != 1 {
		t.Fatalf("startup did not restore native conversation once: mode=%s created=%d restarted=%d launches=%d restores=%d", result.Mode, rt.created, rt.restarted, agent.launches, agent.restores)
	}
}

func TestNativeContextExclusiveCreateNeverReplacesForeignPane(t *testing.T) {
	for _, name := range []string{"preexisting", "appears-at-boundary", "uncertain-create", "unsupported"} {
		t.Run(name, func(t *testing.T) {
			history := filepath.Join(t.TempDir(), "history.json")
			if err := os.WriteFile(history, []byte(`{"id":"agent-x","decision":"keep prior decision","completedActions":["action-already-completed"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			a := &nativeContextFixtureAgent{historyFile: history, exists: true}
			base := &fakeRestartRuntime{fakeRuntime: &fakeRuntime{aliveByHandle: map[string]bool{}}}
			r := &exclusiveContextFixtureRuntime{fakeRestartRuntime: base}
			var runtime runtimeController = r
			if name == "unsupported" {
				runtime = base
			}
			m, st := newNativeContextFixture(t, a, runtime)
			rec := st.sessions["mer-1"]
			switch name {
			case "preexisting":
				base.aliveByHandle[rec.Metadata.RuntimeHandleID] = true
			case "appears-at-boundary":
				r.beforeExclusive = func() { base.aliveByHandle[rec.Metadata.RuntimeHandleID] = true }
			case "uncertain-create":
				r.failure = context.DeadlineExceeded
			}
			if _, err := m.ResumeAgentNativeContext(t.Context(), rec.ID); err == nil {
				t.Fatal("unconfirmed exclusive create reported success")
			}
			if base.created != 0 || base.restarted != 0 || base.destroyed != 0 || a.launches != 0 {
				t.Fatal("unsafe runtime creation/replacement/cleanup")
			}
			if name == "appears-at-boundary" || name == "preexisting" {
				if !base.aliveByHandle[rec.Metadata.RuntimeHandleID] {
					t.Fatal("foreign pane removed")
				}
			}
			if got := st.sessions[rec.ID]; got.Metadata.RuntimeLaunchID != rec.Metadata.RuntimeLaunchID || got.Metadata.AgentSessionID != rec.Metadata.AgentSessionID {
				t.Fatal("old generation replaced despite failed exclusive create")
			}
		})
	}
}
