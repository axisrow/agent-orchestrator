// Package dailylog keeps UTC-day daemon logs and ages them into local gzip archives.
package dailylog

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const hotDays = 7
const archiveDays = 23

// Log appends daemon records to private files partitioned by UTC day.
type Log struct {
	dir     string
	clock   func() time.Time
	mu      sync.Mutex
	day     string
	current *os.File
}

// New constructs a lazy writer without touching the filesystem.
func New(dir string, clock func() time.Time) *Log {
	return &Log{dir: dir, clock: clock}
}

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := l.clock().UTC().Format(time.DateOnly)
	if l.current == nil || l.day != day {
		if err := l.close(); err != nil {
			return 0, err
		}
		if err := os.MkdirAll(l.dir, 0o700); err != nil {
			return 0, err
		}
		file, err := os.OpenFile(filepath.Join(l.dir, fmt.Sprintf("daemon-%s.log", day)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		l.current, l.day = file, day
	}
	return l.current.Write(p)
}

// Close releases the current log file.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.close()
}

func (l *Log) close() error {
	if l.current == nil {
		return nil
	}
	err := l.current.Close()
	l.current = nil
	return err
}

// Maintain is called at startup, at UTC midnight, and again if maintenance fails.
// It processes only this logger's regular files, never other AO state. An
// expired raw file is deleted too, so catching up need not compress stale days.
func (l *Log) Maintain(now time.Time) error {
	entries, err := os.ReadDir(l.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	now = now.UTC()
	hotFrom := now.AddDate(0, 0, 1-hotDays).Format(time.DateOnly)
	keepFrom := now.AddDate(0, 0, 1-hotDays-archiveDays).Format(time.DateOnly)
	// Rotate off yesterday's descriptor even when the daemon has not yet logged
	// today. Never hold the write mutex while doing gzip I/O.
	l.mu.Lock()
	if l.current != nil && l.day < hotFrom {
		err = l.close()
	}
	l.mu.Unlock()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "daemon-") {
			continue
		}
		stem, compressed := strings.CutSuffix(strings.TrimPrefix(name, "daemon-"), ".gz")
		day, ok := strings.CutSuffix(stem, ".log")
		if !ok {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			continue
		}
		p := filepath.Join(l.dir, name)
		if day < keepFrom {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return err
			}
		} else if day < hotFrom && !compressed {
			if err := compress(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// Publish the gzip atomically before removing the source. A failed write never
// deletes the only copy; a restart can retry a partially processed day.
func compress(src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(src), ".daemon-gzip-*")
	if err != nil {
		_ = in.Close()
		return err
	}
	defer func() { _ = os.Remove(out.Name()) }()
	gz := gzip.NewWriter(out)
	_, readErr := io.Copy(gz, in)
	gzErr := gz.Close()
	fileErr := out.Close()
	inErr := in.Close()
	for _, err := range []error{readErr, gzErr, fileErr, inErr} {
		if err != nil {
			return err
		}
	}
	if err := os.Rename(out.Name(), src+".gz"); err != nil {
		return err
	}
	return os.Remove(src)
}
