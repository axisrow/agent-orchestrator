package artifactversions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionartifacts"
)

// trashDir holds artifact directories moved aside by DeleteSession, relative
// to the data directory. It sits outside "artifacts" so nothing reads an entry
// there as a session.
const trashDir = "artifacts-trash"

// Legacy trash names end in a timestamp, never this suffix. They might
// still be referenced if the daemon stopped before deleting version rows.
const confirmedSuffix = ".delete-confirmed"

// DeleteSession deletes a session's artifact files, version history included,
// and its version rows, and leaves an empty artifact directory behind so a
// restored session starts with one.
//
// It holds the capture lock, so a capture in flight finishes before the delete
// and a later one finds no files: neither can write a snapshot or a version row
// for files that are gone.
//
// The directory is first renamed into the trash, which either moves all of it
// or none of it. A file held open (on Windows, open handles block the rename)
// fails the delete with every file still in place, rather than partway
// through. Removing the trash afterwards is best effort; whatever stays is
// retried on the next delete.
func (c *Capturer) DeleteSession(ctx context.Context, id domain.SessionID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	dir := sessionartifacts.Dir(c.dataDir, id)
	if dir == "" {
		return errors.New("delete artifacts: no data directory")
	}
	if !filepath.IsLocal(string(id)) || filepath.Base(string(id)) != string(id) || id == "." {
		return errors.New("delete artifacts: invalid session ID")
	}
	// Lstat follows links in intermediate components. Check the artifacts
	// parent first so a redirected tree cannot be moved into the trash.
	for _, path := range []string{filepath.Dir(dir), dir} {
		if info, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) && (err != nil || !info.IsDir()) {
			return fmt.Errorf("delete artifacts %s: cannot verify artifact directory", id)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	trash := filepath.Join(c.dataDir, trashDir)
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return fmt.Errorf("delete artifacts %s: %w", id, err)
	}
	if info, err := os.Lstat(trash); err != nil || !info.IsDir() {
		return fmt.Errorf("delete artifacts %s: cannot verify trash directory", id)
	}
	c.emptyTrash(trash)
	moved := filepath.Join(trash, fmt.Sprintf("pending-%s-%d", id, c.now().UnixNano()))
	if err := os.Rename(dir, moved); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("delete artifacts %s: %w", id, err)
		}
		moved = ""
	}
	// Prefer a single rename. Concurrent output can prevent removing the
	// replacement directory, so recover missing paths individually then.
	restore := func(cause error, recreated bool) error {
		if moved == "" {
			return cause
		}
		if recreated {
			if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
				return errors.Join(cause, fmt.Errorf("restore artifacts from %s: unexpected file at %s", moved, dir))
			}
			if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
				recoveryErr := restoreMissingArtifacts(c.dataDir, moved, dir)
				return errors.Join(cause, fmt.Errorf("restore artifacts from %s: %w", moved, err), recoveryErr)
			}
		}
		if err := os.Rename(moved, dir); err != nil {
			return errors.Join(cause, fmt.Errorf("restore artifacts from %s: %w", moved, err))
		}
		return cause
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return restore(fmt.Errorf("delete artifacts %s: recreate dir: %w", id, err), false)
	}
	if err := c.store.DeleteSessionArtifactVersions(ctx, id); err != nil {
		return restore(err, true)
	}
	delete(c.observed, id)
	delete(c.swept, id)
	if moved != "" {
		confirmed := moved + confirmedSuffix
		if err := os.Rename(moved, confirmed); err != nil {
			c.logger.Warn("delete artifacts: manual trash cleanup required", "session", id, "path", moved, "err", err)
		} else if err := os.RemoveAll(confirmed); err != nil {
			c.logger.Warn("delete artifacts: trash cleanup failed; retried on the next delete", "session", id, "path", confirmed, "err", err)
		}
	}
	return nil
}

// restoreMissingArtifacts restores version blobs as well as visible files.
// Link cannot replace concurrent output. Conflicting originals stay in the
// unconfirmed directory, and a conflict must not stop recovery of siblings.
func restoreMissingArtifacts(dataDir, moved, dir string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	source, err := filepath.Rel(dataDir, moved)
	if err != nil {
		return err
	}
	target, err := filepath.Rel(dataDir, dir)
	if err != nil {
		return err
	}
	pending, err := root.OpenRoot(source)
	if err != nil {
		return err
	}
	defer func() { _ = pending.Close() }()
	var firstErr error
	walkErr := fs.WalkDir(pending.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			firstErr = cmp.Or(firstErr, walkErr)
			return nil
		}
		rel := filepath.FromSlash(path)
		dest := filepath.Join(target, rel)
		if entry.IsDir() {
			if path != "." {
				if err := root.Mkdir(dest, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
					firstErr = cmp.Or(firstErr, err)
					return fs.SkipDir
				}
			}
			info, err := root.Lstat(dest)
			if err != nil || !info.IsDir() {
				firstErr = cmp.Or(firstErr, err, fmt.Errorf("cannot restore directory %s", dest))
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		src := filepath.Join(source, rel)
		if err := root.Link(src, dest); err != nil {
			if !errors.Is(err, fs.ErrExist) {
				firstErr = cmp.Or(firstErr, err)
			}
		} else if err := root.Remove(src); err != nil {
			firstErr = cmp.Or(firstErr, err)
		}
		return nil
	})
	return errors.Join(firstErr, walkErr)
}

// DeleteVersions deletes the version rows of one artifact path, and each of
// their blobs that no other version of the session still refers to, after the
// user deleted that file.
//
// It holds the capture lock, so a capture that read the file before it was
// removed records its version first and that version is deleted here; a later
// capture finds no file.
func (c *Capturer) DeleteVersions(ctx context.Context, sess domain.SessionRecord, relPath string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := os.OpenRoot(cmp.Or(sess.Metadata.ArtifactDir, sessionartifacts.Dir(c.dataDir, sess.ID)))
	if err != nil {
		return fmt.Errorf("delete artifact versions %s %q: %w", sess.ID, relPath, err)
	}
	defer func() { _ = root.Close() }()
	delete(c.observed[sess.ID], relPath)
	sums, err := c.store.DeleteSessionArtifactPathVersions(ctx, sess.ID, relPath)
	if err != nil || len(sums) == 0 {
		return err
	}
	blobs := blobStore{root: root}
	removed := make(map[string]bool, len(sums))
	for _, sum := range sums {
		if !removed[sum] {
			removed[sum] = true
			c.removeUnreferenced(ctx, sess.ID, blobs, sum)
		}
	}
	return nil
}

// emptyTrash removes what earlier deletes could not.
func (c *Capturer) emptyTrash(trash string) {
	entries, err := os.ReadDir(trash)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "pending-") || !strings.HasSuffix(entry.Name(), confirmedSuffix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(trash, entry.Name())); err != nil {
			c.logger.Debug("delete artifacts: trash entry still locked", "path", entry.Name(), "err", err)
		}
	}
}
