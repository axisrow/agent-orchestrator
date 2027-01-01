package copilot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

type testEntry struct {
	name string
	kind byte
	data string
}

func testArchive(t *testing.T, entries ...testEntry) ([]byte, Artifact) {
	t.Helper()
	var buf bytes.Buffer
	g := gzip.NewWriter(&buf)
	w := tar.NewWriter(g)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0700, Typeflag: e.kind, Size: int64(len(e.data))}
		if e.kind == tar.TypeSymlink {
			h.Linkname = "../outside"
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	return b, Artifact{Size: int64(len(b)), SHA256: fmt.Sprintf("%x", sha256.Sum256(b))}
}
func TestPinnedArtifact(t *testing.T) {
	for _, os := range []string{"darwin", "linux"} {
		for _, arch := range []string{"amd64", "arm64"} {
			a, ok := PinnedArtifact(os, arch, PinnedRelease)
			if !ok || len(a.SHA256) != 64 || a.Size <= 0 {
				t.Fatal(a, ok)
			}
		}
	}
	if _, ok := PinnedArtifact("linux", "amd64", "latest"); ok {
		t.Fatal("floating version accepted")
	}
	if _, ok := PinnedArtifact("windows", "amd64", PinnedRelease); ok {
		t.Fatal("Windows managed install unexpectedly enabled")
	}
}
func TestVerifiedArchiveRejectsInvalidWithoutChangingExisting(t *testing.T) {
	for _, tt := range []struct {
		name    string
		entries []testEntry
		corrupt bool
	}{
		{"checksum", []testEntry{{"copilot", tar.TypeReg, "binary"}}, true},
		{"traversal", []testEntry{{"copilot", tar.TypeReg, "binary"}, {"../outside", tar.TypeReg, "bad"}}, false},
		{"link", []testEntry{{"copilot", tar.TypeReg, "binary"}, {"link", tar.TypeSymlink, ""}}, false},
		{"duplicate", []testEntry{{"copilot", tar.TypeReg, "binary"}, {"./copilot", tar.TypeReg, "replacement"}}, false},
		{"missing", []testEntry{{"README", tar.TypeReg, "docs"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			b, a := testArchive(t, tt.entries...)
			if tt.corrupt {
				a.SHA256 = "bad"
			}
			if err := writeVerifiedArchive(dir, bytes.NewReader(b), a); err == nil {
				t.Fatal("invalid archive accepted")
			}
			if files, _ := os.ReadDir(dir); len(files) != 0 {
				t.Fatal("staged files remained", files)
			}
		})
	}
	dir := t.TempDir()
	b, a := testArchive(t, testEntry{"copilot", tar.TypeReg, "binary"})
	if err := os.WriteFile(filepath.Join(dir, "copilot"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeVerifiedArchive(dir, bytes.NewReader(b), a); err == nil {
		t.Fatal("overwrote existing binary")
	}
	got, _ := os.ReadFile(filepath.Join(dir, "copilot"))
	if string(got) != "original" {
		t.Fatal(string(got))
	}
}
func TestVerifiedArchiveStagesOnlyBinary(t *testing.T) {
	dir := t.TempDir()
	b, a := testArchive(t, testEntry{"./copilot", tar.TypeReg, "native"}, testEntry{"LICENSE.md", tar.TypeReg, "notice"})
	if err := writeVerifiedArchive(dir, bytes.NewReader(b), a); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "copilot"))
	if err != nil || string(got) != "native" {
		t.Fatal(string(got), err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 1 {
		t.Fatal(files)
	}
}

// A small test-only expansion cap exercises both the executable entry and
// ignored trailing entries without allocating the production 512 MiB limit.
func TestVerifiedArchiveRejectsExpansionBeyondBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []testEntry
		budget  int64
	}{
		{"executable", []testEntry{{"copilot", tar.TypeReg, string(make([]byte, 2048))}}, 1024},
		{"ignored trailing content", []testEntry{{"copilot", tar.TypeReg, "native"}, {"README", tar.TypeReg, string(make([]byte, 2048))}}, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			b, a := testArchive(t, tc.entries...)
			if err := writeVerifiedArchiveBounded(dir, bytes.NewReader(b), a, tc.budget); err == nil {
				t.Fatal("expanded archive accepted")
			}
			if files, _ := os.ReadDir(dir); len(files) != 0 {
				t.Fatal("staged binary remained", files)
			}
		})
	}
}
