package store_test

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestOpenedStoreIncarnationStableUntilCloseAndReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	first, ok := s.OpenedIncarnation()
	if !ok || len(first) != 32 {
		t.Fatalf("opened identity %q %v", first, ok)
	}
	if same, ok := s.OpenedIncarnation(); !ok || same != first {
		t.Fatalf("identity changed within open store: %q %v", same, ok)
	}
	old := s
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	if id, ok := old.OpenedIncarnation(); ok || id != "" {
		t.Fatalf("closed identity %q %v", id, ok)
	}
	s, err = sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fresh, ok := s.OpenedIncarnation(); !ok || fresh == first || len(fresh) != 32 {
		t.Fatalf("reopened identity %q %v", fresh, ok)
	}
	var missing *sqlite.Store
	if id, ok := missing.OpenedIncarnation(); ok || id != "" {
		t.Fatalf("nil store identity %q %v", id, ok)
	}
}
