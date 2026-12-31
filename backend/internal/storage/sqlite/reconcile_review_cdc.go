package sqlite

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

// The event_type CHECK is a literal allowlist in every shipped change_log
// schema. Match only that clause, not other constraints or column declarations.
var changeLogEventCheck = regexp.MustCompile(`(?i)CHECK\s*\(\s*event_type\s+IN\s*\(\s*('[a-z_]+'(?:\s*,\s*'[a-z_]+')*)\s*\)\s*\)`)

// reconcileReviewRunCDC repairs field databases whose ledger recorded 0103
// before the actual review-run CDC migration landed. Replaying all of 0103
// would replace newer triggers and make project_id NOT NULL again (0140 made
// it nullable). Widen only the CHECK and restore the two missing triggers.
// This follows the exact-schema repair pattern used by 0140 and the harness
// constraint reconciliation; no existing rows, indexes or sequence are moved.
func reconcileReviewRunCDC(db *sql.DB) error {
	var schema string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'change_log'`).Scan(&schema); err != nil {
		return fmt.Errorf("schema verification: inspect change_log event constraint: %w", err)
	}
	matches := changeLogEventCheck.FindAllStringSubmatchIndex(schema, -1)
	if len(matches) != 1 {
		return fmt.Errorf("schema verification: change_log event_type CHECK does not match the shipped literal allowlist")
	}
	start, end := matches[0][2], matches[0][3]
	list := schema[start:end]
	values := make(map[string]bool)
	for _, v := range strings.Split(list, ",") {
		values[strings.TrimSpace(v)] = true
	}
	for _, event := range []string{"'session_created'", "'session_updated'", "'pr_created'", "'pr_updated'", "'pr_check_recorded'", "'pr_session_changed'", "'pr_review_thread_added'", "'pr_review_thread_resolved'"} {
		if !values[event] {
			return fmt.Errorf("schema verification: change_log event_type CHECK missing existing event %s", event)
		}
	}
	widened := list
	for _, event := range []string{"'review_run_created'", "'review_run_updated'"} {
		if !values[event] {
			widened += ", " + event
		}
	}
	var missing []string
	for _, name := range []string{"review_run_cdc_insert", "review_run_cdc_update"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = ? AND tbl_name = 'review_run'`, name).Scan(&count); err != nil {
			return fmt.Errorf("schema verification: inspect %s: %w", name, err)
		}
		if count == 0 {
			missing = append(missing, name)
		}
	}
	if widened == list && len(missing) == 0 {
		return nil
	}

	// Reuse the shipped, append-only migration's exact trigger bodies, not
	// its table rebuild or any of its unrelated triggers. The two definitions
	// are the final block in the Up section, and have not changed since 0103.
	body, err := migrationsFS.ReadFile("migrations/0103_review_run_cdc.sql")
	if err != nil {
		return fmt.Errorf("schema repair: read original review CDC migration: %w", err)
	}
	up, _ := splitMigrationSQL(string(body))
	triggerSQL := make(map[string]string, len(missing))
	for _, name := range missing {
		prefix := "CREATE TRIGGER " + name + "\n"
		_, definition, found := strings.Cut(up, prefix)
		if !found {
			return fmt.Errorf("schema repair: original %s definition missing", name)
		}
		definition, _, found = strings.Cut(definition, "\nEND;")
		if !found {
			return fmt.Errorf("schema repair: original %s definition incomplete", name)
		}
		triggerSQL[name] = prefix + definition + "\nEND;"
	}

	// Startup owns the single writer connection, before any reader pool is
	// opened. Keep the schema change and trigger restoration atomic, and turn
	// writable_schema off even if any statement fails. The schema cookie is
	// advanced so other connections cannot retain a stale CHECK.
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("schema repair: begin review CDC repair: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
		_, _ = db.Exec(`PRAGMA writable_schema = RESET`)
	}()
	if widened != list {
		newSchema := schema[:start] + widened + schema[end:]
		var cookie int64
		if err := tx.QueryRow(`PRAGMA schema_version`).Scan(&cookie); err != nil {
			return fmt.Errorf("schema repair: read schema cookie: %w", err)
		}
		if _, err := tx.Exec(`PRAGMA writable_schema = ON`); err != nil {
			return fmt.Errorf("schema repair: enable writable_schema for review CDC: %w", err)
		}
		r, err := tx.Exec(`UPDATE sqlite_master SET sql = ? WHERE type = 'table' AND name = 'change_log' AND sql = ?`, newSchema, schema)
		if err != nil {
			return fmt.Errorf("schema repair: widen change_log event_type CHECK: %w", err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return fmt.Errorf("schema repair: count change_log CHECK update rows: %w", err)
		}
		if n != 1 {
			return fmt.Errorf("schema repair: change_log CHECK update affected %d rows, want 1", n)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA schema_version = %d", cookie+1)); err != nil {
			return fmt.Errorf("schema repair: advance schema cookie: %w", err)
		}
		if _, err := tx.Exec(`PRAGMA writable_schema = RESET`); err != nil {
			return fmt.Errorf("schema repair: reparse change_log event_type CHECK: %w", err)
		}
		var actual string
		if err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'change_log'`).Scan(&actual); err != nil {
			return fmt.Errorf("schema repair: inspect widened change_log CHECK: %w", err)
		}
		if actual != newSchema {
			return fmt.Errorf("schema repair: widened change_log CHECK did not match expected schema")
		}
	}
	for _, name := range missing {
		if _, err := tx.Exec(triggerSQL[name]); err != nil {
			return fmt.Errorf("schema repair: restore %s: %w", name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("schema repair: commit review CDC repair: %w", err)
	}
	return nil
}
