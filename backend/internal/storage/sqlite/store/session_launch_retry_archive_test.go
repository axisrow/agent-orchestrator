package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestLaunchRetryArchiveIntentPersistsAndRejectsLateWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	seedProject(t, s, "mer")
	rec := sampleRecord("mer")
	rec.Mode, rec.Activity.State = domain.SessionModeTUI, domain.ActivityExited
	created, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	retryAt := now.Add(time.Second)
	pending := &domain.SessionProvisionAttempts{Attempts: 2, Limit: 3, LastError: "timeout", NextRetryAt: &retryAt}
	if applied, err := s.SetSessionProvisionAttemptsUnlessArchived(ctx, created.ID, pending, now); err != nil || !applied {
		t.Fatalf("schedule: %v %v", applied, err)
	}
	if err := s.RequestSessionLaunchRetryArchive(ctx, created.ID, 3, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RequestSessionLaunchRetryArchive(ctx, created.ID, 3, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []*domain.SessionProvisionAttempts{pending, nil} {
		if applied, err := s.SetSessionProvisionAttemptsUnlessArchived(ctx, created.ID, stale, now); err != nil || applied {
			t.Fatalf("late write applied=%v err=%v", applied, err)
		}
	}
	// Close and reopen the same database, not just another manager over the
	// same live store; the stop intent must outlive a daemon process.
	old := s
	s = nil
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetSession(ctx, created.ID)
	if err != nil || !ok || got.IsTerminated || got.ProvisionAttempts == nil {
		t.Fatalf("readback: %v %v %+v", ok, err, got)
	}
	a := got.ProvisionAttempts
	if !a.ArchiveRequested || !a.Done || a.Attempts != 2 || a.Limit != 3 || a.NextRetryAt != nil || a.LastError != "timeout" {
		t.Fatalf("archive state: %+v", a)
	}
	if candidates, err := s.ListLaunchRetryCandidates(ctx); err != nil || len(candidates) != 0 {
		t.Fatalf("archived intent in sweep %v %v", candidates, err)
	}
	if err := s.SetSessionProvisionAttempts(ctx, created.ID, nil, now); err != nil {
		t.Fatal(err)
	}
	if candidates, err := s.ListLaunchRetryCandidates(ctx); err != nil || len(candidates) != 1 || candidates[0] != created.ID {
		t.Fatalf("manual clear must enable retry %v %v", candidates, err)
	}
}

func TestCodexLaunchEvidenceSurvivesReopen(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	seedProject(t, s, "mer")
	rec := sampleRecord("mer")
	rec.Harness, rec.Mode = domain.HarnessCodex, domain.SessionModeTUI
	rec.Metadata.RuntimeLaunchID = "third"
	created, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	a := &domain.SessionProvisionAttempts{SourceLaunchID: "second", Attempts: 3, Limit: 3}
	if err := s.SetSessionProvisionAttempts(ctx, created.ID, a, time.Now()); err != nil {
		t.Fatal(err)
	}
	row, ok, err := s.GetSession(ctx, created.ID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	row.Activity.State = domain.ActivityExited
	row.Metadata.CodexActivityFacts = `{"launchId":"third","exitCode":23}`
	if applied, err := s.UpdateSessionFromActivitySignal(ctx, row, row.Revision); err != nil || !applied {
		t.Fatalf("exit: %v %v", applied, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	row, ok, err = s.GetSession(ctx, created.ID)
	if err != nil || !ok || row.ProvisionAttempts == nil || *row.ProvisionAttempts != *a {
		t.Fatalf("reservation: %+v %v", row.ProvisionAttempts, err)
	}
	if pending, code := row.CodexLaunchEvidence(); !pending || code == nil || *code != 23 || row.Activity.State != domain.ActivityExited {
		t.Fatal("lost generation or exit evidence")
	}
}
