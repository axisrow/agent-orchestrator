//go:build linux || darwin

package nativeconfig

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const maxCodexImportRecord = 1024 * 1024

// ReadCodexImportInput reads only an explicitly selected active rollout beneath
// a trusted canonical provider root. It does not discover files or establish
// ownership or complete inventory. Unknown platforms and compressed files are
// refused rather than producing unverified metadata. No transcript is returned.
func ReadCodexImportInput(ctx context.Context, providerRoot, projectRoot, threadID, relative string, remaining int64) (CodexImportInput, error) {
	if ctx == nil || !canonicalImportRoot(providerRoot) || !canonicalImportRoot(projectRoot) ||
		!validCodexImportID(threadID) || strings.ToLower(threadID) != threadID ||
		!safeCodexImportPath(relative) || !strings.HasSuffix(relative, ".jsonl") ||
		!codexManifestFile.MatchString(path.Base(relative)) || CodexRolloutThread(path.Base(relative)) != threadID ||
		remaining <= 0 || remaining > maxCodexManifestBytes {
		return CodexImportInput{}, errCodexImportInput
	}
	if err := ctx.Err(); err != nil {
		return CodexImportInput{}, err
	}
	f, rootInfo, err := openCodexImportFile(providerRoot, relative)
	if err != nil {
		return CodexImportInput{}, errCodexImportInput
	}
	defer func() { _ = f.Close() }()
	before, err := regularCodexImportFile(f, remaining)
	if err != nil {
		return CodexImportInput{}, errCodexImportInput
	}
	digest, metadata, size, err := parseCodexImportFile(ctx, f, before.Size(), threadID, projectRoot)
	if err != nil {
		return CodexImportInput{}, err
	}
	after, err := regularCodexImportFile(f, remaining)
	if err != nil || !sameCodexImportFile(before, after) || size != before.Size() {
		return CodexImportInput{}, errCodexImportInput
	}
	// Re-open through the same no-follow path rather than trusting a pathname
	// stat. Compare the physical root/file and hash another bounded read.
	// This detects observed changes; it is not a lock against later mutation.
	if err := verifyCodexImportRead(ctx, providerRoot, relative, remaining, rootInfo, before, digest, size, threadID, projectRoot); err != nil {
		return CodexImportInput{}, err
	}
	if match := codexManifestFile.FindStringSubmatch(path.Base(relative)); match[3] == "" && metadata == nil {
		return CodexImportInput{}, errCodexImportInput
	}
	return CodexImportInput{
		RelativePath: relative, Size: size, SHA256: digest,
		RootVerified: true, Regular: true, Metadata: metadata,
	}, nil
}

func verifyCodexImportRead(ctx context.Context, providerRoot, relative string, remaining int64, rootInfo, before os.FileInfo, digest string, size int64, threadID, projectRoot string) error {
	current, currentRoot, err := openCodexImportFile(providerRoot, relative)
	if err != nil {
		return errCodexImportInput
	}
	defer func() { _ = current.Close() }()
	currentBefore, err := regularCodexImportFile(current, remaining)
	if err != nil || !os.SameFile(rootInfo, currentRoot) || !sameCodexImportFile(before, currentBefore) {
		return errCodexImportInput
	}
	check, _, n, err := parseCodexImportFile(ctx, current, currentBefore.Size(), threadID, projectRoot)
	if err != nil {
		return err
	}
	currentAfter, err := regularCodexImportFile(current, remaining)
	if err != nil || !sameCodexImportFile(currentBefore, currentAfter) || n != size || check != digest {
		return errCodexImportInput
	}
	return nil
}

// Open each component relative to an already opened directory. Unlike a
// pre-stat then open path, O_NOFOLLOW refuses even a racing symlink. Nonblocking
// open avoids waiting on a racing FIFO before fstat rejects it.
func openCodexImportFile(root, relative string) (*os.File, os.FileInfo, error) {
	const dirs = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_DIRECTORY | unix.O_NOFOLLOW
	fd, err := unix.Open("/", dirs, 0)
	if err != nil {
		return nil, nil, errCodexImportInput
	}
	dir := os.NewFile(uintptr(fd), "codex-import-directory")
	defer func() { _ = dir.Close() }()
	step := func(part string) error {
		next, err := unix.Openat(int(dir.Fd()), part, dirs, 0)
		if err != nil {
			return errCodexImportInput
		}
		_ = dir.Close()
		dir = os.NewFile(uintptr(next), "codex-import-directory")
		return nil
	}
	for _, part := range strings.Split(strings.TrimPrefix(filepath.ToSlash(root), "/"), "/") {
		if err := step(part); err != nil {
			return nil, nil, err
		}
	}
	rootInfo, err := dir.Stat()
	if err != nil || !rootInfo.IsDir() {
		return nil, nil, errCodexImportInput
	}
	var rootStat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &rootStat); err != nil {
		return nil, nil, errCodexImportInput
	}
	parts := strings.Split(relative, "/")
	for _, part := range parts[:len(parts)-1] {
		if err := step(part); err != nil {
			return nil, nil, err
		}
		var directoryStat unix.Stat_t
		if err := unix.Fstat(int(dir.Fd()), &directoryStat); err != nil || directoryStat.Dev != rootStat.Dev {
			return nil, nil, errCodexImportInput
		}
	}
	name := parts[len(parts)-1]
	var observed unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &observed, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		observed.Mode&unix.S_IFMT != unix.S_IFREG || observed.Nlink != 1 || observed.Dev != rootStat.Dev {
		return nil, nil, errCodexImportInput
	}
	leaf, err := unix.Openat(int(dir.Fd()), name,
		unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, errCodexImportInput
	}
	var opened unix.Stat_t
	if err := unix.Fstat(leaf, &opened); err != nil || opened.Mode&unix.S_IFMT != unix.S_IFREG ||
		opened.Nlink != 1 || opened.Dev != observed.Dev || opened.Ino != observed.Ino {
		_ = unix.Close(leaf)
		return nil, nil, errCodexImportInput
	}
	return os.NewFile(uintptr(leaf), "codex-import-rollout"), rootInfo, nil
}

func regularCodexImportFile(f *os.File, remaining int64) (os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > remaining {
		return nil, errCodexImportInput
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &stat); err != nil || stat.Nlink != 1 {
		return nil, errCodexImportInput
	}
	return info, nil
}

func sameCodexImportFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode()
}

// Read exact stored bytes, rejecting malformed or unterminated JSONL records.
// Only metadata fields are retained; errors never include a source line or path.
func parseCodexImportFile(ctx context.Context, f io.Reader, expectedSize int64, threadID, projectRoot string) (string, *CodexImportMetadata, int64, error) {
	hash := sha256.New()
	bounded := &io.LimitedReader{R: f, N: expectedSize + 1}
	reader := bufio.NewReaderSize(io.TeeReader(bounded, hash), maxCodexImportRecord)
	var metadata *CodexImportMetadata
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return "", nil, 0, err
		}
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			break
		}
		if err != nil || len(line) > maxCodexImportRecord || !utf8.Valid(line) {
			return "", nil, 0, errCodexImportInput
		}
		size += int64(len(line))
		if size > expectedSize {
			return "", nil, 0, errCodexImportInput
		}
		row, err := codexImportUniqueObject(line)
		if err != nil {
			return "", nil, 0, err
		}
		var kind string
		if json.Unmarshal(row["type"], &kind) != nil || kind == "" {
			return "", nil, 0, errCodexImportInput
		}
		if kind != "session_meta" {
			continue
		}
		payload, err := codexImportUniqueObject(row["payload"])
		if err != nil || metadata != nil {
			return "", nil, 0, errCodexImportInput
		}
		var id, cwd, source string
		if json.Unmarshal(payload["id"], &id) != nil || json.Unmarshal(payload["cwd"], &cwd) != nil ||
			json.Unmarshal(payload["source"], &source) != nil || id != threadID || cwd != projectRoot ||
			(source != "cli" && source != "vscode") {
			return "", nil, 0, errCodexImportInput
		}
		metadata = &CodexImportMetadata{ThreadID: id, CWD: cwd, Primary: true}
	}
	if size != expectedSize {
		return "", nil, 0, errCodexImportInput
	}
	return hex.EncodeToString(hash.Sum(nil)), metadata, size, nil
}

// Reject duplicate object keys rather than silently accepting the last identity.
func codexImportUniqueObject(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errCodexImportInput
	}
	row := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, errCodexImportInput
		}
		key, ok := token.(string)
		if !ok {
			return nil, errCodexImportInput
		}
		if _, exists := row[key]; exists {
			return nil, errCodexImportInput
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, errCodexImportInput
		}
		row[key] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return nil, errCodexImportInput
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errCodexImportInput
	}
	return row, nil
}
