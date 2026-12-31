package sessionmanager

// Selective port of upstream OrchestratorInc/agent-orchestrator PR #10008.
// Preserve crash intent before startup health turns an absent terminal into a
// deliberately released launch. The existing bounded launch supervisor owns
// the attempt; this file does not create another restart loop.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const interruptedRecoveryWindow = 24 * time.Hour

type interruptedRecoveryIntent struct {
	CreatedAt      time.Time
	LaunchID       string
	LastActivityAt time.Time
}

func (m *Manager) interruptedRecoveryPath(id domain.SessionID) string {
	name := string(id)
	if m.dataDir == "" || name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return ""
	}
	return filepath.Join(m.dataDir, "startup-interrupted", name)
}

func (m *Manager) noteInterruptedTerminalRecovery(rec domain.SessionRecord) error {
	// A worker that exited before shutdown can already own a retry. Keep
	// that reservation eligible when startup records the absent terminal
	// as released for the reaper. A deliberate release still wins below.
	reserved := rec.Activity.State == domain.ActivityExited && launchReservationOpen(rec.ProvisionAttempts)
	path := m.interruptedRecoveryPath(rec.ID)
	if path == "" || rec.IsTerminated || rec.IsTaskPreparation || rec.HibernatedAt != nil || launchRetryArchiveRequested(rec) ||
		rec.Kind != domain.KindWorker && rec.Kind != domain.KindOrchestrator ||
		(rec.Activity.State != domain.ActivityActive && !reserved) || rec.Activity.LastActivityAt.IsZero() ||
		m.clock().Sub(rec.Activity.LastActivityAt) > interruptedRecoveryWindow ||
		rec.CreatedAt.IsZero() || rec.Metadata.RuntimeLaunchID == "" ||
		rec.Metadata.RuntimeReleasedLaunchID == rec.Metadata.RuntimeLaunchID ||
		rec.Metadata.AgentSessionID == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Do not refresh an existing intent's age.
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	b, err := json.Marshal(interruptedRecoveryIntent{rec.CreatedAt, rec.Metadata.RuntimeLaunchID, rec.Activity.LastActivityAt})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".intent-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (m *Manager) interruptedRecovery(rec domain.SessionRecord) bool {
	path := m.interruptedRecoveryPath(rec.ID)
	if path == "" {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var i interruptedRecoveryIntent
	if json.Unmarshal(b, &i) != nil || i.CreatedAt.IsZero() || !i.CreatedAt.Equal(rec.CreatedAt) ||
		i.LaunchID == "" || i.LaunchID != rec.Metadata.RuntimeLaunchID ||
		i.LastActivityAt.IsZero() || m.clock().Sub(i.LastActivityAt) > interruptedRecoveryWindow ||
		rec.IsTerminated || rec.IsTaskPreparation || rec.HibernatedAt != nil || launchRetryArchiveRequested(rec) ||
		rec.Activity.State != domain.ActivityExited || !rec.RuntimeReleased() ||
		domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeTUI ||
		rec.Metadata.AgentSessionID == "" {
		return false
	}
	// A probe that has not settled must never allow a new provider.
	select {
	case <-m.startupBackgroundReconcileDone:
	default:
		return false
	}
	return m.SessionStatusReadiness(rec) == "ready"
}

func (m *Manager) interruptedRecoveryIDs() []domain.SessionID {
	if m.dataDir == "" {
		return nil
	}
	select {
	case <-m.startupBackgroundReconcileDone:
	default:
		return nil
	}
	dir := filepath.Join(m.dataDir, "startup-interrupted")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var ids []domain.SessionID
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && m.clock().Sub(info.ModTime()) > interruptedRecoveryWindow {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
			continue
		}
		id := domain.SessionID(entry.Name())
		if !entry.IsDir() && m.interruptedRecoveryPath(id) != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (m *Manager) clearInterruptedRecovery(id domain.SessionID) error {
	path := m.interruptedRecoveryPath(id)
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (m *Manager) launchRetryEligibleWithRecovery(rec domain.SessionRecord) bool {
	if m.interruptedRecovery(rec) {
		// A startup-owned release differs from manual stop. Every other
		// eligibility test (mode, kind, terminal state, etc.) is unchanged.
		rec.Metadata.RuntimeReleasedLaunchID = ""
	}
	return launchRetryEligible(rec)
}
