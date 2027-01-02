package sqlite

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// forkReservedFloor is the first migration version reserved for fork-local
// migrations. Upstream's sequential numbering will not reach this range, but
// upstream now also ships timestamp-versioned migrations that numerically sit
// far above it, so the reservation against those is guarded by exact-collision
// checking in TestReservedRangeIsFreeOfUpstreamMigrations rather than by the
// floor alone.
const forkReservedFloor int64 = 9000

// forkLocalMigrations lists the migrations that exist only on this fork.
// They must live at or above forkReservedFloor.
//
// Why this test exists: every sync rebase used to renumber these files onto
// whatever number was free next, and each move burned that number in
// goose_db_version on every live install. The upstream migration that later
// took the number was then skipped forever, and the daemon died at boot on a
// missing column. Measured over this fork's history:
//
//	add_user_config                       5 numbers (28, 32, 37, 41, 89)
//	normalize_activity_last_at            7 numbers (89, 95, 96, 99, 102, 103, 105)
//
// The 0100 collision (add_user_config had held it, then session_model took it)
// is what killed a daemon with "no such column: model". Pinning fork
// migrations above forkReservedFloor removes the collision at the source
// instead of adding one schemaRepairs entry per casualty.
//
// conversation_provider_ownership_epochs used to live here too (it churned
// through 100/101/103 the same way), but upstream shipped the identical
// migration as its own 0101_conversation_provider_ownership_epochs.sql — the
// fork now uses that file directly instead of carrying a duplicate at 9000+.
//
// add_user_config was briefly (and incorrectly) dropped from this list during
// a 2026-08-28 sync: a mid-rebase collision made its file land at a low
// number (0116/0117) that happened to look like an upstream-claimed slot, but
// upstream never actually shipped this migration — confirmed via
// `git show origin/main:.../0116_add_user_config.sql` (does not exist). It
// belongs in forkLocalMigrations like normalize_activity_last_at once lived;
// both should live at forkReservedFloor+ once the collision that displaced it
// is cleared.
//
// normalize_activity_last_at was removed from this list during the 2026-09-02
// sync: upstream merged the fork's #3900 verbatim as its own
// 0120_normalize_activity_last_at.sql (byte-identical to the fork's 9002
// copy), so the fork now uses that file directly instead of carrying a
// duplicate at 9000+ — same as conversation_provider_ownership_epochs above.
var forkLocalMigrations = []string{
	"add_user_config",
	"review_run_publication",
	"session_provider_stamp",
	"gateway_entries",
	"app_settings_process_inventory",
	"preview_poll_sessions",
	"report_emitted_at",
	"review_run_current_head_lookup",
	"orphan_workers_notification",
	"app_settings_scm_proxy_url",
	"app_settings_codex_proxy_url",
	"delivery_ledger",
	"delivery_events",
	"review_run_github_review_state",
	"session_review_only",
	"pr_last_seen_at",
	"notification_stuck_delivery",
	"pr_ci_pending_since",
	"pr_ci_state_none",
	"conversation_turns_session_completed_index",
	"review_run_publish_attempts",
	"standalone_reviews",
	"review_bot_state",
	"session_provision_attempts",
	"pr_summary_cdc",
	"qa_run",
	"qa_run_session",
	"pr_passport",
	"passport_head_usage",
	"review_run_started_at",
	"batch_intake",
	"batch_intake_plan_facts",
	"batch_intake_run_budget",
	"pr_merge_intents",
	"session_task_role",
	"pr_subscriptions",
	"created_pr_claims",
	// "app_settings_scm_proxy_url" first shipped as 9014 in open PR #116; PR
	// #113 claimed the same number in flight, so the file renumbered to 9015
	// before merge (neither number reached an install).
}

func TestForkMigrationsUseReservedRange(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}

	found := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		for _, fork := range forkLocalMigrations {
			if !strings.Contains(name, fork) {
				continue
			}
			found[fork] = true
			version, err := migrationFileNameVersion(name)
			if err != nil {
				t.Errorf("fork migration %q has no version goose can parse: %v", name, err)
				continue
			}
			if version < forkReservedFloor {
				t.Errorf("fork-local migration %q sits at version %d, below the reserved floor %d. "+
					"Upstream will eventually claim that number, and the next sync rebase will renumber "+
					"this file — burning %d on every install that already applied it and silently skipping "+
					"the upstream migration that inherits it. Move it to %d+.",
					name, version, forkReservedFloor, version, forkReservedFloor)
			}
		}
	}

	for _, fork := range forkLocalMigrations {
		if !found[fork] {
			t.Errorf("fork-local migration %q is listed here but no file matches it: "+
				"either it was merged upstream (drop it from forkLocalMigrations) or it was lost", fork)
		}
	}
}

// TestReservedRangeIsFreeOfUpstreamMigrations is the other half of the
// contract: the reservation only works while no upstream file claims a version
// a fork-local migration already burned on live installs. Upstream used to
// number sequentially from 1 and could never reach the fork's 9000+ range, so
// a numeric floor was enough; it now also ships timestamp versions, so the
// reservation is enforced as an exact-collision check against the fork-listed
// files instead.
func TestReservedRangeIsFreeOfUpstreamMigrations(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	isFork := func(name string) bool {
		for _, fork := range forkLocalMigrations {
			if strings.Contains(name, fork) {
				return true
			}
		}
		return false
	}
	forkVersions := map[int64]string{}
	for _, e := range entries {
		if e.IsDir() || !isFork(e.Name()) {
			continue
		}
		version, err := migrationFileNameVersion(e.Name())
		if err != nil {
			t.Fatalf("fork migration %q has no version goose can parse: %v", e.Name(), err)
		}
		forkVersions[version] = e.Name()
	}
	for _, e := range entries {
		if e.IsDir() || isFork(e.Name()) {
			continue
		}
		version, err := migrationFileNameVersion(e.Name())
		if err != nil {
			continue // covered by TestMigrationVersionsAreUnique
		}
		if fork, collision := forkVersions[version]; collision {
			t.Errorf("upstream migration %q collides with fork-local %q at version %d: "+
				"an install that already applied the fork file silently skips the upstream one. "+
				"Renumber the fork file to a fresh reserved version and repair live DBs instead.",
				e.Name(), fork, version)
		}
	}
}

// canonicalMappings parses the CANONICAL_LIST block of the sync fixer
// (local/toolbox/ao-fix-migration-collision.sh) into suffix → version.
func canonicalMappings(t *testing.T) map[string]int64 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "local", "toolbox", "ao-fix-migration-collision.sh"))
	if err != nil {
		t.Fatalf("read migration collision fixer: %v", err)
	}
	canonical := map[string]int64{}
	inList := false
	for _, line := range strings.Split(string(raw), "\n") {
		if !inList && !strings.HasPrefix(line, `CANONICAL_LIST="`) {
			continue
		}
		if !inList {
			line = strings.TrimPrefix(line, `CANONICAL_LIST="`)
			inList = true
		}
		last := strings.HasSuffix(line, `"`)
		entry := strings.TrimSuffix(line, `"`)
		if entry != "" {
			name, version, found := strings.Cut(entry, ":")
			if !found {
				t.Fatalf("CANONICAL_LIST entry %q is not suffix:version", entry)
			}
			n, err := strconv.ParseInt(version, 10, 64)
			if err != nil {
				t.Fatalf("CANONICAL_LIST entry %q has a non-numeric version: %v", entry, err)
			}
			canonical[name] = n
		}
		if last {
			break
		}
	}
	return canonical
}

// TestForkMigrationsHaveCanonicalMappings pins the sync fixer's mapping to
// forkLocalMigrations: a suffix without a CANONICAL_LIST entry loses its
// reserved number to the fixer's auto-rename on the next sync rebase, which
// re-burns the number on live installs — the hazard the reserved range
// exists to prevent. Every suffix must be mapped, and to the version its
// migration file actually carries.
func TestForkMigrationsHaveCanonicalMappings(t *testing.T) {
	canonical := canonicalMappings(t)
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	versions := map[string]int64{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		version, err := migrationFileNameVersion(e.Name())
		if err != nil {
			continue
		}
		name := e.Name()
		if idx := strings.Index(name, "_"); idx >= 0 {
			versions[name[idx+1:strings.LastIndex(name, ".")]] = version
		}
	}
	for _, suffix := range forkLocalMigrations {
		version, mapped := canonical[suffix]
		if !mapped {
			t.Errorf("fork migration %q has no canonical mapping in the sync fixer's CANONICAL_LIST: "+
				"the next sync would auto-rename %d_%s.sql to a fresh reserved number and re-burn it "+
				"on live installs. Add %q to CANONICAL_LIST in local/toolbox/ao-fix-migration-collision.sh.",
				suffix, versions[suffix], suffix, suffix)
			continue
		}
		if version != versions[suffix] {
			t.Errorf("fork migration %q is mapped to version %d in CANONICAL_LIST but its file carries %d: "+
				"a canonical number is the number of first publication and must never change.",
				suffix, version, versions[suffix])
		}
	}
}
