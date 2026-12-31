package sqlite

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func TestReconcileReviewRunCDC(t *testing.T) {
	for _, drift := range []bool{false, true} {
		name := "fresh"
		if drift {
			name = "burned_0103"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := openMigratedTestDB(t)
			s := sqlitestore.NewStore(db, db)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatalf("exec %s: %v", query, err)
				}
			}
			queryInt := func(query string, args ...any) int64 {
				t.Helper()
				var n int64
				if err := db.QueryRow(query, args...).Scan(&n); err != nil {
					t.Fatalf("query %s: %v", query, err)
				}
				return n
			}
			queryString := func(query string, args ...any) string {
				t.Helper()
				var value string
				if err := db.QueryRow(query, args...).Scan(&value); err != nil {
					t.Fatalf("query %s: %v", query, err)
				}
				return value
			}
			const ddlQuery = `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'change_log'`
			const unrelatedSQL = `SELECT group_concat(sql, char(10)) FROM (SELECT sql FROM sqlite_master WHERE sql IS NOT NULL AND ((type='trigger' AND name NOT IN ('review_run_cdc_insert','review_run_cdc_update')) OR (type='index' AND tbl_name='change_log')) ORDER BY type,name)`
			const ledgerSQL = `SELECT group_concat(id || ':' || version_id || ':' || is_applied || ':' || tstamp, '|') FROM (SELECT * FROM goose_db_version ORDER BY id)`
			const appliedVersionSQL = `SELECT COUNT(*) FROM goose_db_version WHERE version_id=? AND is_applied=1`
			if queryInt(appliedVersionSQL, migrationVersion(t, "review_run_cdc.sql")) != 1 || queryInt(appliedVersionSQL, migrationVersion(t, "review_run_started_at.sql")) != 1 {
				t.Fatal("fixture must retain the applied 0103 and pickup migration ledger rows")
			}
			exec(`INSERT INTO projects (id,path,repo_origin_url,display_name,registered_at,config,kind) VALUES ('fixture','/fixture','https://example.test/fixture.git','Fixture','2026-01-01T00:00:00Z','{}','single_repo')`)
			worker, err := s.CreateSession(ctx, domain.SessionRecord{
				ProjectID: "fixture", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
				Activity: domain.Activity{State: domain.ActivityActive},
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			review := domain.Review{ID: "review-fixture", SessionID: worker.ID, ProjectID: worker.ProjectID,
				Harness: domain.ReviewerClaudeCode, PRURL: "https://example.test/fixture/pull/1", ReviewerLaunchID: "launch-fixture", CreatedAt: now, UpdatedAt: now}
			if err := s.UpsertReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			insertRun := func(id, sha string) {
				t.Helper()
				if err := s.InsertReviewRun(ctx, domain.ReviewRun{ID: id, ReviewID: review.ID, SessionID: worker.ID,
					Harness: review.Harness, PRURL: review.PRURL, TargetSHA: sha, Status: domain.ReviewRunRunning, CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			schema := queryString(ddlQuery)
			other := queryString(unrelatedSQL)
			ledger := queryString(ledgerSQL)
			// Simulate retained history with a gap in the sequence (for example,
			// pruning old events) and a legitimate projectless CDC event.
			exec(`INSERT INTO change_log (seq,project_id,session_id,event_type,payload,created_at) VALUES (10000,NULL,NULL,'session_updated','{"fixture":true}','2026-01-01 00:00:00')`)
			exec(`INSERT INTO change_log (seq,project_id,event_type,payload) VALUES (20000,NULL,'session_updated','{}')`)
			exec(`DELETE FROM change_log WHERE seq=20000`)
			if drift {
				// Keep the full modern schema (including nullable project_id and
				// pickup trigger) but reproduce the observed burned-0103 shape.
				old := strings.Replace(schema, ",\n            'review_run_created',\n            'review_run_updated'", "", 1)
				if old == schema {
					t.Fatal("fixture failed to remove review event types")
				}
				exec(`DROP TRIGGER review_run_cdc_insert`)
				exec(`DROP TRIGGER review_run_cdc_update`)
				exec(`PRAGMA writable_schema = ON`)
				exec(`UPDATE sqlite_master SET sql=? WHERE type='table' AND name='change_log'`, old)
				exec(`PRAGMA writable_schema = RESET`)
				insertRun("old-run", "old-sha")
				if ok, err := s.StartReviewRun(ctx, "old-run", review.ID, worker.ID, review.ReviewerLaunchID); err == nil || ok || !strings.Contains(err.Error(), "CHECK constraint failed") {
					t.Fatalf("expected pre-repair pickup CHECK failure, got ok=%v err=%v", ok, err)
				}
				if queryInt(`SELECT COUNT(*) FROM review_run WHERE id='old-run' AND started_at IS NULL`) != 1 {
					t.Fatal("failed pickup must not be stored")
				}
			}
			oldCount := queryInt(`SELECT COUNT(*) FROM change_log`)
			cookie := queryInt(`PRAGMA schema_version`)
			if err := migrate(db); err != nil {
				t.Fatalf("repair on startup: %v", err)
			}
			if !drift && queryInt(`PRAGMA schema_version`) != cookie {
				t.Fatal("healthy schema changed on startup")
			}
			if queryInt(`SELECT COUNT(*) FROM change_log`) != oldCount || queryInt(`SELECT COUNT(*) FROM change_log WHERE seq=10000 AND project_id IS NULL AND session_id IS NULL AND event_type='session_updated' AND payload='{"fixture":true}' AND created_at='2026-01-01 00:00:00'`) != 1 {
				t.Fatal("repair changed existing CDC history")
			}
			if queryInt(`SELECT seq FROM sqlite_sequence WHERE name='change_log'`) != 20000 || queryString(unrelatedSQL) != other || queryString(ledgerSQL) != ledger {
				t.Fatal("repair changed sequence, unrelated triggers/indexes or ledger")
			}
			if queryInt(`SELECT COUNT(*) FROM pragma_table_info('change_log') WHERE name='project_id' AND "notnull"=0`) != 1 || queryInt(`PRAGMA writable_schema`) != 0 {
				t.Fatal("repair changed nullable project_id or left writable_schema enabled")
			}
			if drift {
				if ok, err := s.StartReviewRun(ctx, "old-run", review.ID, worker.ID, review.ReviewerLaunchID); err != nil || !ok {
					t.Fatalf("previously blocked pickup after repair: ok=%v err=%v", ok, err)
				}
				if ok, err := s.UpdateReviewRunResult(ctx, "old-run", domain.ReviewRunComplete, domain.VerdictApproved, "done", "[]", "", true); err != nil || !ok {
					t.Fatalf("previously blocked completion: ok=%v err=%v", ok, err)
				}
			}
			insertRun("new-run", "new-sha")
			if err := s.InsertReviewRun(ctx, domain.ReviewRun{ID: "duplicate", ReviewID: review.ID, SessionID: worker.ID,
				Harness: review.Harness, PRURL: review.PRURL, TargetSHA: "new-sha", Status: domain.ReviewRunRunning, CreatedAt: now}); !errors.Is(err, domain.ErrDuplicateReviewRun) {
				t.Fatalf("duplicate running review should be rejected: %v", err)
			}
			for i := 0; i < 2; i++ {
				if ok, err := s.StartReviewRun(ctx, "new-run", review.ID, worker.ID, review.ReviewerLaunchID); err != nil || !ok {
					t.Fatalf("pickup %d: ok=%v err=%v", i, ok, err)
				}
			}
			if ok, err := s.UpdateReviewRunResult(ctx, "new-run", domain.ReviewRunComplete, domain.VerdictApproved, "done", "[]", "", true); err != nil || !ok {
				t.Fatalf("completion: ok=%v err=%v", ok, err)
			}
			if ok, err := s.UpdateReviewRunPublication(ctx, "new-run", domain.ReviewPublishPublished, "123", "APPROVED", ""); err != nil || !ok {
				t.Fatalf("publication: ok=%v err=%v", ok, err)
			}
			run, ok, err := s.GetReviewRun(ctx, "new-run")
			if err != nil || !ok || run.StartedAt == nil || run.StartedAt.IsZero() || run.Status != domain.ReviewRunComplete || run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "123" {
				t.Fatalf("persisted lifecycle: ok=%v run=%+v err=%v", ok, run, err)
			}
			if n := queryInt(`SELECT COUNT(*) FROM change_log WHERE event_type='review_run_created' AND json_extract(payload,'$.id')='new-run'`); n != 1 {
				t.Fatalf("created CDC events=%d, want 1", n)
			}
			if n := queryInt(`SELECT COUNT(*) FROM change_log WHERE event_type='review_run_updated' AND json_extract(payload,'$.id')='new-run'`); n != 3 {
				t.Fatalf("updated CDC events=%d, want exactly pickup, result, publication", n)
			}
			if n := queryInt(`SELECT MIN(seq) FROM change_log WHERE json_extract(payload,'$.id')='new-run'`); n <= 20000 {
				t.Fatalf("new CDC sequence regressed: %d", n)
			}
			for _, bad := range []struct{ event, payload string }{{"not_a_cdc_event", "{}"}, {"review_run_updated", "not JSON"}} {
				if _, err := db.Exec(`INSERT INTO change_log(event_type,payload) VALUES (?,?)`, bad.event, bad.payload); err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
					t.Fatalf("invalid event/payload accepted: %v", err)
				}
			}
			// Exercise existing session and PR invalidation behavior after repair,
			// in addition to comparing every unrelated trigger definition.
			before := queryInt(`SELECT COALESCE(MAX(seq),0) FROM change_log`)
			exec(`UPDATE sessions SET display_name='renamed fixture' WHERE id=?`, string(worker.ID))
			if n := queryInt(`SELECT COUNT(*) FROM change_log WHERE seq>? AND event_type='session_updated' AND session_id=?`, before, string(worker.ID)); n < 1 {
				t.Fatal("session update CDC missing after repair")
			}
			pr := domain.PullRequest{URL: review.PRURL, SessionID: worker.ID, Number: 1, UpdatedAt: now}
			for _, status := range []domain.PRCheckStatus{"in_progress", "failed", "failed"} {
				if err := s.WritePR(ctx, pr, []domain.PullRequestCheck{{Name: "build", CommitHash: "sha", Status: status, CreatedAt: now}}, nil); err != nil {
					t.Fatalf("persist PR check: %v", err)
				}
			}
			if n := queryInt(`SELECT COUNT(*) FROM change_log WHERE seq>? AND event_type='pr_check_recorded'`, before); n != 2 {
				t.Fatalf("PR check CDC after repair=%d, want 2 (no-op suppressed)", n)
			}
			if _, err := db.Exec(`INSERT INTO change_log(project_id,event_type,payload) VALUES ('unknown-project','session_updated','{}')`); err == nil {
				t.Fatal("foreign key constraint lost")
			}
			cookie = queryInt(`PRAGMA schema_version`)
			count := queryInt(`SELECT COUNT(*) FROM change_log`)
			if err := migrate(db); err != nil || queryInt(`PRAGMA schema_version`) != cookie || queryInt(`SELECT COUNT(*) FROM change_log`) != count || queryString(ledgerSQL) != ledger {
				t.Fatalf("repeat startup not idempotent: %v", err)
			}
			if queryString(`PRAGMA quick_check('change_log')`) != "ok" {
				t.Fatal("change_log integrity check failed")
			}
			if err := db.QueryRow(`PRAGMA foreign_key_check('change_log')`).Scan(new(string), new(int), new(string), new(int)); err != sql.ErrNoRows {
				t.Fatalf("change_log foreign key check: %v", err)
			}
		})
	}
}
