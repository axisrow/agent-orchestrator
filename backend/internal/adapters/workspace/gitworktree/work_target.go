package gitworktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const (
	localTargetMetadataLimit = 256 * 1024
	localTargetPatchLimit    = 2 * 1024 * 1024
	localTargetTimeout       = 15 * time.Second
)

var (
	// ErrLocalTargetInvalid identifies incomplete input or foreign Git topology.
	ErrLocalTargetInvalid = errors.New("local work target requires explicit repository, worktree and committed revisions")
	// ErrLocalTargetUnavailable identifies repository facts that cannot be read safely.
	ErrLocalTargetUnavailable = errors.New("local work target unavailable")
	// ErrLocalTargetStale identifies an observed ref or worktree that no longer matches.
	ErrLocalTargetStale = errors.New("local work target changed")
	// ErrLocalTargetIncomplete identifies evidence that exceeds the bounded review input.
	ErrLocalTargetIncomplete = errors.New("local work target evidence incomplete")
)

// LocalWorkTargetRequest is an internal, trusted request. The caller must
// establish repository and workspace ownership (for example via WorkspaceInfo)
// before invoking the resolver. Git worktree registration alone is not session
// authorization. Only an explicit local branch is accepted as the base.
type LocalWorkTargetRequest struct {
	RepositoryRoot string
	WorktreeRoot   string
	BaseRef        string
	BaseSHA        string
	HeadSHA        string
	// HeadBranch is required for a branch checkout. Empty means the caller
	// explicitly selected a detached checkout.
	HeadBranch string
}

// LocalWorkTarget contains immutable commit facts and a complete bounded
// committed diff. It never includes working-tree, staged, or untracked bytes.
// BaseSHA is the observed target branch tip; MergeBaseSHA is the diff base.
// The two are intentionally distinct. This is not a tested integration tree,
// a review verdict, a QA receipt, or permission to merge.
type LocalWorkTarget struct {
	RepositoryRoot string
	WorktreeRoot   string
	GitCommonDir   string
	BaseRef        string
	BaseSHA        string
	BaseTreeSHA    string
	HeadSHA        string
	HeadTreeSHA    string
	MergeBaseSHA   string
	HeadBranch     string
	Patch          string
	PatchSHA256    string
}

type localTargetDir struct {
	path string
	info os.FileInfo
}

func localTargetDirectory(path string) (localTargetDir, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") {
		return localTargetDir{}, ErrLocalTargetInvalid
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return localTargetDir{}, ErrLocalTargetUnavailable
	}
	info, err := os.Stat(physical)
	if err != nil || !info.IsDir() {
		return localTargetDir{}, ErrLocalTargetUnavailable
	}
	return localTargetDir{path: physical, info: info}, nil
}

func (d localTargetDir) same(other localTargetDir) bool {
	return os.SameFile(d.info, other.info)
}

// localTargetAttributes refuses repository-local mutable attribute overrides.
// Git's --attr-source only pins tree attributes; info/attributes has higher
// precedence. Inspect metadata only, never read attribute file contents.
func localTargetAttributes(dir localTargetDir) error {
	info := filepath.Join(dir.path, "info")
	parent, err := os.Lstat(info)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrLocalTargetUnavailable
	}
	if !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: ambiguous Git info directory", ErrLocalTargetIncomplete)
	}
	attributes, err := os.Lstat(filepath.Join(info, "attributes"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrLocalTargetUnavailable
	}
	if !attributes.Mode().IsRegular() || attributes.Size() != 0 {
		return fmt.Errorf("%w: mutable repository info attributes", ErrLocalTargetIncomplete)
	}
	return nil
}

// localTargetConfigState captures only names and file metadata, never config
// values. System/global config is disabled by the read transport. The local
// and per-worktree config may include more files; ask Git for effective keys
// with --includes, and reject unpinned diff/filter controls conservatively.
type localTargetConfigState struct {
	keys  [sha256.Size]byte
	files [2]os.FileInfo
}

func localTargetConfigFiles(common, private localTargetDir) ([2]os.FileInfo, error) {
	var files [2]os.FileInfo
	for i, path := range []string{filepath.Join(common.path, "config"), filepath.Join(private.path, "config.worktree")} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return files, ErrLocalTargetUnavailable
		}
		if !info.Mode().IsRegular() {
			return files, fmt.Errorf("%w: ambiguous local Git config", ErrLocalTargetIncomplete)
		}
		files[i] = info
	}
	return files, nil
}

func sameLocalTargetConfigFiles(a, b [2]os.FileInfo) bool {
	for i := range a {
		if a[i] == nil || b[i] == nil {
			if a[i] != nil || b[i] != nil {
				return false
			}
			continue
		}
		if !os.SameFile(a[i], b[i]) || a[i].Size() != b[i].Size() ||
			a[i].Mode() != b[i].Mode() || !a[i].ModTime().Equal(b[i].ModTime()) {
			return false
		}
	}
	return true
}

func localTargetConfigKeys(out string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	if !utf8.ValidString(out) || (out != "" && !strings.HasSuffix(out, "\x00")) {
		return zero, ErrLocalTargetIncomplete
	}
	keys := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for _, key := range keys {
		switch lower := strings.ToLower(key); {
		case lower == "diff.external", lower == "diff.submodule":
			// The committed diff command pins --no-ext-diff and
			// --submodule=short; these two settings cannot alter it.
		case strings.HasPrefix(lower, "diff."), strings.HasPrefix(lower, "filter."):
			// Do not return key names or values: local config is private.
			return zero, fmt.Errorf("%w: custom local diff/filter configuration", ErrLocalTargetIncomplete)
		}
	}
	sort.Strings(keys)
	return sha256.Sum256([]byte(strings.Join(keys, "\x00"))), nil
}

func observeLocalTargetConfig(read func(...string) (string, error), common, private localTargetDir) (localTargetConfigState, error) {
	var state localTargetConfigState
	files, err := localTargetConfigFiles(common, private)
	if err != nil {
		return state, err
	}
	// The effective list includes local and enabled per-worktree config.
	// An explicit --worktree query is invalid in ordinary multi-worktree
	// repositories without extensions.worktreeConfig.
	out, err := read("config", "--includes", "--null", "--name-only", "--list")
	if err != nil {
		return state, err
	}
	state.keys, err = localTargetConfigKeys(out)
	if err != nil {
		return state, err
	}
	state.files, err = localTargetConfigFiles(common, private)
	if err != nil {
		return state, err
	}
	if !sameLocalTargetConfigFiles(files, state.files) {
		return state, ErrLocalTargetStale
	}
	return state, nil
}

func (s localTargetConfigState) same(other localTargetConfigState) bool {
	return s.keys == other.keys && sameLocalTargetConfigFiles(s.files, other.files)
}

func fullLocalOID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for i := range value {
		if c := value[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ResolveLocalWorkTarget reads local Git objects only. It never fetches,
// changes a ref, checks out a commit, creates a worktree, or invokes a provider.
// The supplied binary must come from the trusted workspace adapter, not model
// or renderer input. Callers must re-resolve before admitting a verdict or
// mutating a ref: a ref can move after this function returns.
func ResolveLocalWorkTarget(ctx context.Context, gitBinary string, req LocalWorkTargetRequest) (LocalWorkTarget, error) {
	if gitBinary == "" || !strings.HasPrefix(req.BaseRef, "refs/heads/") ||
		!fullLocalOID(req.BaseSHA) || !fullLocalOID(req.HeadSHA) ||
		strings.ContainsAny(req.BaseRef+req.HeadBranch, "\x00\r\n") {
		return LocalWorkTarget{}, ErrLocalTargetInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, localTargetTimeout)
	defer cancel()
	repo, err := localTargetDirectory(req.RepositoryRoot)
	if err != nil {
		return LocalWorkTarget{}, err
	}
	worktree, err := localTargetDirectory(req.WorktreeRoot)
	if err != nil {
		return LocalWorkTarget{}, err
	}
	read := func(root string, args ...string) (string, error) {
		return localTargetGit(ctx, gitBinary, root, localTargetMetadataLimit, args...)
	}
	if _, err := read(repo.path, "check-ref-format", req.BaseRef); err != nil {
		if ctx.Err() != nil {
			return LocalWorkTarget{}, ctx.Err()
		}
		return LocalWorkTarget{}, ErrLocalTargetInvalid
	}
	// The root selected by the caller and the registered worktree must both
	// be actual top-level directories of the same Git common directory.
	var initialConfig []localTargetConfigState
	checkTopology := func() (localTargetDir, string, error) {
		var common localTargetDir
		var configs []localTargetConfigState
		for i, root := range []localTargetDir{repo, worktree} {
			out, err := read(root.path, "rev-parse", "--show-toplevel")
			if err != nil {
				return localTargetDir{}, "", err
			}
			top, err := localTargetDirectory(strings.TrimSuffix(strings.TrimSuffix(out, "\n"), "\r"))
			if err != nil || !root.same(top) {
				return localTargetDir{}, "", ErrLocalTargetStale
			}
			out, err = read(root.path, "rev-parse", "--path-format=absolute", "--git-common-dir")
			if err != nil {
				return localTargetDir{}, "", err
			}
			dir, err := localTargetDirectory(strings.TrimSuffix(strings.TrimSuffix(out, "\n"), "\r"))
			if err != nil {
				return localTargetDir{}, "", err
			}
			if i == 0 {
				common = dir
			} else if !common.same(dir) {
				return localTargetDir{}, "", ErrLocalTargetInvalid
			}
			if err := localTargetAttributes(dir); err != nil {
				return localTargetDir{}, "", err
			}
			// A linked worktree may have a separate private Git directory.
			// Inspect both actual locations, and repeat after reading the diff.
			out, err = read(root.path, "rev-parse", "--path-format=absolute", "--git-dir")
			if err != nil {
				return localTargetDir{}, "", err
			}
			private, err := localTargetDirectory(strings.TrimSuffix(strings.TrimSuffix(out, "\n"), "\r"))
			if err != nil {
				return localTargetDir{}, "", err
			}
			if err := localTargetAttributes(private); err != nil {
				return localTargetDir{}, "", err
			}
			config, err := observeLocalTargetConfig(func(args ...string) (string, error) {
				return read(root.path, args...)
			}, dir, private)
			if err != nil {
				return localTargetDir{}, "", err
			}
			configs = append(configs, config)
		}
		if initialConfig == nil {
			initialConfig = configs
		} else {
			for i, config := range configs {
				if !config.same(initialConfig[i]) {
					return localTargetDir{}, "", ErrLocalTargetStale
				}
			}
		}
		// Incomplete or locally rewritten ancestry cannot establish a full
		// merge base. Never fetch to repair it during local acceptance.
		shallow, err := read(repo.path, "rev-parse", "--is-shallow-repository")
		if err != nil {
			return localTargetDir{}, "", err
		}
		if strings.TrimSpace(shallow) != "false" {
			return localTargetDir{}, "", ErrLocalTargetIncomplete
		}
		if _, err := os.Lstat(filepath.Join(common.path, "info", "grafts")); err == nil {
			return localTargetDir{}, "", ErrLocalTargetIncomplete
		} else if !errors.Is(err, os.ErrNotExist) {
			return localTargetDir{}, "", ErrLocalTargetUnavailable
		}
		out, err := read(repo.path, "worktree", "list", "--porcelain")
		if err != nil {
			return localTargetDir{}, "", err
		}
		records, err := parseWorktreePorcelain(out)
		if err != nil {
			return localTargetDir{}, "", ErrLocalTargetUnavailable
		}
		var branch string
		matches := 0
		for _, record := range records {
			path, err := localTargetDirectory(record.Path)
			if err != nil || !worktree.same(path) {
				continue
			}
			matches++
			if record.Bare || record.Prunable || record.Head != req.HeadSHA ||
				(req.HeadBranch == "" && !record.Detached) ||
				(req.HeadBranch != "" && (record.Detached || record.Branch != req.HeadBranch)) {
				return localTargetDir{}, "", ErrLocalTargetStale
			}
			branch = record.Branch
		}
		if matches != 1 {
			return localTargetDir{}, "", ErrLocalTargetInvalid
		}
		return common, branch, nil
	}
	checkRefs := func() error {
		base, err := read(repo.path, "rev-parse", "--verify", "--end-of-options", req.BaseRef+"^{commit}")
		if err != nil {
			return err
		}
		head, err := read(worktree.path, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
		if err != nil {
			return err
		}
		if strings.TrimSpace(base) != req.BaseSHA || strings.TrimSpace(head) != req.HeadSHA {
			return ErrLocalTargetStale
		}
		return nil
	}
	common, branch, err := checkTopology()
	if err != nil {
		return LocalWorkTarget{}, err
	}
	if err := checkRefs(); err != nil {
		return LocalWorkTarget{}, err
	}
	readOID := func(args ...string) (string, error) {
		out, err := read(repo.path, args...)
		if err != nil {
			return "", err
		}
		oid := strings.TrimSpace(out)
		if !fullLocalOID(oid) {
			return "", ErrLocalTargetIncomplete // e.g. multiple merge bases
		}
		return oid, nil
	}
	baseTree, err := readOID("rev-parse", "--verify", "--end-of-options", req.BaseSHA+"^{tree}")
	if err != nil {
		return LocalWorkTarget{}, err
	}
	headTree, err := readOID("rev-parse", "--verify", "--end-of-options", req.HeadSHA+"^{tree}")
	if err != nil {
		return LocalWorkTarget{}, err
	}
	mergeBase, err := readOID("merge-base", "--all", req.BaseSHA, req.HeadSHA)
	if err != nil {
		return LocalWorkTarget{}, err
	}
	patch, err := localTargetGit(ctx, gitBinary, repo.path, localTargetPatchLimit,
		"--attr-source="+req.HeadSHA, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames",
		"--no-relative", "--src-prefix=a/", "--dst-prefix=b/", "--unified=3",
		"--ignore-submodules=none", "--submodule=short", "--binary", "--full-index", mergeBase, req.HeadSHA, "--")
	if err != nil {
		return LocalWorkTarget{}, err
	}
	if !utf8.ValidString(patch) || strings.IndexByte(patch, 0) >= 0 || strings.TrimSpace(patch) == "" {
		return LocalWorkTarget{}, ErrLocalTargetIncomplete
	}
	// A ref or worktree could have changed during the reads. Fail closed,
	// including physical common-directory replacement, rather than returning
	// a target which mixes facts from different observations.
	finalCommon, finalBranch, err := checkTopology()
	if err != nil {
		return LocalWorkTarget{}, err
	}
	if !common.same(finalCommon) || branch != finalBranch {
		return LocalWorkTarget{}, ErrLocalTargetStale
	}
	if err := checkRefs(); err != nil {
		return LocalWorkTarget{}, err
	}
	return LocalWorkTarget{
		RepositoryRoot: repo.path, WorktreeRoot: worktree.path, GitCommonDir: common.path,
		BaseRef: req.BaseRef, BaseSHA: req.BaseSHA, BaseTreeSHA: baseTree,
		HeadSHA: req.HeadSHA, HeadTreeSHA: headTree, MergeBaseSHA: mergeBase,
		HeadBranch: branch, Patch: patch, PatchSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(patch))),
	}, nil
}

type localTargetOutput struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (o *localTargetOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remain := o.limit - o.buf.Len(); remain > 0 {
		if remain < len(p) {
			p = p[:remain]
		}
		_, _ = o.buf.Write(p)
	} else {
		p = nil
	}
	o.truncated = o.truncated || len(p) < n
	return n, nil // drain bounded output, never block a git pipe
}

func localTargetEnv() []string {
	env := make([]string, 0, len(os.Environ())+8)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "GIT_") || strings.HasPrefix(upper, "GCM_") {
			continue // do not inherit alternate object stores, refs or config overrides
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=Never",
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ATTR_NOSYSTEM=1",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
}

// localTargetGit deliberately does not call the general workspace command
// runner: that runner also serves fetch/push and permits network protocols.
// Reuse AO's process/cancellation transport while enforcing the local-only
// object-read boundary and the same bounded-output pattern as workspace diff.
func localTargetGit(ctx context.Context, binary, root string, limit int, args ...string) (string, error) {
	global := make([]string, 0, 12+len(args))
	global = append(global, "--no-pager", "--no-optional-locks", "-c", "core.hooksPath="+os.DevNull,
		"-c", "diff.external=", "-c", "core.fsmonitor=false", "-c", "core.attributesFile="+os.DevNull, "-C", root)
	cmd := aoprocess.CommandContext(ctx, binary, append(global, args...)...)
	aoprocess.ConfigureTreeCancellation(cmd)
	cmd.WaitDelay = time.Second
	cmd.Env = localTargetEnv()
	out := &localTargetOutput{limit: limit}
	cmd.Stdout, cmd.Stderr = out, io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Do not expose paths/aliases or raw Git config error text as receipts.
		return "", fmt.Errorf("%w: %s", ErrLocalTargetUnavailable, args[0])
	}
	if out.truncated {
		return "", ErrLocalTargetIncomplete
	}
	return out.buf.String(), nil
}
