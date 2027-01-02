package gitworktree

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type localTargetFixture struct {
	git, repo, worktree string
	base, head, fork    string
}

func targetGitFixture(t *testing.T, git, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command(git, append([]string{"-C", root}, args...)...)
	cmd.Env = append(localTargetEnv(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func targetWriteFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeLocalTargetFixture(t *testing.T) localTargetFixture {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git is required for the local target fixture")
	}
	root := t.TempDir()
	repo, worktree := filepath.Join(root, "repository main"), filepath.Join(root, "worker tree")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	targetGitFixture(t, git, repo, "init", "--initial-branch=main")
	targetGitFixture(t, git, repo, "config", "user.name", "AO fixture")
	targetGitFixture(t, git, repo, "config", "user.email", "ao-fixture@example.invalid")
	targetGitFixture(t, git, repo, "config", "core.autocrlf", "false")
	targetWriteFixture(t, filepath.Join(repo, "feature.txt"), "common original\n")
	targetGitFixture(t, git, repo, "add", "feature.txt")
	targetGitFixture(t, git, repo, "commit", "-m", "common")
	fork := targetGitFixture(t, git, repo, "rev-parse", "HEAD")
	targetGitFixture(t, git, repo, "worktree", "add", "-b", "worker", worktree, "main")
	targetWriteFixture(t, filepath.Join(worktree, "feature.txt"), "committed worker change\n")
	targetGitFixture(t, git, worktree, "commit", "-am", "worker")
	head := targetGitFixture(t, git, worktree, "rev-parse", "HEAD")
	targetWriteFixture(t, filepath.Join(repo, "base-only.txt"), "base branch advanced\n")
	targetGitFixture(t, git, repo, "add", "base-only.txt")
	targetGitFixture(t, git, repo, "commit", "-m", "advance base")
	base := targetGitFixture(t, git, repo, "rev-parse", "HEAD")
	return localTargetFixture{git: git, repo: repo, worktree: worktree, base: base, head: head, fork: fork}
}

func (f localTargetFixture) request() LocalWorkTargetRequest {
	return LocalWorkTargetRequest{
		RepositoryRoot: f.repo, WorktreeRoot: f.worktree,
		BaseRef: "refs/heads/main", BaseSHA: f.base, HeadSHA: f.head,
		HeadBranch: "worker",
	}
}

func TestResolveLocalWorkTargetCommittedNoRemote(t *testing.T) {
	f := makeLocalTargetFixture(t)
	if remote := targetGitFixture(t, f.git, f.repo, "remote", "-v"); remote != "" {
		t.Fatalf("fixture must have no remote: %q", remote)
	}
	// The mutable workspace is NOT the review artifact. Dirty staged and
	// untracked changes must not enter the committed patch or be modified.
	targetWriteFixture(t, filepath.Join(f.worktree, "feature.txt"), "dirty staged text\n")
	targetGitFixture(t, f.git, f.worktree, "add", "feature.txt")
	targetWriteFixture(t, filepath.Join(f.worktree, "untracked.txt"), "untracked text\n")
	before := targetGitFixture(t, f.git, f.worktree, "status", "--porcelain")
	refsBefore := targetGitFixture(t, f.git, f.repo, "show-ref")
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, f.request())
	if err != nil {
		t.Fatal(err)
	}
	if target.BaseSHA != f.base || target.HeadSHA != f.head || target.MergeBaseSHA != f.fork ||
		target.HeadBranch != "worker" || target.BaseRef != "refs/heads/main" {
		t.Fatalf("wrong target identity: base=%s head=%s mergeBase=%s branch=%s", target.BaseSHA, target.HeadSHA, target.MergeBaseSHA, target.HeadBranch)
	}
	if target.PatchSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(target.Patch))) {
		t.Fatal("patch evidence digest does not match exact bytes")
	}
	if target.BaseTreeSHA != targetGitFixture(t, f.git, f.repo, "rev-parse", f.base+"^{tree}") ||
		target.HeadTreeSHA != targetGitFixture(t, f.git, f.repo, "rev-parse", f.head+"^{tree}") {
		t.Fatal("target tree IDs do not identify the committed revisions")
	}
	if !strings.Contains(target.Patch, "+committed worker change") ||
		strings.Contains(target.Patch, "dirty staged text") ||
		strings.Contains(target.Patch, "untracked text") ||
		strings.Contains(target.Patch, "base branch advanced") {
		t.Fatal("patch is not the committed merge-base-to-head diff")
	}
	if after := targetGitFixture(t, f.git, f.worktree, "status", "--porcelain"); after != before {
		t.Fatalf("workspace changed: before %q after %q", before, after)
	}
	if after := targetGitFixture(t, f.git, f.repo, "show-ref"); after != refsBefore {
		t.Fatal("resolver changed Git refs")
	}
}

func TestResolveLocalWorkTargetRejectsStaleOrForeign(t *testing.T) {
	f := makeLocalTargetFixture(t)
	g := makeLocalTargetFixture(t)
	cases := []struct {
		name string
		edit func(*LocalWorkTargetRequest)
		want error
	}{
		{"stale base", func(r *LocalWorkTargetRequest) { r.BaseSHA = f.fork }, ErrLocalTargetStale},
		{"stale head", func(r *LocalWorkTargetRequest) { r.HeadSHA = f.fork }, ErrLocalTargetStale},
		{"wrong branch", func(r *LocalWorkTargetRequest) { r.HeadBranch = "other" }, ErrLocalTargetStale},
		{"implicit branch", func(r *LocalWorkTargetRequest) { r.HeadBranch = "" }, ErrLocalTargetStale},
		{"foreign repository", func(r *LocalWorkTargetRequest) { r.RepositoryRoot = g.repo }, ErrLocalTargetInvalid},
		{"foreign worktree", func(r *LocalWorkTargetRequest) { r.WorktreeRoot = g.worktree }, ErrLocalTargetInvalid},
		{"missing path", func(r *LocalWorkTargetRequest) { r.WorktreeRoot = filepath.Join(f.repo, "not-there") }, ErrLocalTargetUnavailable},
		{"short head", func(r *LocalWorkTargetRequest) { r.HeadSHA = f.head[:8] }, ErrLocalTargetInvalid},
		{"not local base", func(r *LocalWorkTargetRequest) { r.BaseRef = "refs/remotes/origin/main" }, ErrLocalTargetInvalid},
		{"revision expression", func(r *LocalWorkTargetRequest) { r.BaseRef += "^{commit}" }, ErrLocalTargetInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := f.request()
			tc.edit(&req)
			target, err := ResolveLocalWorkTarget(context.Background(), f.git, req)
			if !errors.Is(err, tc.want) || target.Patch != "" || target.HeadSHA != "" {
				t.Fatalf("target returned or wrong refusal: err=%v head=%q", err, target.HeadSHA)
			}
		})
	}
}

func TestResolveLocalWorkTargetExplicitDetachedRepository(t *testing.T) {
	f := makeLocalTargetFixture(t)
	// A user-selected local repository itself may be detached. It still shares
	// the same common directory and has a positive registered HEAD observation.
	targetGitFixture(t, f.git, f.repo, "checkout", "--detach", f.head)
	req := f.request()
	req.WorktreeRoot, req.HeadBranch = f.repo, ""
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, req)
	if err != nil || target.HeadSHA != f.head || target.HeadBranch != "" {
		t.Fatalf("detached root rejected: %v", err)
	}
}

func TestResolveLocalWorkTargetIgnoresAmbientGitAndReplacementObjects(t *testing.T) {
	f := makeLocalTargetFixture(t)
	g := makeLocalTargetFixture(t)
	// If invoked, this external diff program fails. The resolver must neither
	// run it nor honor a worktree/alternate Git environment from its process.
	targetGitFixture(t, f.git, f.repo, "config", "diff.external", "ao-nonexistent-diff-tool")
	targetGitFixture(t, f.git, f.repo, "replace", f.head, f.fork)
	t.Setenv("GIT_DIR", filepath.Join(g.repo, ".git"))
	t.Setenv("GIT_WORK_TREE", g.repo)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "diff.external")
	t.Setenv("GIT_CONFIG_VALUE_0", "ao-nonexistent-diff-tool")
	t.Setenv("GIT_NO_REPLACE_OBJECTS", "0")
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, f.request())
	if err != nil || target.HeadSHA != f.head || !strings.Contains(target.Patch, "+committed worker change") {
		t.Fatalf("review target was affected by inherited Git state: %v", err)
	}
}

func TestResolveLocalWorkTargetIncompleteAndCancelled(t *testing.T) {
	f := makeLocalTargetFixture(t)
	targetWriteFixture(t, filepath.Join(f.worktree, "large.txt"), strings.Repeat("x\n", localTargetPatchLimit))
	targetGitFixture(t, f.git, f.worktree, "add", "large.txt")
	targetGitFixture(t, f.git, f.worktree, "commit", "-m", "large")
	req := f.request()
	req.HeadSHA = targetGitFixture(t, f.git, f.worktree, "rev-parse", "HEAD")
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, req)
	if !errors.Is(err, ErrLocalTargetIncomplete) || target.Patch != "" {
		t.Fatalf("partial patch accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target, err = ResolveLocalWorkTarget(ctx, f.git, req)
	if !errors.Is(err, context.Canceled) || target.Patch != "" {
		t.Fatalf("cancelled target accepted: %v", err)
	}
}

func TestResolveLocalWorkTargetRechecksBaseAfterPatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture; all other local Git target checks are portable")
	}
	f := makeLocalTargetFixture(t)
	wrapper := filepath.Join(t.TempDir(), "git-fixture")
	// The only writer is this disposable fixture. After the genuine git diff
	// returns, move the local base to the earlier commit before the final
	// observation. Resolver must refuse the now stale target.
	script := `#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "diff" ]; then
    "$AO_TEST_REAL_GIT" "$@"
    rc=$?
    "$AO_TEST_REAL_GIT" -C "$AO_TEST_REPOSITORY" update-ref refs/heads/main "$AO_TEST_PREVIOUS_BASE" || exit 99
    exit "$rc"
  fi
done
exec "$AO_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AO_TEST_REAL_GIT", f.git)
	t.Setenv("AO_TEST_REPOSITORY", f.repo)
	t.Setenv("AO_TEST_PREVIOUS_BASE", f.fork)
	target, err := ResolveLocalWorkTarget(context.Background(), wrapper, f.request())
	if !errors.Is(err, ErrLocalTargetStale) || target.Patch != "" {
		t.Fatalf("changed base admitted: %v", err)
	}
}

func TestResolveLocalWorkTargetUsesCommittedAttributes(t *testing.T) {
	f := makeLocalTargetFixture(t)
	// Dirty attributes in the checked-out repository must not rewrite a
	// committed change into a binary patch or alter the evidence producer.
	targetWriteFixture(t, filepath.Join(f.repo, ".gitattributes"), "feature.txt -diff\n")
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, f.request())
	if err != nil || !strings.Contains(target.Patch, "+committed worker change") ||
		strings.Contains(target.Patch, "GIT binary patch") {
		t.Fatalf("committed patch was influenced by dirty attributes: %v", err)
	}
}

func TestResolveLocalWorkTargetRejectsUnprovableHistory(t *testing.T) {
	for _, mode := range []string{"shallow", "graft"} {
		t.Run(mode, func(t *testing.T) {
			f := makeLocalTargetFixture(t)
			// A shallow boundary or graft may hide other merge bases even when
			// this particular history still yields one. Do not fetch or certify
			// a full-history comparison on those metadata.
			switch mode {
			case "shallow":
				targetWriteFixture(t, filepath.Join(f.repo, ".git", "shallow"), f.fork+"\n")
			case "graft":
				targetWriteFixture(t, filepath.Join(f.repo, ".git", "info", "grafts"), f.head+" "+f.fork+"\n")
			}
			target, err := ResolveLocalWorkTarget(context.Background(), f.git, f.request())
			if !errors.Is(err, ErrLocalTargetIncomplete) || target.Patch != "" {
				t.Fatalf("unprovable history admitted: %v", err)
			}
		})
	}
}

func TestResolveLocalWorkTargetRejectsMutableInfoAttributes(t *testing.T) {
	for _, mode := range []string{"common", "worktree", "symlink", "parent-symlink", "empty"} {
		t.Run(mode, func(t *testing.T) {
			f := makeLocalTargetFixture(t)
			info := filepath.Join(f.repo, ".git", "info")
			if mode == "worktree" {
				dir := targetGitFixture(t, f.git, f.worktree, "rev-parse", "--path-format=absolute", "--git-dir")
				info = filepath.Join(dir, "info")
			}
			if err := os.MkdirAll(info, 0o700); err != nil {
				t.Fatal(err)
			}
			attr := filepath.Join(info, "attributes")
			switch mode {
			case "symlink":
				empty := filepath.Join(t.TempDir(), "empty")
				targetWriteFixture(t, empty, "")
				if err := os.Symlink(empty, attr); err != nil {
					t.Skipf("symlink fixture unavailable: %v", err)
				}
			case "parent-symlink":
				// The parent itself is mutable even when the linked target has no attributes.
				if err := os.Rename(info, info+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), info); err != nil {
					t.Skipf("symlink fixture unavailable: %v", err)
				}
			case "empty":
				targetWriteFixture(t, attr, "")
			default:
				targetWriteFixture(t, attr, "feature.txt -diff\n")
			}
			target, err := ResolveLocalWorkTarget(context.Background(), f.git, f.request())
			if mode == "empty" {
				if err != nil || !strings.Contains(target.Patch, "+committed worker change") {
					t.Fatalf("empty regular info attributes should not override committed patch: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrLocalTargetIncomplete) || target.Patch != "" {
				t.Fatalf("mutable info attributes admitted: %v", err)
			}
		})
	}
}

func TestResolveLocalWorkTargetRechecksInfoAttributesAfterPatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture; info attribute guards themselves are portable")
	}
	f := makeLocalTargetFixture(t)
	wrapper := filepath.Join(t.TempDir(), "git-fixture")
	script := `#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "diff" ]; then
    "$AO_TEST_REAL_GIT" "$@"
    rc=$?
    printf '%s\n' 'feature.txt -diff' > "$AO_TEST_INFO_ATTRIBUTES" || exit 99
    exit "$rc"
  fi
done
exec "$AO_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AO_TEST_REAL_GIT", f.git)
	t.Setenv("AO_TEST_INFO_ATTRIBUTES", filepath.Join(f.repo, ".git", "info", "attributes"))
	target, err := ResolveLocalWorkTarget(context.Background(), wrapper, f.request())
	if !errors.Is(err, ErrLocalTargetIncomplete) || target.Patch != "" {
		t.Fatalf("new mutable info attributes admitted: %v", err)
	}
}

func TestResolveLocalWorkTargetPinsSubmoduleAndGlobalConfig(t *testing.T) {
	f := makeLocalTargetFixture(t)
	// A gitlink is committed evidence, not an instruction to fetch a
	// submodule. Even local diff.submodule configuration must not change its
	// presentation from the explicit short immutable object-ID diff.
	targetGitFixture(t, f.git, f.worktree, "update-index", "--add", "--cacheinfo", "160000,"+f.head+",vendor")
	targetGitFixture(t, f.git, f.worktree, "commit", "-m", "gitlink")
	req := f.request()
	req.HeadSHA = targetGitFixture(t, f.git, f.worktree, "rev-parse", "HEAD")
	targetGitFixture(t, f.git, f.repo, "config", "diff.submodule", "log")
	home := t.TempDir()
	targetWriteFixture(t, filepath.Join(home, ".gitconfig"), "[diff]\n\tsubmodule = log\n")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, req)
	if err != nil || !strings.Contains(target.Patch, "+Subproject commit "+f.head) {
		t.Fatalf("gitlink not represented by exact short object evidence: %v", err)
	}
	for _, entry := range localTargetEnv() {
		if strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") && entry != "GIT_CONFIG_GLOBAL="+os.DevNull {
			t.Fatalf("unexpected ambient Git global config: %q", entry)
		}
	}
}

func TestResolveLocalWorkTargetRejectsUnpinnedLocalDiffConfig(t *testing.T) {
	for _, mode := range []string{"named-driver", "worktree-driver", "included-driver", "filter"} {
		t.Run(mode, func(t *testing.T) {
			f := makeLocalTargetFixture(t)
			targetWriteFixture(t, filepath.Join(f.worktree, ".gitattributes"), "feature.txt diff=fixture\n")
			targetGitFixture(t, f.git, f.worktree, "add", ".gitattributes")
			targetGitFixture(t, f.git, f.worktree, "commit", "-m", "committed attributes")
			req := f.request()
			req.HeadSHA = targetGitFixture(t, f.git, f.worktree, "rev-parse", "HEAD")
			switch mode {
			case "named-driver":
				targetGitFixture(t, f.git, f.repo, "config", "--local", "diff.fixture.binary", "true")
			case "worktree-driver":
				targetGitFixture(t, f.git, f.repo, "config", "--local", "extensions.worktreeConfig", "true")
				targetGitFixture(t, f.git, f.worktree, "config", "--worktree", "diff.fixture.binary", "true")
			case "included-driver":
				config := filepath.Join(t.TempDir(), "included.conf")
				targetWriteFixture(t, config, "[diff \"fixture\"]\n\tbinary = true\n")
				targetGitFixture(t, f.git, f.repo, "config", "--local", "include.path", config)
			case "filter":
				targetGitFixture(t, f.git, f.repo, "config", "--local", "filter.fixture.clean", "AO_FIXTURE_VALUE_NOT_A_RECEIPT")
			}
			target, err := ResolveLocalWorkTarget(context.Background(), f.git, req)
			if !errors.Is(err, ErrLocalTargetIncomplete) || target.Patch != "" ||
				strings.Contains(err.Error(), "AO_FIXTURE_VALUE_NOT_A_RECEIPT") {
				t.Fatalf("unpinned diff config admitted or disclosed: %v", err)
			}
		})
	}
}

func TestResolveLocalWorkTargetRechecksLocalConfigAfterPatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture; config guards themselves are portable")
	}
	for _, mode := range []string{"new-driver", "same-key-value"} {
		t.Run(mode, func(t *testing.T) {
			f := makeLocalTargetFixture(t)
			key, value := "diff.fixture.binary", "true"
			if mode == "same-key-value" {
				key, value = "diff.submodule", "log"
				targetGitFixture(t, f.git, f.repo, "config", "--local", key, "short")
			}
			wrapper := filepath.Join(t.TempDir(), "git-fixture")
			script := `#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "diff" ]; then
    "$AO_TEST_REAL_GIT" "$@"
    rc=$?
    "$AO_TEST_REAL_GIT" -C "$AO_TEST_REPOSITORY" config --local "$AO_TEST_CONFIG_KEY" "$AO_TEST_CONFIG_VALUE" || exit 99
    exit "$rc"
  fi
done
exec "$AO_TEST_REAL_GIT" "$@"
`
			if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AO_TEST_REAL_GIT", f.git)
			t.Setenv("AO_TEST_REPOSITORY", f.repo)
			t.Setenv("AO_TEST_CONFIG_KEY", key)
			t.Setenv("AO_TEST_CONFIG_VALUE", value)
			target, err := ResolveLocalWorkTarget(context.Background(), wrapper, f.request())
			want := ErrLocalTargetIncomplete
			if mode == "same-key-value" {
				want = ErrLocalTargetStale
			}
			if !errors.Is(err, want) || target.Patch != "" {
				t.Fatalf("changed local config admitted: %v", err)
			}
		})
	}
}
