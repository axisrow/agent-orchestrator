package sqlite

import (
	"strings"
	"testing"
	"time"
)

// migrationVersion resolves a migration's current version by name suffix, so
// renumbering a file cannot strand this test's up/down targets below the
// migration under test — that is exactly how this test went red (the lookup
// migration moved above the previously hardcoded upTo target during the
// 2026-10 sync settle).
func migrationVersion(t *testing.T, suffix string) int64 {
	t.Helper()
	all, err := loadMigrations(migrationsFS)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		if strings.Contains(m.name, suffix) {
			return m.version
		}
	}
	t.Fatalf("migration with suffix %q not found", suffix)
	return 0
}

func TestReviewRunCurrentHeadLookupIndex(t *testing.T) {
	db := openMigratedTestDB(t)
	assertLookup := func() {
		t.Helper()
		if !indexColumnsMatch(db, "idx_review_run_current_head_lookup", []string{
			"session_id", "pr_url", "target_sha", "harness", "created_at", "id",
		}) {
			t.Fatal("missing current-head review lookup index")
		}
		// Completed runs must be searchable too; the running-only index cannot
		// serve this per-candidate lookup and leaves the batch query quadratic.
		rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT 1 FROM review_run newer
			WHERE newer.session_id = ? AND newer.pr_url = ?
			AND newer.target_sha = ? AND newer.harness = ?
			AND (newer.created_at > ? OR (newer.created_at = ? AND newer.id > ?))`,
			"session", "pr/1", "head", "claude-code", "now", "now", "run")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		indexed := false
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(detail, "SCAN newer") {
				t.Fatalf("review lookup scans history: %s", detail)
			}
			indexed = indexed || strings.Contains(detail, "USING COVERING INDEX idx_review_run_current_head_lookup")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !indexed {
			t.Fatal("review lookup did not use the covering index")
		}
	}
	assertLookup()
	downTo(t, db, migrationVersion(t, "review_run_current_head_lookup")-1)
	var remaining int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type = 'index' AND name = 'idx_review_run_current_head_lookup'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatal("rollback retained the review lookup index")
	}
	upTo(t, db, migrationVersion(t, "review_run_current_head_lookup"))
	assertLookup()
}

// The pass-session link rolls back cleanly: its index and column leave with
// the rows kept, and the migration applies again afterwards.
func TestQARunSessionMigrationDownDropsTheLink(t *testing.T) {
	db := openMigratedTestDB(t)
	version := migrationVersion(t, "qa_run_session")
	if _, err := db.Exec(`INSERT INTO qa_run (id, session_id, pr_url, target_sha, qa_session_id, created_at)
		VALUES ('qa-1', 'mer-1', 'https://example/pr/7', '1111', 'mer-2', ?)`, time.Unix(100, 0).UTC()); err != nil {
		t.Fatalf("insert a linked pass: %v", err)
	}

	downTo(t, db, version-1)
	for name, query := range map[string]string{
		"index":  `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'qa_run_session_idx'`,
		"column": `SELECT count(*) FROM pragma_table_info('qa_run') WHERE name = 'qa_session_id'`,
	} {
		var remaining int
		if err := db.QueryRow(query).Scan(&remaining); err != nil {
			t.Fatal(err)
		}
		if remaining != 0 {
			t.Fatalf("rollback retained the qa_run %s", name)
		}
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM qa_run WHERE id = 'qa-1'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("passes kept = %d err=%v, want the row to survive", rows, err)
	}

	upTo(t, db, version)
	var link string
	if err := db.QueryRow(`SELECT qa_session_id FROM qa_run WHERE id = 'qa-1'`).Scan(&link); err != nil || link != "" {
		t.Fatalf("link after re-apply = %q err=%v, want the default empty link", link, err)
	}
}

func TestSessionQATargetSHAMigration(t *testing.T) {
	db := openMigratedTestDB(t)
	v := migrationVersion(t, "session_qa_target_sha")
	downTo(t, db, v-1)
	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO projects(id,path,registered_at) VALUES ('proj','/proj',?)`, now); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"worker", "qa", "review"} {
		if _, err := db.Exec(`INSERT INTO sessions(id,project_id,num,kind,review_only,activity_state,activity_last_at,is_terminated,created_at,updated_at)
  VALUES (?,'proj',?,'worker',?,'idle',?,0,?,?)`, id, i+1, i > 0, now, now, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO qa_run(id,session_id,pr_url,target_sha,qa_session_id,created_at) VALUES ('run','worker','pr','expected','qa',?)`, now); err != nil {
		t.Fatal(err)
	}
	upTo(t, db, v)
	for id, want := range map[string]string{"qa": "expected", "worker": "", "review": ""} {
		var got string
		if err := db.QueryRow("SELECT qa_target_sha FROM sessions WHERE id = ?", id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s got %q want %q (%v)", id, got, want, err)
		}
	}
}
