package dailylog

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMaintenanceKeepsSevenRawAndTwentyThreeCompressedUTCDays(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 16, 5, 0, 0, 0, time.UTC)
	current := now
	l := New(dir, func() time.Time { return current })
	t.Cleanup(func() { _ = l.Close() })
	for age := 32; age >= 0; age-- {
		current = now.AddDate(0, 0, -age)
		if _, err := fmt.Fprintf(l, "day %d\n", age); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(dir, "other-2026-01-01.log")
	if err := os.WriteFile(other, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Maintain(now); err != nil {
		t.Fatal(err)
	}
	if err := l.Maintain(now); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 31 {
		t.Fatalf("expected 30 days plus unrelated file, got %d", len(entries))
	}
	for age := 0; age < 30; age++ {
		raw := filepath.Join(dir, "daemon-"+now.AddDate(0, 0, -age).Format(time.DateOnly)+".log")
		want := fmt.Sprintf("day %d\n", age)
		if age < 7 {
			content, err := os.ReadFile(raw)
			if err != nil || string(content) != want {
				t.Fatalf("raw day %d: %q, %v", age, content, err)
			}
			continue
		}
		file, err := os.Open(raw + ".gz")
		if err != nil {
			t.Fatal(err)
		}
		gz, err := gzip.NewReader(file)
		if err != nil {
			file.Close()
			t.Fatal(err)
		}
		content, err := io.ReadAll(gz)
		gz.Close()
		file.Close()
		if err != nil || string(content) != want {
			t.Fatalf("archived day %d: %q, %v", age, content, err)
		}
	}
	current = now.AddDate(0, 0, 1)
	if _, err := fmt.Fprint(l, "day after restart\n"); err != nil {
		t.Fatal(err)
	}
	if err := l.Maintain(current); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "daemon-"+now.AddDate(0, 0, -29).Format(time.DateOnly)+".log.gz")
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired file present: %v", err)
	}
	newlyCompressed := filepath.Join(dir, "daemon-"+now.AddDate(0, 0, -6).Format(time.DateOnly)+".log.gz")
	if _, err := os.Stat(newlyCompressed); err != nil {
		t.Fatalf("day crossing hot boundary: %v", err)
	}
}

func TestCompressionFailureDoesNotRemoveSource(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	raw := filepath.Join(dir, "daemon-"+now.AddDate(0, 0, -7).Format(time.DateOnly)+".log")
	if err := os.WriteFile(raw, []byte("evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(raw+".gz", 0700); err != nil {
		t.Fatal(err)
	}
	if err := New(dir, time.Now).Maintain(now); err == nil {
		t.Fatal("expected blocked gzip publish")
	}
	content, err := os.ReadFile(raw)
	if err != nil || string(content) != "evidence" {
		t.Fatalf("raw log was lost: %q, %v", content, err)
	}
}
