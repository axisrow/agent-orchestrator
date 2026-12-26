package sqlite

import "testing"

func TestPassportUsageMigrationRoundTrip(t *testing.T) {
	db := openMigratedTestDB(t)
	version := migrationVersion(t, "passport_head_usage")
	downTo(t, db, version-1)
	if _, err := db.Exec("INSERT INTO passport_head(pr_url,head_sha,session_id,through_seq) VALUES('pr','head','worker',4)"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		upTo(t, db, version)
		var snapshot string
		if err := db.QueryRow("SELECT usage_json FROM passport_head WHERE through_seq=4").Scan(&snapshot); err != nil || snapshot != "[]" {
			t.Fatalf("legacy snapshot %q err=%v", snapshot, err)
		}
		downTo(t, db, version-1)
	}
}
