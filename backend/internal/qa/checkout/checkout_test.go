package checkout

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fixture(t *testing.T) (repo, path, sha string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	base := t.TempDir()
	repo = filepath.Join(base, "repo")
	path = filepath.Join(base, "qa")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "init", "-q")
	writeTest(t, repo, "src/main.txt", "original\n")
	writeTest(t, repo, ".gitignore", "ignored-source.txt\n")
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-qm", "fixture")
	sha = strings.TrimSpace(gitTest(t, repo, "rev-parse", "HEAD"))
	gitTest(t, repo, "worktree", "add", "--detach", path, sha)
	return
}

func gitTest(t *testing.T, path string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", path}, args...)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(e), "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git failed: %v: %s", err, out)
	}
	return string(out)
}
func writeTest(t *testing.T, root, path, content string) {
	t.Helper()
	dst := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyCleanLinkedCheckout(t *testing.T) {
	_, path, sha := fixture(t)
	if err := Verify(t.Context(), path, sha); err != nil {
		t.Fatal(err)
	}
}
func TestVerifyActualFileContent(t *testing.T) {
	for _, kind := range []string{"modified", "deleted", "untracked", "ignored", "assume-unchanged", "skip-worktree", "staged", "subdirectory"} {
		t.Run(kind, func(t *testing.T) {
			_, path, sha := fixture(t)
			switch kind {
			case "modified":
				writeTest(t, path, "src/main.txt", "changed\n")
			case "deleted":
				if err := os.Remove(filepath.Join(path, "src/main.txt")); err != nil {
					t.Fatal(err)
				}
			case "untracked":
				writeTest(t, path, "src/extra.txt", "untracked\n")
			case "ignored":
				writeTest(t, path, "ignored-source.txt", "fake-secret-DO-NOT-RETURN")
			case "assume-unchanged":
				gitTest(t, path, "update-index", "--assume-unchanged", "src/main.txt")
				writeTest(t, path, "src/main.txt", "changed\n")
			case "skip-worktree":
				gitTest(t, path, "update-index", "--skip-worktree", "src/main.txt")
				writeTest(t, path, "src/main.txt", "changed\n")
			case "staged":
				writeTest(t, path, "src/main.txt", "changed\n")
				gitTest(t, path, "add", "src/main.txt")
				writeTest(t, path, "src/main.txt", "original\n")
			case "subdirectory":
				path = filepath.Join(path, "src")
			}
			if err := Verify(t.Context(), path, sha); err == nil {
				t.Fatalf("accepted %s checkout at unchanged SHA", kind)
			} else if strings.Contains(err.Error(), "fake-secret") {
				t.Fatal("untracked content exposed")
			}
		})
	}
}
func TestVerifyNoSymlinkEscape(t *testing.T) {
	_, path, sha := fixture(t)
	outside := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(outside, []byte("fake-secret-DO-NOT-RETURN"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(path, "extra")); err != nil {
		t.Skip("symlink unavailable")
	}
	if err := Verify(t.Context(), path, sha); err == nil {
		t.Fatal("accepted extra symlink")
	} else if strings.Contains(err.Error(), "fake-secret") {
		t.Fatal("content exposed")
	}
}
func TestVerifyRejectsOrdinaryRepo(t *testing.T) {
	repo, _, sha := fixture(t)
	gitTest(t, repo, "checkout", "--detach", sha)
	if err := Verify(t.Context(), repo, sha); err == nil {
		t.Fatal("accepted ordinary repository at same HEAD")
	}
}

func TestInspectSnapshotAndOwnership(t *testing.T) {
	repo, path, sha := fixture(t)
	a, err := Inspect(t.Context(), path, repo, sha)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Inspect(t.Context(), path, repo, sha)
	if err != nil || a != b || a.Head != sha || a.Files != 2 || len(a.Digest) != 64 {
		t.Fatalf("inconsistent receipt: %+v %+v %v", a, b, err)
	}
	other, _, _ := fixture(t)
	if err := VerifyOwned(t.Context(), path, other, sha); err == nil {
		t.Fatal("accepted unrelated repository")
	}
	if err := VerifyOwned(t.Context(), path, "", sha); err == nil {
		t.Fatal("accepted missing repository identity")
	}
	if err := VerifyOwned(t.Context(), path, repo, sha); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyMetadataAndMode(t *testing.T) {
	repo, path, sha := fixture(t)
	t.Run("branch-at-same-sha", func(t *testing.T) {
		gitTest(t, path, "switch", "-c", "not-detached")
		if err := Verify(t.Context(), path, sha); err == nil {
			t.Fatal("accepted branch")
		}
		gitTest(t, path, "checkout", "--detach", sha)
	})
	t.Run("inherited-git-root-overrides", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
		t.Setenv("GIT_WORK_TREE", repo)
		if err := Verify(t.Context(), path, sha); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX mode only")
		}
		if err := os.Chmod(filepath.Join(path, "src/main.txt"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := Verify(t.Context(), path, sha); err == nil {
			t.Fatal("accepted modified executable bit")
		}
	})
}

func TestVerifyRejectsTrackedSymlinkEvenWhenGitClean(t *testing.T) {
	repo, _, _ := fixture(t)
	outside := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(outside, []byte("fake-secret-DO-NOT-RETURN"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "link")); err != nil {
		t.Skip("symlink unavailable")
	}
	gitTest(t, repo, "add", "link")
	gitTest(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-qm", "link")
	sha := strings.TrimSpace(gitTest(t, repo, "rev-parse", "HEAD"))
	path := filepath.Join(t.TempDir(), "linked")
	gitTest(t, repo, "worktree", "add", "--detach", path, sha)
	if err := Verify(t.Context(), path, sha); err == nil {
		t.Fatal("accepted tracked symlink")
	} else if strings.Contains(err.Error(), "fake-secret") {
		t.Fatal("content exposed")
	}
}

func TestVerifyRejectsMetadataSwapDuringInventory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("synthetic shell Git wrapper fixture")
	}
	repo, path, sha := fixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Both repositories contain the exact same immutable commit.
	other := filepath.Join(t.TempDir(), "other")
	gitTest(t, repo, "clone", "--quiet", "--no-local", repo, other)
	otherPath := filepath.Join(t.TempDir(), "other-qa")
	gitTest(t, other, "worktree", "add", "--detach", otherPath, sha)
	oldPointer := filepath.Join(path, ".git")
	newPointer := filepath.Join(otherPath, ".git")
	otherGitDir := strings.TrimSpace(gitTest(t, otherPath, "rev-parse", "--absolute-git-dir"))
	// Synthetic metadata only: make the second repository list the original
	// worktree path. Same SHA and detached state, different repository.
	if err := os.WriteFile(filepath.Join(otherGitDir, "gitdir"), []byte(oldPointer+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	quote := func(x string) string { return "'" + strings.ReplaceAll(x, "'", "'\\''") + "'" }
	script := "#!/bin/sh\n" + quote(realGit) + " \"$@\"\nrc=$?\nif [ \"$rc\" -eq 0 ]; then\n for arg do\n  if [ \"$arg\" = ls-tree ]; then cat " + quote(newPointer) + " > " + quote(oldPointer) + "; break; fi\n done\nfi\nexit \"$rc\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := VerifyOwned(t.Context(), path, repo, sha); err == nil {
		t.Fatal("accepted persistent checkout repository swap at same HEAD")
	}
}
