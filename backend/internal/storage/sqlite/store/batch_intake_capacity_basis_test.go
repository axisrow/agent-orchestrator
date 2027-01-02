package store

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// Minimal disposable tables with the exact existing session CDC insert
// (0001, project_id nullable per 0140), update (0024) and revision (0144)
// triggers. No live AO database or new manual writer is used.
const runOccupancyFixtureSQL = `CREATE TABLE projects(id TEXT PRIMARY KEY);
INSERT INTO projects VALUES('p');
CREATE TABLE sessions(
 id TEXT PRIMARY KEY,project_id TEXT REFERENCES projects(id),kind TEXT NOT NULL,
 is_terminated INTEGER NOT NULL,activity_state TEXT NOT NULL,updated_at TEXT NOT NULL,
 first_signal_at TEXT,preview_url TEXT NOT NULL DEFAULT '',preview_revision TEXT NOT NULL DEFAULT '',
 display_name TEXT NOT NULL DEFAULT '',revision INTEGER NOT NULL DEFAULT 0,
 runtime_launch_id TEXT NOT NULL DEFAULT '',controller_generation TEXT NOT NULL DEFAULT '',
 client_request_id TEXT UNIQUE);
CREATE TABLE batch_intake_items(id TEXT PRIMARY KEY,status TEXT,attempt_count INTEGER,session_id TEXT,spawn_client_request_id TEXT,prompt TEXT);
INSERT INTO batch_intake_items VALUES('b1','pending',0,NULL,'batch-request','private prompt');
CREATE TABLE change_log (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id TEXT REFERENCES projects (id),
    session_id TEXT REFERENCES sessions (id),
    event_type TEXT NOT NULL
        CHECK (event_type IN ('session_created', 'session_updated', 'pr_created', 'pr_updated', 'pr_check_recorded')),
    payload    TEXT NOT NULL CHECK (json_valid(payload)),
    created_at TIMESTAMP NOT NULL DEFAULT (datetime('now'))
);
CREATE TRIGGER sessions_cdc_insert
AFTER INSERT ON sessions
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES (NEW.project_id, NEW.id, 'session_created',
        json_object('id', NEW.id, 'activity', NEW.activity_state, 'isTerminated', json(CASE WHEN NEW.is_terminated THEN 'true' ELSE 'false' END)),
        NEW.updated_at);
END;
CREATE TRIGGER sessions_cdc_update
AFTER UPDATE ON sessions
WHEN OLD.activity_state <> NEW.activity_state
    OR OLD.is_terminated <> NEW.is_terminated
    OR (OLD.first_signal_at IS NULL AND NEW.first_signal_at IS NOT NULL)
    OR OLD.preview_url <> NEW.preview_url
    OR OLD.preview_revision <> NEW.preview_revision
    OR OLD.display_name <> NEW.display_name
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES (NEW.project_id, NEW.id, 'session_updated',
        json_object('id', NEW.id, 'activity', NEW.activity_state, 'isTerminated', json(CASE WHEN NEW.is_terminated THEN 'true' ELSE 'false' END), 'previewUrl', NEW.preview_url, 'previewRevision', NEW.preview_revision),
        NEW.updated_at);
END;
CREATE TRIGGER sessions_revision_update
AFTER UPDATE ON sessions
WHEN NEW.revision = OLD.revision
BEGIN
    UPDATE sessions SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;
`

func newOccupancyBasisDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(t.Context(), runOccupancyFixtureSQL); err != nil {
		t.Fatal(err)
	}
	return db
}
func occupancyBasis(t *testing.T, db *sql.DB) batchRunOccupancyBasis {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	basis, err := readBatchRunOccupancyBasis(t.Context(), tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return basis
}
func occupancyExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}
func occupancyManual(t *testing.T, db *sql.DB, id, request string, project any) {
	t.Helper()
	// Models the existing seed writer's fresh-vs-replay result.
	occupancyExec(t, db, `INSERT INTO sessions(id,project_id,kind,is_terminated,activity_state,updated_at,client_request_id)
 VALUES (?,?,'worker',0,'idle','2027-01-02T00:00:00Z',?) ON CONFLICT(client_request_id) DO NOTHING`, id, project, request)
}

func TestBatchRunOccupancyExistingManualSeedReplayAndABA(t *testing.T) {
	db := newOccupancyBasisDB(t)
	before := occupancyBasis(t, db)
	occupancyManual(t, db, "manual", "request", "p")
	after := occupancyBasis(t, db)
	if after.CDCSequence != before.CDCSequence+1 || after.Floor != 1 || after.Digest == before.Digest {
		t.Fatalf("manual mutation invisible: %+v %+v", before, after)
	}
	occupancyManual(t, db, "replay", "request", "p")
	if got := occupancyBasis(t, db); got != after {
		t.Fatalf("replay changed basis: %+v", got)
	}
	// Existing DeleteSession/retention removes event rows, not their
	// AUTOINCREMENT high water. The same membership must not be a new basis.
	occupancyExec(t, db, "DELETE FROM change_log WHERE session_id='manual'")
	occupancyExec(t, db, "DELETE FROM sessions WHERE id='manual'")
	aba := occupancyBasis(t, db)
	if aba.Floor != before.Floor || aba.Digest != before.Digest || aba.CDCSequence <= before.CDCSequence {
		t.Fatalf("ABA not fenced: %+v %+v", before, aba)
	}
	var maxSeq int64
	if err := db.QueryRowContext(t.Context(), "SELECT COALESCE(MAX(seq),0) FROM change_log").Scan(&maxSeq); err != nil || maxSeq != 0 {
		t.Fatalf("fixture CDC pruning: %d %v", maxSeq, err)
	}
	occupancyManual(t, db, "standalone", "standalone-request", nil)
	if standalone := occupancyBasis(t, db); standalone.Floor != 1 || standalone.CDCSequence <= aba.CDCSequence {
		t.Fatalf("standalone invisible: %+v", standalone)
	}
}

func TestBatchRunOccupancyRevisionAndLeaseAttemptFence(t *testing.T) {
	db := newOccupancyBasisDB(t)
	occupancyManual(t, db, "manual", "request", "p")
	before := occupancyBasis(t, db)
	occupancyExec(t, db, "UPDATE sessions SET runtime_launch_id='new-generation' WHERE id='manual'")
	after := occupancyBasis(t, db)
	if after.CDCSequence != before.CDCSequence || after.Floor != before.Floor || after.Digest == before.Digest {
		t.Fatalf("revision-only identity change invisible: %+v %+v", before, after)
	}
	occupancyExec(t, db, "UPDATE batch_intake_items SET status='claimed',attempt_count=attempt_count+1 WHERE id='b1'")
	claimed := occupancyBasis(t, db)
	if claimed.Floor != 2 {
		t.Fatalf("unlinked claim lost floor: %+v", claimed)
	}
	occupancyExec(t, db, "UPDATE batch_intake_items SET session_id='manual' WHERE id='b1'")
	linked := occupancyBasis(t, db)
	if linked.Floor != 1 || linked.Digest == claimed.Digest {
		t.Fatalf("linked row double counted or not fenced: %+v", linked)
	}
	occupancyExec(t, db, "UPDATE batch_intake_items SET status='pending',session_id=NULL WHERE id='b1'")
	released := occupancyBasis(t, db)
	if released.Floor != after.Floor || released.CDCSequence != after.CDCSequence || released.Digest == after.Digest {
		t.Fatalf("claim/release ABA invisible: %+v %+v", after, released)
	}
}

func TestBatchRunOccupancyCompactReadOnlyAndMalformed(t *testing.T) {
	db := newOccupancyBasisDB(t)
	var changes int64
	if err := db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&changes); err != nil {
		t.Fatal(err)
	}
	before := occupancyBasis(t, db)
	if got := occupancyBasis(t, db); got != before {
		t.Fatalf("unchanged basis unstable: %+v", got)
	}
	var after int64
	if err := db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&after); err != nil || after != changes {
		t.Fatalf("read mutated DB: %d %d %v", changes, after, err)
	}
	occupancyExec(t, db, "UPDATE batch_intake_items SET prompt='different private prompt' WHERE id='b1'")
	if got := occupancyBasis(t, db); got != before {
		t.Fatalf("basis depends on prompt: %+v", got)
	}
	occupancyExec(t, db, "UPDATE batch_intake_items SET spawn_client_request_id='' WHERE id='b1'")
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := readBatchRunOccupancyBasis(t.Context(), tx); err == nil {
		t.Fatal("malformed occupancy identity accepted")
	}
}
