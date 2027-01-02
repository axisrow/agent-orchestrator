//go:build linux || darwin

package nativeconfig

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const inventoryContinuation = "sessions/2026/10/09/rollout-2026-10-09T05-00-00-" + readerThread + "_22222222-3333-4444-5555-666666666666.jsonl"

func inventoryWrite(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func inventoryScope(root, project string) CodexImportScope {
	// Only the synthetic fixture has independently known root and empty AO
	// ownership inventory. The reader itself cannot establish either.
	return CodexImportScope{ProviderRoot: root, ProjectRoot: project, ProjectID: "fixture",
		ThreadID: readerThread, RootsVerified: true, OwnershipComplete: true, InventoryComplete: true}
}

func TestReadCodexImportInventoryExactActiveSegments(t *testing.T) {
	root, project, _, data := readerFixture(t)
	inventoryWrite(t, root, inventoryContinuation, "{\"type\":\"event_msg\"}\n")
	// Other chats are not parsed. Explicitly excluded archived/subagent
	// subtrees never contribute even if their names match this thread.
	inventoryWrite(t, root, "sessions/other/rollout-2026-10-09T04-09-28-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl", "unreadable as JSON")
	inventoryWrite(t, root, "archived_sessions/"+filepath.Base(readerLeaf), string(data))
	inventoryWrite(t, root, "sessions/subagents/"+filepath.Base(readerLeaf), "not a primary")
	inventoryWrite(t, root, "sessions/archived_sessions/"+filepath.Base(readerLeaf), "not active")
	inputs, err := ReadCodexImportInventory(t.Context(), root, project, readerThread)
	if err != nil || len(inputs) != 2 {
		t.Fatalf("inventory count=%d err=%v", len(inputs), err)
	}
	scope := inventoryScope(root, project)
	manifest, err := BuildCodexImportManifest(scope, inputs)
	if err != nil || len(manifest.Segments) != 2 || manifest.Segments[0] != readerLeaf ||
		manifest.Segments[1] != inventoryContinuation {
		t.Fatalf("manifest segments=%d err=%v", len(manifest.Segments), err)
	}
	again, err := ReadCodexImportInventory(t.Context(), root, project, readerThread)
	if err != nil || !VerifyCodexImportManifest(manifest, scope, again) {
		t.Fatal("stable inventory differs")
	}
	// Known owned historical thread remains refused; discovery does not
	// manufacture authority to import or start it.
	scope.ManagedNativeIDs = []string{readerThread}
	if _, err := BuildCodexImportManifest(scope, again); !errors.Is(err, errCodexImportOwned) {
		t.Fatal("owned thread accepted")
	}
}

func TestReadCodexImportInventoryRefusesIncompleteEvidence(t *testing.T) {
	for _, name := range []string{"missing active", "root alias", "sessions alias", "nested link", "leaf link", "hardlink",
		"compressed", "target directory", "malformed target", "uppercase target file", "uppercase target directory", "too deep", "too many matching", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			root, project, file, data := readerFixture(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			switch name {
			case "missing active":
				must(os.Remove(file))
				inventoryWrite(t, root, "archived_sessions/"+filepath.Base(readerLeaf), string(data))
			case "root alias":
				alias := root + "-alias"
				must(os.Symlink(root, alias))
				root = alias
			case "sessions alias":
				moved := filepath.Join(root, "moved")
				must(os.Rename(filepath.Join(root, "sessions"), moved))
				must(os.Symlink(moved, filepath.Join(root, "sessions")))
			case "nested link":
				must(os.Symlink(project, filepath.Join(root, "sessions", "opaque")))
			case "leaf link":
				must(os.Remove(file))
				outside := filepath.Join(project, "outside.jsonl")
				must(os.WriteFile(outside, data, 0o600))
				must(os.Symlink(outside, file))
			case "hardlink":
				must(os.Link(file, filepath.Join(project, "alias")))
			case "compressed":
				inventoryWrite(t, root, readerLeaf+".zst", "unsupported")
			case "target directory":
				must(os.MkdirAll(filepath.Join(root, filepath.FromSlash(inventoryContinuation)), 0o700))
			case "uppercase target file":
				inventoryWrite(t, root, "sessions/ROLLOUT-2026-10-10T05-00-00-"+readerThread+"_33333333-4444-5555-6666-777777777777.jsonl", "bad")
			case "uppercase target directory":
				must(os.MkdirAll(filepath.Join(root, "sessions", "Rollout-2026-10-10T05-00-00-"+readerThread+"_33333333-4444-5555-6666-777777777777.jsonl"), 0o700))
			case "malformed target":
				inventoryWrite(t, root, "sessions/rollout-bad-"+readerThread+".jsonl", "bad")
			case "too deep":
				inventoryWrite(t, root, "sessions/"+strings.Repeat("x/", maxCodexInventoryDepth+1)+"unrelated", "x")
			case "too many matching":
				for i := 0; i < maxCodexManifestInputs; i++ {
					dir := filepath.Join(root, "sessions", strings.Repeat("x", i+1))
					must(os.Mkdir(dir, 0o700))
					must(os.WriteFile(filepath.Join(dir, filepath.Base(readerLeaf)), data, 0o600))
				}
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if inputs, err := ReadCodexImportInventory(ctx, root, project, readerThread); err == nil || inputs != nil {
				t.Fatalf("incomplete evidence accepted: count=%d, err=%v", len(inputs), err)
			}
		})
	}
}

func TestReadCodexImportInventoryAmbiguityAndMutation(t *testing.T) {
	t.Run("duplicate original stays ambiguous", func(t *testing.T) {
		root, project, _, data := readerFixture(t)
		inventoryWrite(t, root, "sessions/other/"+filepath.Base(readerLeaf), string(data))
		inputs, err := ReadCodexImportInventory(t.Context(), root, project, readerThread)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := BuildCodexImportManifest(inventoryScope(root, project), inputs); !errors.Is(err, errCodexImportAmbiguous) {
			t.Fatal("duplicate original accepted")
		}
	})
	for _, name := range []string{"new segment", "remove segment", "same-size content restored mtime", "root replacement"} {
		t.Run(name, func(t *testing.T) {
			root, project, file, data := readerFixture(t)
			inventoryWrite(t, root, inventoryContinuation, "{\"type\":\"event_msg\"}\n")
			changed := false
			read := func(ctx context.Context, r, p, thread, rel string, remaining int64) (CodexImportInput, error) {
				got, err := ReadCodexImportInput(ctx, r, p, thread, rel, remaining)
				if err != nil || changed || rel != readerLeaf {
					return got, err
				}
				changed = true
				switch name {
				case "new segment":
					inventoryWrite(t, root, "sessions/rollout-2026-10-10T05-00-00-"+readerThread+"_33333333-4444-5555-6666-777777777777.jsonl", "{\"type\":\"event_msg\"}\n")
				case "remove segment":
					if err := os.Remove(filepath.Join(root, filepath.FromSlash(inventoryContinuation))); err != nil {
						t.Fatal(err)
					}
				case "same-size content restored mtime":
					info, err := os.Stat(file)
					if err != nil {
						t.Fatal(err)
					}
					mutated := strings.Replace(string(data), "synthetic private marker", "synthetic altered marker", 1)
					if len(mutated) != len(data) {
						t.Fatal("fixture size differs")
					}
					if err := os.WriteFile(file, []byte(mutated), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
						t.Fatal(err)
					}
				case "root replacement":
					if err := os.Rename(root, root+"-old"); err != nil {
						t.Fatal(err)
					}
					inventoryWrite(t, root, readerLeaf, string(data))
					inventoryWrite(t, root, inventoryContinuation, "{\"type\":\"event_msg\"}\n")
				}
				return got, nil
			}
			inputs, err := readCodexImportInventory(t.Context(), root, project, readerThread, read)
			if !changed || err == nil || inputs != nil {
				t.Fatalf("mutation accepted: changed=%v count=%d err=%v", changed, len(inputs), err)
			}
		})
	}
}
