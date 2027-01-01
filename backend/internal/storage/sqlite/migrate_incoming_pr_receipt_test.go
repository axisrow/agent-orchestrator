package sqlite

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestIncomingPRReceiptUpgradeQuietObservation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	version := migrationVersion(t, "incoming_pr_receipt.sql")
	db := openMigratedDatabaseCopyAt(t, dir, version-1, pragmas)
	opened := time.Date(2026, 8, 1, 2, 3, 4, 123, time.UTC)
	due := opened.Add(domain.IncomingPRDecisionWindow)
	seen := due.Add(time.Hour)
	const known = "https://github.com/acme/repo/pull/42"
	const unknown = "https://github.com/acme/repo/pull/43"
	const future = "https://github.com/acme/repo/pull/44"
	if _, err := db.Exec(`INSERT INTO projects (id, path, registered_at) VALUES ('proj', '/synthetic/project', CURRENT_TIMESTAMP);
INSERT INTO sessions (id, project_id, num, activity_last_at, created_at, updated_at)
 VALUES ('session', 'proj', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		url    string
		number int
		opened any
	}{
		{known, 42, opened}, {unknown, 43, nil}, {future, 44, seen.Add(time.Hour)},
	} {
		if _, err := db.Exec(`INSERT INTO pr (url, session_id, number, pr_state, created_at_provider, updated_at, observed_at)
 VALUES (?, 'session', ?, 'open', ?, ?, ?)`, row.url, row.number, row.opened, opened, opened); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, ok, err := s.IncomingPRStatus(ctx, known, seen); err != nil || ok {
		t.Fatalf("receipt already initialized before quiet observation: %v %v", ok, err)
	}
	// This is the exact freshness-only path the unchanged SCM observer uses.
	for _, url := range []string{known, unknown, future, "https://github.com/acme/repo/pull/45"} {
		if err := s.TouchPRSeen(ctx, url, seen); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at time.Time) {
		t.Helper()
		got, ok, err := s.IncomingPRStatus(ctx, known, at)
		if err != nil || !ok || !got.Deadline.Equal(due) || !got.Overdue || got.Report != (domain.IncomingPRReport{}) {
			t.Fatalf("receipt: %+v, found=%v err=%v; want original deadline %v", got, ok, err, due)
		}
		for _, url := range []string{unknown, future} {
			if _, ok, err := s.IncomingPRStatus(ctx, url, at); err != nil || ok {
				t.Fatalf("invented receipt for %s: %v %v", url, ok, err)
			}
		}
	}
	check(seen)
	if err := s.TouchPRSeen(ctx, known, seen.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	pr, ok, err := s.GetPR(ctx, known)
	if err != nil || !ok || !pr.LastSeenAt.Equal(seen.Add(time.Minute)) {
		t.Fatalf("freshness cursor: %+v, found=%v err=%v", pr, ok, err)
	}
	check(seen.Add(time.Minute))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	check(seen.Add(time.Minute))
	// A future provider timestamp must remain unknown even after the clock
	// passes it; only a corrected provider observation can establish opening.
	if err := s.TouchPRSeen(ctx, future, seen.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.IncomingPRStatus(ctx, future, seen.Add(2*time.Hour)); err != nil || ok {
		t.Fatalf("future opening became valid without corrected evidence: %v %v", ok, err)
	}
}
