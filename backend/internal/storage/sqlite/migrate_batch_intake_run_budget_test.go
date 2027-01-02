package sqlite

import (
	"reflect"
	"testing"
)

func TestBatchIntakeRunBudgetMigrationUpgradeRollback(t *testing.T) {
	before := migrationVersion(t, "incoming_pr_receipt")
	version := migrationVersion(t, "batch_intake_run_budget")
	db := openMigratedDatabaseCopy(t, before)
	oldColumns := tableColumns(t, db, "batch_intake_items")
	if len(oldColumns) == 0 {
		t.Fatal("missing existing intake table")
	}
	if err := migrateUpTo(db, migrationsFS, version); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for table, want := range map[string][]string{
		"batch_intake_run_budgets":        {"window_id", "host_id", "opens_at_ns", "closes_at_ns", "max_unique_tasks", "max_workers", "admission_revision"},
		"batch_intake_run_approved_items": {"window_id", "item_id", "project_id", "task_key", "scope_hash"},
		"batch_intake_run_charges":        {"window_id", "project_id", "task_key", "item_id", "spawn_client_request_id", "first_attempt_count", "first_claimed_at_ns"},
	} {
		if got := tableColumns(t, db, table); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s columns=%v want=%v", table, got, want)
		}
	}
	if _, err := db.Exec(`INSERT INTO batch_intake_run_budgets VALUES ('w','h',1,100,1,1,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO batch_intake_run_approved_items VALUES ('w','i','p','task',printf('%064d',0))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO batch_intake_run_charges VALUES ('w','p','task','i','request',1,10)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO batch_intake_run_charges VALUES ('w','p','task','i','request',2,11)`); err == nil {
		t.Fatal("duplicate/invalid first receipt admitted")
	}
	if got := tableColumns(t, db, "batch_intake_items"); !reflect.DeepEqual(got, oldColumns) {
		t.Fatal("existing intake schema changed")
	}
	if err := migrateDownTo(db, migrationsFS, before); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	for _, table := range []string{"batch_intake_run_budgets", "batch_intake_run_approved_items", "batch_intake_run_charges"} {
		if got := tableColumns(t, db, table); len(got) != 0 {
			t.Fatalf("%s survived rollback: %v", table, got)
		}
	}
	if got := tableColumns(t, db, "batch_intake_items"); !reflect.DeepEqual(got, oldColumns) {
		t.Fatal("rollback changed existing intake schema")
	}
	if err := migrateUpTo(db, migrationsFS, version); err != nil {
		t.Fatalf("reapply: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM batch_intake_run_charges`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("reapplied charge table n=%d err=%v", n, err)
	}
}
