package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// Explain the generated query itself, not a reduced approximation: planner
// choices in this session-list read depend on correlated subqueries and joins.
type prFactsPlanDB struct {
	*sql.DB
	plan []string
}

var errPRFactsPlanCaptured = errors.New("PR facts query plan captured")

func (db *prFactsPlanDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := db.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	db.plan = nil
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		if strings.Contains(detail, "pr_comment") || strings.Contains(detail, "pr_reviews") {
			db.plan = append(db.plan, detail)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return nil, errPRFactsPlanCaptured
}

func TestMigrationPRFactsCoveringIndexes(t *testing.T) {
	old := migrationVersion(t, "pr_summary_cdc.sql")
	current := migrationVersion(t, "pr_facts_covering_indexes.sql")
	db := openMigratedDatabaseCopy(t, old)
	ctx := t.Context()
	// The current generated read also references the later review-thread
	// view. Overlay that exact schema on the historical index fixture, but
	// leave the migration ledger at old so the real index Up/Down/Up is
	// still the only change measured below.
	body, err := migrationsFS.ReadFile("migrations/20261226175438159_pr_review_thread_outdated.sql")
	if err != nil {
		t.Fatal(err)
	}
	upSQL, _ := splitMigrationSQL(string(body))
	if _, err := db.ExecContext(ctx, upSQL); err != nil {
		t.Fatalf("install current PR facts view on historical fixture: %v", err)
	}
	for _, query := range []string{
		`INSERT INTO projects (id, path, registered_at) VALUES ('proj', '/synthetic/project', CURRENT_TIMESTAMP)`,
		`INSERT INTO sessions (id, project_id, num, activity_last_at, created_at, updated_at)
		 VALUES ('session', 'proj', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<16)
		 INSERT INTO pr (url, session_id, number, head_sha, updated_at)
		 SELECT 'synthetic-pr-' || i, 'session', i, 'latest', datetime('2026-12-19', '+'||i||' seconds') FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<32)
		 INSERT INTO pr_comment (pr_url, comment_id, author, body, resolved, is_bot, created_at)
		 SELECT pr.url, CAST(n.i AS TEXT), 'reviewer', printf('%01024d', n.i), n.i<31, n.i=32,
		        datetime('2026-12-19', '+'||n.i||' seconds') FROM pr CROSS JOIN n`,
		`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<32)
		 INSERT INTO pr_reviews (pr_url, review_id, author, state, is_bot, submitted_at, target_sha, body)
		 SELECT pr.url, CAST(n.i AS TEXT), 'reviewer',
		        CASE WHEN n.i=31 THEN 'approved' ELSE 'changes_requested' END,
		        0, datetime('2026-12-19', '+'||n.i||' seconds'),
		        CASE WHEN n.i=32 THEN 'previous' ELSE 'latest' END, printf('%01024d', n.i)
		   FROM pr CROSS JOIN n`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("seed synthetic PR facts: %v", err)
		}
	}

	explain := &prFactsPlanDB{DB: db}
	read := func() ([]gen.ListPRFactsBySessionsRow, string) {
		t.Helper()
		const sessionIDs = `["session"]`
		if _, err := gen.New(explain).ListPRFactsBySessions(ctx, sessionIDs); !errors.Is(err, errPRFactsPlanCaptured) {
			t.Fatalf("capture generated PR facts plan: %v", err)
		}
		facts, err := gen.New(db).ListPRFactsBySessions(ctx, sessionIDs)
		if err != nil {
			t.Fatal(err)
		}
		return facts, strings.Join(explain.plan, "\n")
	}
	before, beforePlan := read()
	t.Logf("before index migration:\n%s", beforePlan)
	if len(before) != 16 {
		t.Fatalf("PR facts = %d, want 16", len(before))
	}
	for _, row := range before {
		if !row.ExternalComments || !row.ReviewComments || !row.ExternalApproved || row.ExternalChangesRequested {
			t.Fatalf("expected open human comments, current approval and no stale changes request: %+v", row)
		}
	}
	upTo(t, db, current)
	after, afterPlan := read()
	t.Logf("after index migration:\n%s", afterPlan)
	for _, index := range []string{"idx_pr_comment_open", "idx_pr_reviews_cover"} {
		if strings.Contains(beforePlan, index) || !strings.Contains(afterPlan, "COVERING INDEX "+index) {
			t.Errorf("expected only the migrated query to use covering index %s", index)
		}
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatal("index upgrade changed PR facts")
	}

	downTo(t, db, old)
	down, downPlan := read()
	if strings.Contains(downPlan, "idx_pr_comment_open") || strings.Contains(downPlan, "idx_pr_reviews_cover") || !reflect.DeepEqual(down, before) {
		t.Fatalf("downgrade did not preserve original facts and remove indexes:\n%s", downPlan)
	}
	upTo(t, db, current)
	reapplied, reappliedPlan := read()
	if !reflect.DeepEqual(reapplied, before) || !strings.Contains(reappliedPlan, "COVERING INDEX idx_pr_comment_open") || !strings.Contains(reappliedPlan, "COVERING INDEX idx_pr_reviews_cover") {
		t.Fatalf("reapplying failed to restore identical facts and covering plans:\n%s", reappliedPlan)
	}
}
