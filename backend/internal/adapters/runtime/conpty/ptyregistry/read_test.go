package ptyregistry

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// isolatedRegistry points the registry at a temp directory for the duration of
// a test, whatever HOME and any earlier override say. A test that resolved the
// default path once overwrote a developer's live registry.
func isolatedRegistry(t *testing.T) string {
	t.Helper()
	withRunFilePath(t, filepath.Join(t.TempDir(), "running.json"))
	path, err := registryFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestReadLeavesTheRegistryAsStored pins the read-only contract the state
// audit relies on: a dead entry is returned, not pruned, and the file the
// daemon owns is not rewritten by another process.
func TestReadLeavesTheRegistryAsStored(t *testing.T) {
	regPath := isolatedRegistry(t)
	// PID 1 alive, PID 2 dead.
	alive := map[int]bool{1: true, 2: false}
	withFakePidAlive(t, func(pid int) bool { return alive[pid] })
	for _, e := range []Entry{
		{SessionID: "s1", PtyHostPID: 1, PipePath: "127.0.0.1:5001", RegisteredAt: nowRFC3339()},
		{SessionID: "s2", PtyHostPID: 2, PipePath: "127.0.0.1:5002", RegisteredAt: nowRFC3339()},
	} {
		if err := Register(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}

	entries, complete, err := Read(context.Background())
	if err != nil || !complete {
		t.Fatalf("Read = complete %v, err %v", complete, err)
	}
	if len(entries) != 2 || entries[0].SessionID != "s1" || entries[1].SessionID != "s2" {
		t.Fatalf("Read must return the dead entry too, got %v", entries)
	}
	after, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("Read rewrote the registry:\n before %s\n after  %s", before, after)
	}
}

func TestReadReportsAMalformedRegistry(t *testing.T) {
	regPath := isolatedRegistry(t)
	if err := os.WriteFile(regPath, []byte(`[{"sessionId":`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, complete, err := Read(context.Background())
	if complete || !errors.Is(err, ErrRegistryMalformed) {
		t.Fatalf("Read = complete %v, err %v, want incomplete and ErrRegistryMalformed", complete, err)
	}
}

func TestReadReportsAMissingRegistryAsEmpty(t *testing.T) {
	isolatedRegistry(t)
	entries, complete, err := Read(context.Background())
	if err != nil || !complete || len(entries) != 0 {
		t.Fatalf("Read = %v, complete %v, err %v, want an empty complete snapshot", entries, complete, err)
	}
}
