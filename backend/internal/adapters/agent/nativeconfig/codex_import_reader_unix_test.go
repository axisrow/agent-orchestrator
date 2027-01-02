//go:build linux || darwin

package nativeconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const readerThread = "11111111-2222-3333-4444-555555555555"
const readerLeaf = "sessions/rollout-2026-10-08T04-09-28-" + readerThread + ".jsonl"

func readerFixture(t *testing.T) (string, string, string, []byte) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, project := filepath.Join(tmp, "provider"), filepath.Join(tmp, "project")
	file := filepath.Join(root, filepath.FromSlash(readerLeaf))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"" + readerThread + "\",\"cwd\":\"" + project + "\",\"source\":\"cli\"}}\n" +
		"{\"type\":\"event_msg\",\"payload\":{\"message\":\"synthetic private marker\"}}\n")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return root, project, file, data
}

func TestReadCodexImportInputExactDescriptor(t *testing.T) {
	root, project, _, data := readerFixture(t)
	got, err := ReadCodexImportInput(t.Context(), root, project, readerThread, readerLeaf, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if got.RelativePath != readerLeaf || got.Size != int64(len(data)) || got.SHA256 != hex.EncodeToString(digest[:]) ||
		!got.RootVerified || !got.Regular || got.Metadata == nil ||
		*got.Metadata != (CodexImportMetadata{ThreadID: readerThread, CWD: project, Primary: true}) {
		t.Fatal("wrong exact descriptor")
	}
	scope := CodexImportScope{ProviderRoot: root, ProjectRoot: project, ProjectID: "fixture", ThreadID: readerThread, RootsVerified: true, OwnershipComplete: true, InventoryComplete: true}
	manifest, err := BuildCodexImportManifest(scope, []CodexImportInput{got})
	if err != nil || !VerifyCodexImportManifest(manifest, scope, []CodexImportInput{got}) {
		t.Fatal("descriptor incompatible with accepted manifest")
	}
}

func TestReadCodexImportInputContinuedSegmentWithoutMetadata(t *testing.T) {
	root, project, _, _ := readerFixture(t)
	relative := "sessions/rollout-2026-10-09T04-09-28-" + readerThread + "_22222222-3333-4444-5555-666666666666.jsonl"
	file := filepath.Join(root, filepath.FromSlash(relative))
	data := []byte("{\"type\":\"event_msg\"}\n")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadCodexImportInput(t.Context(), root, project, readerThread, relative, int64(len(data)))
	if err != nil || !got.RootVerified || got.Metadata != nil {
		t.Fatalf("segment descriptor: %+v %v", got, err)
	}
}

func TestReadCodexImportInputRejectsUnsafePathAndType(t *testing.T) {
	for _, name := range []string{"root alias", "directory symlink", "leaf symlink", "hardlink", "fifo", "directory", "escape", "archive", "compressed", "wrong thread"} {
		t.Run(name, func(t *testing.T) {
			root, project, file, data := readerFixture(t)
			relative, thread := readerLeaf, readerThread
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "root alias":
				alias := root + "-alias"
				must(os.Symlink(root, alias))
				root = alias
			case "directory symlink":
				sessions := filepath.Dir(file)
				must(os.Rename(sessions, sessions+"-old"))
				must(os.Symlink(sessions+"-old", sessions))
			case "leaf symlink":
				must(os.Rename(file, file+"-old"))
				must(os.Symlink(file+"-old", file))
			case "hardlink":
				must(os.Link(file, file+"-hardlink"))
			case "fifo":
				must(os.Remove(file))
				must(unix.Mkfifo(file, 0o600))
			case "directory":
				must(os.Remove(file))
				must(os.Mkdir(file, 0o700))
			case "escape":
				relative = "sessions/../" + filepath.Base(file)
			case "archive":
				relative = "archived_sessions/" + filepath.Base(file)
			case "compressed":
				relative += ".zst"
				must(os.Rename(file, file+".zst"))
			case "wrong thread":
				thread = "22222222-2222-3333-4444-555555555555"
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if got, err := ReadCodexImportInput(ctx, root, project, thread, relative, int64(len(data))); err == nil || got.RootVerified {
				t.Fatal("unsafe evidence accepted")
			}
		})
	}
}

func TestReadCodexImportInputRejectsIdentityAndBudget(t *testing.T) {
	for _, name := range []string{"foreign id", "foreign cwd", "subagent", "unknown source", "dup type", "dup id", "repeat metadata", "no metadata", "truncated", "malformed", "bad utf8", "size budget", "record budget", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			root, project, file, data := readerFixture(t)
			body := string(data)
			switch name {
			case "foreign id":
				body = strings.Replace(body, readerThread, "22222222-2222-3333-4444-555555555555", 1)
			case "foreign cwd":
				body = strings.Replace(body, project, project+"-foreign", 1)
			case "subagent":
				body = strings.Replace(body, "\"source\":\"cli\"", "\"source\":{\"subagent\":{}}", 1)
			case "unknown source":
				body = strings.Replace(body, "\"source\":\"cli\"", "\"source\":\"unknown\"", 1)
			case "dup type":
				body = strings.Replace(body, "\"type\":\"session_meta\"", "\"type\":\"other\",\"type\":\"session_meta\"", 1)
			case "dup id":
				body = strings.Replace(body, "\"id\":", "\"id\":\"foreign\",\"id\":", 1)
			case "repeat metadata":
				body += strings.Split(body, "\n")[0] + "\n"
			case "no metadata":
				body = strings.Split(body, "\n")[1] + "\n"
			case "truncated":
				body = strings.TrimSuffix(body, "\n")
			case "malformed":
				body += "{invalid}\n"
			case "bad utf8":
				body = strings.Replace(body, "synthetic", "\xff", 1)
			case "record budget":
				body += "{\"type\":\"" + strings.Repeat("x", maxCodexImportRecord) + "\"}\n"
			}
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			remaining := int64(len(body))
			if name == "size budget" {
				remaining--
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if name == "cancelled" {
				cancel()
			}
			got, err := ReadCodexImportInput(ctx, root, project, readerThread, readerLeaf, remaining)
			if err == nil || got.RootVerified || strings.Contains(err.Error(), "synthetic private marker") || strings.Contains(err.Error(), root) {
				t.Fatal("invalid evidence or private diagnostic")
			}
			if name == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatal("missing cancellation")
			}
		})
	}
}

// The public reader uses this same reopen-and-compare function. Exercise the
// exact boundary after a first read, without timing-based mutation tests.
func TestCodexImportReadRecheckRejectsPhysicalOrContentChange(t *testing.T) {
	for _, name := range []string{"unchanged", "same-inode content", "same-inode restored mtime", "append", "replacement", "symlink swap", "root replacement"} {
		t.Run(name, func(t *testing.T) {
			root, project, file, data := readerFixture(t)
			ctx := t.Context()
			f, rootInfo, err := openCodexImportFile(root, readerLeaf)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			before, err := regularCodexImportFile(f, maxCodexManifestBytes)
			if err != nil {
				t.Fatal(err)
			}
			digest, _, size, err := parseCodexImportFile(ctx, f, before.Size(), readerThread, project)
			if err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			edited := []byte(strings.Replace(string(data), "synthetic", "SYNTHETIC", 1))
			switch name {
			case "same-inode content", "same-inode restored mtime":
				must(os.WriteFile(file, edited, 0o600))
				if name == "same-inode restored mtime" {
					must(os.Chtimes(file, before.ModTime(), before.ModTime()))
				}
			case "append":
				must(os.WriteFile(file, append(data, []byte("{\"type\":\"event_msg\"}\n")...), 0o600))
			case "replacement":
				must(os.Rename(file, file+"-old"))
				must(os.WriteFile(file, data, 0o600))
			case "symlink swap":
				must(os.Rename(file, file+"-old"))
				must(os.Symlink(file+"-old", file))
			case "root replacement":
				must(os.Rename(root, root+"-old"))
				must(os.MkdirAll(filepath.Dir(file), 0o700))
				must(os.WriteFile(file, data, 0o600))
			}
			err = verifyCodexImportRead(ctx, root, readerLeaf, maxCodexManifestBytes, rootInfo, before, digest, size, readerThread, project)
			if (err == nil) != (name == "unchanged") {
				t.Fatalf("recheck result for %s: %v", name, err)
			}
		})
	}
}
