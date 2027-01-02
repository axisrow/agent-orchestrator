// Package checkout verifies the working tree of an acceptance session.
package checkout

import (
	"context"
	"crypto/sha1" //nolint:gosec // Git object format, not a signature.
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// Snapshot describes bytes observed in the QA checkout, not a running build
// or the identity of any executable. No source content or paths are returned.
type Snapshot struct {
	Head   string
	Digest string
	Files  int
}

// Verify preserves the existing launch/restore check. The workspace adapter
// owns the path; the report boundary also verifies the expected repository.
func Verify(ctx context.Context, path, sha string) error {
	_, err := Inspect(ctx, path, "", sha)
	return err
}

// VerifyOwned binds the report to the repository recorded for its QA session.
func VerifyOwned(ctx context.Context, path, repo, sha string) error {
	if repo == "" {
		return fmt.Errorf("QA checkout repository missing")
	}
	_, err := Inspect(ctx, path, repo, sha)
	return err
}

// Inspect compares the raw checkout against the immutable commit tree, not
// Git's index flags or ignore rules. QA build output belongs outside this
// checkout. Untracked files (including ignored files) are never opened.
func Inspect(ctx context.Context, path, repo, sha string) (result Snapshot, retErr error) {
	if path == "" || (len(sha) != 40 && len(sha) != 64) {
		return result, fmt.Errorf("QA checkout or target SHA missing")
	}
	if _, err := hex.DecodeString(sha); err != nil || sha != strings.ToLower(sha) {
		return result, fmt.Errorf("invalid QA target SHA")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return result, fmt.Errorf("QA checkout unavailable")
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return result, fmt.Errorf("QA checkout unavailable")
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return result, fmt.Errorf("QA checkout unavailable")
	}
	defer func() {
		if err := root.Close(); err != nil && retErr == nil {
			result = Snapshot{}
			retErr = fmt.Errorf("QA checkout unavailable")
		}
	}()
	original, err := root.Stat(".")
	if err != nil || !original.IsDir() {
		return result, fmt.Errorf("QA checkout unavailable")
	}
	// Only the root's linked-worktree metadata file may be outside the tree
	// inventory. A normal repository or symlink is not a QA worktree.
	dotgit, err := root.Lstat(".git")
	if err != nil || !dotgit.Mode().IsRegular() {
		return result, fmt.Errorf("QA checkout must be a linked worktree")
	}
	git := func(dir string, args ...string) (string, error) {
		cmd := aoprocess.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-C", dir}, args...)...)
		// Inherited GIT_DIR, GIT_WORK_TREE, alternate object/index variables, or
		// injected Git config must not choose a different checkout.
		for _, e := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(e), "GIT_") {
				cmd.Env = append(cmd.Env, e)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
		out, err := cmd.Output()
		return string(out), err
	}
	query := func(dir string, args ...string) (string, error) {
		out, err := git(dir, args...)
		return strings.TrimRight(out, "\r\n"), err
	}
	top, err := query(canonical, "rev-parse", "--show-toplevel")
	if err != nil || !sameDirectory(canonical, top) {
		return result, fmt.Errorf("QA checkout root mismatch")
	}
	common, err := query(canonical, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return result, fmt.Errorf("QA checkout repository unavailable")
	}
	gitDir, err := query(canonical, "rev-parse", "--absolute-git-dir")
	if err != nil || sameDirectory(common, gitDir) {
		return result, fmt.Errorf("QA checkout must be a linked worktree")
	}
	commonInfo, err := os.Stat(common)
	if err != nil || !commonInfo.IsDir() {
		return result, fmt.Errorf("QA checkout repository unavailable")
	}
	gitDirInfo, err := os.Stat(gitDir)
	if err != nil || !gitDirInfo.IsDir() {
		return result, fmt.Errorf("QA checkout metadata unavailable")
	}
	sameOriginalDir := func(path string, original fs.FileInfo) bool {
		if path == "" {
			return false
		}
		info, err := os.Stat(path)
		return err == nil && info.IsDir() && os.SameFile(original, info)
	}
	verifyIdentity := func() error {
		current, err := os.Stat(canonical)
		if err != nil || !os.SameFile(original, current) {
			return fmt.Errorf("QA checkout root changed")
		}
		// The linked-worktree metadata file itself may remain at the same
		// inode while its pointer changes. Re-read all physical identities
		// on both sides of the inventory, including the recorded repository.
		metadata, err := root.Lstat(".git")
		if err != nil || !metadata.Mode().IsRegular() || !os.SameFile(dotgit, metadata) {
			return fmt.Errorf("QA checkout metadata changed")
		}
		top, err := query(canonical, "rev-parse", "--show-toplevel")
		if err != nil || !sameOriginalDir(top, original) {
			return fmt.Errorf("QA checkout root mismatch")
		}
		currentCommon, err := query(canonical, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil || !sameOriginalDir(currentCommon, commonInfo) {
			return fmt.Errorf("QA checkout repository changed")
		}
		currentGitDir, err := query(canonical, "rev-parse", "--absolute-git-dir")
		if err != nil || !sameOriginalDir(currentGitDir, gitDirInfo) {
			return fmt.Errorf("QA checkout metadata changed")
		}
		if repo != "" {
			expected, err := query(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
			if err != nil || !sameOriginalDir(expected, commonInfo) {
				return fmt.Errorf("QA checkout repository mismatch")
			}
		}
		head, err := query(canonical, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil || head != sha {
			return fmt.Errorf("QA checkout HEAD mismatch")
		}
		branch, err := query(canonical, "branch", "--show-current")
		if err != nil || branch != "" {
			return fmt.Errorf("QA checkout HEAD must be detached")
		}
		listing, err := git(canonical, "worktree", "list", "--porcelain", "-z")
		if err != nil || !registeredDetachedWorktree(listing, canonical, sha) {
			return fmt.Errorf("QA checkout registration mismatch")
		}
		if _, err := git(canonical, "diff", "--cached", "--quiet", "--no-ext-diff", "HEAD", "--"); err != nil {
			return fmt.Errorf("QA checkout index differs from target")
		}
		return nil
	}
	if err := verifyIdentity(); err != nil {
		return result, err
	}
	tree, err := git(canonical, "ls-tree", "-r", "-z", "--full-tree", sha)
	if err != nil {
		return result, fmt.Errorf("QA commit tree unavailable")
	}
	entries := make(map[string]treeEntry)
	for _, line := range strings.Split(tree, "\x00") {
		if line == "" {
			continue
		}
		header, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") || len(fields[2]) != len(sha) || !fs.ValidPath(name) || name == "." || name == ".git" {
			return result, fmt.Errorf("unsupported QA commit tree entry")
		}
		if _, err := hex.DecodeString(fields[2]); err != nil {
			return result, fmt.Errorf("invalid QA commit object")
		}
		if _, exists := entries[name]; exists {
			return result, fmt.Errorf("ambiguous QA commit tree")
		}
		entries[name] = treeEntry{mode: fields[0], oid: fields[2]}
	}
	// WalkDir visits paths in lexical order. The digest includes actual
	// verified file bytes (through their individual SHA256s), not only the HEAD.
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "ao-qa-checkout-v1\x00%s\x00", sha)
	seen := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return fmt.Errorf("QA checkout inventory unavailable")
		}
		if name == "." {
			return nil
		}
		info, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("QA checkout entry unavailable")
		}
		if name == ".git" {
			if !info.Mode().IsRegular() || !os.SameFile(dotgit, info) {
				return fmt.Errorf("QA checkout metadata changed")
			}
			return nil
		}
		if info.IsDir() {
			return nil
		}
		entry, ok := entries[name]
		if !ok {
			return fmt.Errorf("QA checkout contains untracked content")
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("QA checkout contains unsupported file type")
		}
		if runtime.GOOS != "windows" && (info.Mode().Perm()&0o100 != 0) != (entry.mode == "100755") {
			return fmt.Errorf("QA checkout file mode differs from target")
		}
		contentHash, ok := verifiedBlob(ctx, root, name, info, entry.oid)
		if !ok {
			return fmt.Errorf("QA checkout file differs from target")
		}
		_, _ = fmt.Fprintf(digest, "%s\x00%s\x00%s\x00", name, entry.mode, contentHash)
		seen++
		return nil
	})
	if err != nil {
		return result, err
	}
	if seen != len(entries) {
		return result, fmt.Errorf("QA checkout is missing tracked content")
	}
	if err := verifyIdentity(); err != nil {
		return result, err
	}
	return Snapshot{Head: sha, Digest: hex.EncodeToString(digest.Sum(nil)), Files: seen}, nil
}

type treeEntry struct{ mode, oid string }

func sameDirectory(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	x, e := os.Stat(a)
	y, f := os.Stat(b)
	return e == nil && f == nil && x.IsDir() && y.IsDir() && os.SameFile(x, y)
}

func registeredDetachedWorktree(listing, path, sha string) bool {
	// Each record is terminated by an empty NUL-delimited field.
	for _, record := range strings.Split(listing, "\x00\x00") {
		var root, head string
		detached := false
		for _, field := range strings.Split(record, "\x00") {
			if v, ok := strings.CutPrefix(field, "worktree "); ok {
				root = v
			}
			if v, ok := strings.CutPrefix(field, "HEAD "); ok {
				head = v
			}
			if field == "detached" {
				detached = true
			}
		}
		if detached && head == sha && sameDirectory(root, path) {
			return true
		}
	}
	return false
}

func verifiedBlob(ctx context.Context, root *os.Root, name string, before fs.FileInfo, oid string) (digest string, verified bool) {
	file, err := root.Open(name)
	if err != nil {
		return "", false
	}
	defer func() {
		if err := file.Close(); err != nil {
			digest, verified = "", false
		}
	}()
	current, err := file.Stat()
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(before, current) || before.Size() != current.Size() {
		return "", false
	}
	var h hash.Hash = sha1.New() //nolint:gosec // Git object format, not a signature.
	if len(oid) == 64 {
		h = sha256.New()
	}
	_, _ = fmt.Fprintf(h, "blob %d\x00", current.Size())
	content := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, content), io.LimitReader(contextReader{ctx, file}, current.Size()+1))
	if err != nil || n != current.Size() {
		return "", false
	}
	after, err := root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(current, after) || after.Size() != current.Size() || !after.ModTime().Equal(current.ModTime()) || after.Mode() != current.Mode() {
		return "", false
	}
	return hex.EncodeToString(content.Sum(nil)), hex.EncodeToString(h.Sum(nil)) == oid
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
