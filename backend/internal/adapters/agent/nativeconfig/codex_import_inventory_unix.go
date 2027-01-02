//go:build linux || darwin

package nativeconfig

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	maxCodexInventoryEntries = 16384
	maxCodexInventoryDepth   = 16
	codexInventoryDirFlags   = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_DIRECTORY | unix.O_NOFOLLOW
)

type codexInventoryEntry struct {
	relative string
	info     os.FileInfo
	file     bool
}

// ReadCodexImportInventory discovers all observed active rollout segments for
// one explicit thread in a caller-approved provider root. Like the upstream
// #6364 thread discovery, it groups by filename without reading other chats.
// Unlike best-effort discovery, unreadable/ambiguous paths or bounds refuse
// the whole result. Two bounded observations must agree. This is passive
// evidence, not proof of root ownership, AO-managed identity inventory, or
// atomic import authority. No transcript content is returned.
func ReadCodexImportInventory(ctx context.Context, providerRoot, projectRoot, threadID string) ([]CodexImportInput, error) {
	return readCodexImportInventory(ctx, providerRoot, projectRoot, threadID, ReadCodexImportInput)
}

type codexInventoryReader func(context.Context, string, string, string, string, int64) (CodexImportInput, error)

func readCodexImportInventory(ctx context.Context, providerRoot, projectRoot, threadID string, read codexInventoryReader) ([]CodexImportInput, error) {
	if ctx == nil || !canonicalImportRoot(providerRoot) || !canonicalImportRoot(projectRoot) ||
		!validCodexImportID(threadID) || strings.ToLower(threadID) != threadID || read == nil {
		return nil, errCodexImportInput
	}
	collect := func(entries []codexInventoryEntry) ([]CodexImportInput, error) {
		var inputs []CodexImportInput
		remaining := int64(maxCodexManifestBytes)
		for _, entry := range entries {
			if !entry.file {
				continue
			}
			input, err := read(ctx, providerRoot, projectRoot, threadID, entry.relative, remaining)
			if err != nil {
				return nil, err
			}
			if input.RelativePath != entry.relative || input.Size != entry.info.Size() ||
				input.Size <= 0 || input.Size > remaining || !input.RootVerified || !input.Regular {
				return nil, errCodexImportInput
			}
			remaining -= input.Size
			inputs = append(inputs, input)
		}
		if len(inputs) == 0 {
			return nil, errCodexImportInput
		}
		return inputs, nil
	}
	first, err := scanCodexImportInventory(ctx, providerRoot, threadID)
	if err != nil {
		return nil, err
	}
	inputs, err := collect(first)
	if err != nil {
		return nil, err
	}
	second, err := scanCodexImportInventory(ctx, providerRoot, threadID)
	if err != nil {
		return nil, err
	}
	if !sameCodexInventory(first, second) {
		return nil, errCodexImportInput
	}
	again, err := collect(second)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(inputs, again) {
		return nil, errCodexImportInput
	}
	last, err := scanCodexImportInventory(ctx, providerRoot, threadID)
	if err != nil {
		return nil, err
	}
	if !sameCodexInventory(second, last) {
		return nil, errCodexImportInput
	}
	return inputs, nil
}

func sameCodexInventory(a, b []codexInventoryEntry) bool {
	return slices.EqualFunc(a, b, func(x, y codexInventoryEntry) bool {
		return x.relative == y.relative && x.file == y.file && sameCodexImportFile(x.info, y.info)
	})
}

// Open the explicit root from "/" with the same no-follow policy as the
// existing rollout reader. Each descent below it verifies the opened inode
// and device against the no-follow observation of the child.
func openCodexInventoryRoot(root string) (*os.File, error) {
	fd, err := unix.Open("/", codexInventoryDirFlags, 0)
	if err != nil {
		return nil, errCodexImportInput
	}
	dir := os.NewFile(uintptr(fd), "codex-inventory-root")
	for _, part := range strings.Split(strings.TrimPrefix(filepath.ToSlash(root), "/"), "/") {
		next, err := unix.Openat(int(dir.Fd()), part, codexInventoryDirFlags, 0)
		_ = dir.Close()
		if err != nil {
			return nil, errCodexImportInput
		}
		dir = os.NewFile(uintptr(next), "codex-inventory-root")
	}
	return dir, nil
}

func openCodexInventoryChild(dir *os.File, name string, observed unix.Stat_t, directory bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if directory {
		flags = codexInventoryDirFlags
	}
	fd, err := unix.Openat(int(dir.Fd()), name, flags, 0)
	if err != nil {
		return nil, errCodexImportInput
	}
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil || opened.Dev != observed.Dev ||
		opened.Ino != observed.Ino || opened.Mode&unix.S_IFMT != observed.Mode&unix.S_IFMT ||
		(!directory && opened.Nlink != 1) {
		_ = unix.Close(fd)
		return nil, errCodexImportInput
	}
	return os.NewFile(uintptr(fd), "codex-inventory-entry"), nil
}

func scanCodexImportInventory(ctx context.Context, root, threadID string) ([]codexInventoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	provider, err := openCodexInventoryRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = provider.Close() }()
	rootInfo, err := provider.Stat()
	if err != nil || !rootInfo.IsDir() {
		return nil, errCodexImportInput
	}
	var rootStat, sessionsStat unix.Stat_t
	if unix.Fstat(int(provider.Fd()), &rootStat) != nil ||
		unix.Fstatat(int(provider.Fd()), "sessions", &sessionsStat, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		sessionsStat.Mode&unix.S_IFMT != unix.S_IFDIR || sessionsStat.Dev != rootStat.Dev {
		return nil, errCodexImportInput
	}
	sessions, err := openCodexInventoryChild(provider, "sessions", sessionsStat, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sessions.Close() }()
	entries := []codexInventoryEntry{{relative: ".", info: rootInfo}}
	seen, matching := 0, 0
	var walk func(*os.File, string, int) error
	walk = func(dir *os.File, relative string, depth int) error {
		if depth > maxCodexInventoryDepth {
			return errCodexImportInput
		}
		before, err := dir.Stat()
		if err != nil || !before.IsDir() {
			return errCodexImportInput
		}
		entries = append(entries, codexInventoryEntry{relative: relative, info: before})
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			children, readErr := dir.ReadDir(64)
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return errCodexImportInput
			}
			for _, child := range children {
				seen++
				if seen > maxCodexInventoryEntries {
					return errCodexImportInput
				}
				name := child.Name()
				// Explicitly excluded subtrees are never opened.
				if strings.EqualFold(name, "subagents") || strings.EqualFold(name, "archived_sessions") {
					continue
				}
				rel := path.Join(relative, name)
				if !safeCodexImportPath(rel) {
					return errCodexImportInput
				}
				var observed unix.Stat_t
				if unix.Fstatat(int(dir.Fd()), name, &observed, unix.AT_SYMLINK_NOFOLLOW) != nil ||
					observed.Dev != rootStat.Dev {
					return errCodexImportInput
				}
				kind := observed.Mode & unix.S_IFMT
				if kind == unix.S_IFDIR {
					if CodexRolloutThread(name) == threadID || (strings.HasPrefix(strings.ToLower(name), "rollout-") && strings.Contains(strings.ToLower(name), threadID)) {
						return errCodexImportInput
					}
					next, err := openCodexInventoryChild(dir, name, observed, true)
					if err != nil {
						return err
					}
					err = walk(next, rel, depth+1)
					_ = next.Close()
					if err != nil {
						return err
					}
					continue
				}
				// A symlink could hide a segment/subtree. Refuse rather than
				// claiming complete discovery. Unrelated ordinary files are
				// not opened or read.
				if kind != unix.S_IFREG {
					return errCodexImportInput
				}
				if CodexRolloutThread(name) != threadID {
					if strings.HasPrefix(strings.ToLower(name), "rollout-") && strings.Contains(strings.ToLower(name), threadID) {
						return errCodexImportInput
					}
					continue
				}
				if !codexManifestFile.MatchString(name) || !strings.HasSuffix(name, ".jsonl") ||
					observed.Nlink != 1 || observed.Size <= 0 || observed.Size > maxCodexManifestBytes {
					return errCodexImportInput
				}
				matching++
				if matching > maxCodexManifestInputs {
					return errCodexImportInput
				}
				file, err := openCodexInventoryChild(dir, name, observed, false)
				if err != nil {
					return err
				}
				info, err := regularCodexImportFile(file, maxCodexManifestBytes)
				_ = file.Close()
				if err != nil {
					return err
				}
				entries = append(entries, codexInventoryEntry{relative: rel, info: info, file: true})
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
		}
		after, err := dir.Stat()
		if err != nil || !sameCodexImportFile(before, after) {
			return errCodexImportInput
		}
		return nil
	}
	if err := walk(sessions, "sessions", 0); err != nil {
		return nil, err
	}
	rootAfter, err := provider.Stat()
	if err != nil || !sameCodexImportFile(rootInfo, rootAfter) || matching == 0 {
		return nil, errCodexImportInput
	}
	slices.SortFunc(entries, func(a, b codexInventoryEntry) int { return strings.Compare(a.relative, b.relative) })
	return entries, nil
}
