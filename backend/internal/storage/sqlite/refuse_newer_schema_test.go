package sqlite_test

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestOpenRefusesDatabaseMigratedByNewerAO(t *testing.T) {
	dataDir := t.TempDir()
	sqlitetest.MustCreateNewerSchemaAt(t, dataDir)
	before := refuseNewerSchemaLedger(t, dataDir)

	// The refusal only reads: a refused database is left exactly as found, and
	// the next open refuses it again.
	for range 2 {
		_, err := sqlite.Open(dataDir)
		if !errors.Is(err, sqlite.ErrSchemaNewer) {
			t.Fatalf("Open error = %v, want ErrSchemaNewer", err)
		}
		if after := refuseNewerSchemaLedger(t, dataDir); !slices.Equal(before, after) {
			t.Fatalf("a refused database changed: ledger %v, want %v", after, before)
		}
	}
}

// A ledger row that records a rolled-back migration (is_applied = 0) is not an
// applied version, so it does not make the database newer than this build.
func TestOpenIgnoresRolledBackNewerVersion(t *testing.T) {
	dataDir := t.TempDir()
	if err := sqlitetest.MustOpenAt(t, dataDir).Close(); err != nil {
		t.Fatalf("close migrated database: %v", err)
	}
	db := refuseNewerSchemaRawDB(t, dataDir)
	if _, err := db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 0)`, sqlitetest.NewerSchemaVersion); err != nil {
		t.Fatalf("record rolled-back newer migration: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}
	store, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// AO_ALLOW_NEWER_SCHEMA is the developer escape hatch: with it, a database a
// newer AO migrated opens anyway.
func TestOpenWithSchemaPolicyAllowsANewerDatabase(t *testing.T) {
	dataDir := t.TempDir()
	sqlitetest.MustCreateNewerSchemaAt(t, dataDir)
	store, err := sqlite.OpenWithSchemaPolicy(dataDir, true)
	if err != nil {
		t.Fatalf("OpenWithSchemaPolicy: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func refuseNewerSchemaRawDB(t *testing.T, dataDir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	return db
}

// refuseNewerSchemaLedger returns every migration ledger row, in insertion order.
func refuseNewerSchemaLedger(t *testing.T, dataDir string) []string {
	t.Helper()
	db := refuseNewerSchemaRawDB(t, dataDir)
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT id, version_id, is_applied FROM goose_db_version ORDER BY id`)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ledger []string
	for rows.Next() {
		var id, version, applied int64
		if err := rows.Scan(&id, &version, &applied); err != nil {
			t.Fatalf("scan ledger: %v", err)
		}
		ledger = append(ledger, fmt.Sprintf("%d:%d:%d", id, version, applied))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	return ledger
}
