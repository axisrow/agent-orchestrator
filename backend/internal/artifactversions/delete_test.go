package artifactversions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func (h *harness) dataDir() string {
	return filepath.Dir(filepath.Dir(h.dir))
}

func TestDeleteSessionRemovesFilesAndVersionsAndKeepsAnEmptyDir(t *testing.T) {
	h := newHarness(t)
	h.write("report.html", "<h1>v1</h1>")
	h.tick()
	h.tick()
	if len(h.versions("report.html")) != 1 || h.blobCount() != 1 {
		t.Fatalf("setup: versions=%d blobs=%d, want one captured version", len(h.versions("report.html")), h.blobCount())
	}

	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatalf("artifact dir should remain for a restore: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("artifact dir entries = %v, want empty", entries)
	}
	if vs := h.versions("report.html"); len(vs) != 0 {
		t.Fatalf("versions after delete = %+v, want none", vs)
	}
	if trash, _ := os.ReadDir(filepath.Join(h.dataDir(), trashDir)); len(trash) != 0 {
		t.Fatalf("trash entries = %v, want the moved dir removed", trash)
	}
	// A capture queued behind the delete finds nothing to record.
	h.tick()
	if vs := h.versions("report.html"); len(vs) != 0 {
		t.Fatalf("versions after a later capture = %+v, want none", vs)
	}
}

func TestDeleteSessionLeavesEverythingWhenTheMoveFails(t *testing.T) {
	h := newHarness(t)
	h.write("report.html", "<h1>v1</h1>")
	h.tick()
	h.tick()
	// A file where the trash directory belongs makes the move fail up front.
	if err := os.WriteFile(filepath.Join(h.dataDir(), trashDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err == nil {
		t.Fatal("DeleteSession succeeded, want an error")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "report.html")); err != nil {
		t.Fatalf("artifact removed by a failed delete: %v", err)
	}
	if vs := h.versions("report.html"); len(vs) != 1 {
		t.Fatalf("versions after a failed delete = %d, want 1", len(vs))
	}
}

func TestDeleteSessionEmptiesLeftoverTrash(t *testing.T) {
	h := newHarness(t)
	leftover := filepath.Join(h.dataDir(), trashDir, "pending-old-1"+confirmedSuffix, "page.html")
	if err := os.MkdirAll(filepath.Dir(leftover), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leftover, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(leftover)); !os.IsNotExist(err) {
		t.Fatalf("leftover trash still present: %v", err)
	}
}

func TestDeleteVersionsRemovesOnePathAndKeepsSharedBlobs(t *testing.T) {
	h := newHarness(t)
	h.write("report.html", "<h1>v1</h1>")
	h.write("copy.html", "<h1>v1</h1>")
	h.tick()
	h.tick()
	h.write("report.html", "<h1>v2</h1>")
	h.tick()
	h.tick()
	if len(h.versions("report.html")) != 2 || h.blobCount() != 2 {
		t.Fatalf("setup: versions=%d blobs=%d, want 2 and 2", len(h.versions("report.html")), h.blobCount())
	}
	shared := h.versions("copy.html")[0].SHA256
	own := h.versions("report.html")[0].SHA256

	if err := os.Remove(filepath.Join(h.dir, "report.html")); err != nil {
		t.Fatal(err)
	}
	if err := h.cap.DeleteVersions(h.ctx, h.sess, "report.html"); err != nil {
		t.Fatal(err)
	}

	if vs := h.versions("report.html"); len(vs) != 0 {
		t.Fatalf("versions after delete = %+v, want none", vs)
	}
	if _, ok := h.blob(own); ok {
		t.Fatal("blob only report.html used is still stored")
	}
	if _, ok := h.blob(shared); !ok {
		t.Fatal("blob copy.html still uses was removed")
	}
	if vs := h.versions("copy.html"); len(vs) != 1 {
		t.Fatalf("copy.html versions = %d, want 1", len(vs))
	}
	h.tick()
	h.tick()
	if vs := h.versions("report.html"); len(vs) != 0 {
		t.Fatalf("versions after a later capture = %+v, want none", vs)
	}
}

type failedVersionDelete struct {
	versionStore
	beforeFailure func()
}

func (s failedVersionDelete) DeleteSessionArtifactVersions(context.Context, domain.SessionID) error {
	if s.beforeFailure != nil {
		s.beforeFailure()
	}
	return errors.New("version store unavailable")
}

func TestDeleteSessionRestoresReportAndReferencesOnStoreFailure(t *testing.T) {
	h := newHarness(t)
	h.write("report.md", "![chart](images/chart.png)")
	h.write("images/chart.png", "chart")
	h.tick()
	h.tick()
	h.cap.store = failedVersionDelete{versionStore: h.store}
	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err == nil {
		t.Fatal("expected version deletion failure")
	}
	for path, want := range map[string]string{"report.md": "![chart](images/chart.png)", "images/chart.png": "chart"} {
		data, err := os.ReadFile(filepath.Join(h.dir, path))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v", path, data, err)
		}
		rows := h.versions(path)
		if len(rows) != 1 {
			t.Fatalf("%s: versions = %v", path, rows)
		}
		if blob, ok := h.blob(rows[0].SHA256); !ok || blob != want {
			t.Fatalf("%s: snapshot missing", path)
		}
	}
}

func TestDeleteSessionPreservesUnconfirmedTrash(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{"old-1", "pending-2"} {
		dir := filepath.Join(h.dataDir(), trashDir, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("recover me"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old-1", "pending-2"} {
		data, err := os.ReadFile(filepath.Join(h.dataDir(), trashDir, name, "report.md"))
		if err != nil || string(data) != "recover me" {
			t.Fatalf("unconfirmed %s = %q, %v", name, data, err)
		}
	}
}

func TestDeleteSessionRollbackKeepsConcurrentOutput(t *testing.T) {
	for _, newPath := range []string{"report.md", "extra.txt", "images/extra.txt"} {
		t.Run(newPath, func(t *testing.T) {
			h := newHarness(t)
			const original = "![chart](images/chart.png)"
			h.write("report.md", original)
			h.write("images/chart.png", "chart")
			h.tick()
			h.tick()
			saved := h.versions("report.md")[0]
			chart := h.versions("images/chart.png")[0]
			h.cap.store = failedVersionDelete{versionStore: h.store, beforeFailure: func() { h.write(newPath, "new") }}
			if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err == nil {
				t.Fatal("expected failure")
			}
			trash := filepath.Join(h.dataDir(), trashDir)
			h.cap.emptyTrash(trash)
			if data, err := h.cap.ReadVersion(h.sess, saved); err != nil || string(data) != original {
				t.Errorf("saved report = %q, %v", data, err)
			}
			if data, err := h.cap.ReadVersion(h.sess, chart); err != nil || string(data) != "chart" {
				t.Errorf("saved chart = %q, %v", data, err)
			}
			files := map[string]string{"report.md": original, "images/chart.png": "chart"}
			files[newPath] = "new"
			for path, want := range files {
				if data, err := os.ReadFile(filepath.Join(h.dir, path)); err != nil || string(data) != want {
					t.Errorf("%s = %q, %v", path, data, err)
				}
			}
			if newPath == "report.md" {
				entries, err := os.ReadDir(trash)
				if err != nil || len(entries) != 1 {
					t.Fatalf("pending recovery = %v, %v", entries, err)
				}
				if data, err := os.ReadFile(filepath.Join(trash, entries[0].Name(), "report.md")); err != nil || string(data) != original {
					t.Fatalf("original report = %q, %v", data, err)
				}
			}
		})
	}
}

func TestRollbackSkipsRedirectedDirectoryAndRestoresSiblings(t *testing.T) {
	h := newHarness(t)
	h.write("images/chart.png", "chart")
	h.write("report.md", "report")
	other := t.TempDir()
	h.cap.store = failedVersionDelete{versionStore: h.store, beforeFailure: func() {
		if err := os.Symlink(other, filepath.Join(h.dir, "images")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
	}}
	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := os.Stat(filepath.Join(other, "chart.png")); !os.IsNotExist(err) {
		t.Fatalf("redirected write: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(h.dir, "report.md")); err != nil || string(data) != "report" {
		t.Fatalf("report = %q, %v", data, err)
	}
}

type failedReferenceCheck struct{ versionStore }

func (failedReferenceCheck) CountSessionArtifactVersionsBySHA(context.Context, domain.SessionID, string) (int64, error) {
	return 0, errors.New("reference check failed")
}

func TestPruningPreservesBlobWhenReferenceCheckFails(t *testing.T) {
	h := newHarness(t)
	h.cap.store = failedReferenceCheck{h.store}
	for i := 0; i <= MaxVersionsPerFile; i++ {
		h.write("report.md", fmt.Sprint(i))
		h.tick()
		h.tick()
	}
	if versions := h.versions("report.md"); len(versions) != MaxVersionsPerFile || versions[len(versions)-1].Version != 2 {
		t.Fatal("expected oldest version to expire")
	}
	if got, ok := h.blob(sum("0")); !ok || got != "0" {
		t.Fatal("removed blob without confirming it was unreferenced")
	}
}

func TestDeleteVersionsChecksRootBeforeDroppingReferences(t *testing.T) {
	h := newHarness(t)
	h.write("report.md", "original")
	h.tick()
	h.tick()
	h.sess.Metadata.ArtifactDir = filepath.Join(h.dir, "missing")
	if err := h.cap.DeleteVersions(h.ctx, h.sess, "report.md"); err == nil {
		t.Fatal("expected missing root error")
	}
	if len(h.versions("report.md")) != 1 {
		t.Fatal("lost version reference on failed root check")
	}
}

func TestArchivedReportSurvivesVersionExpiry(t *testing.T) {
	h := newHarness(t)
	h.write("report.md", "![chart](chart.png)")
	h.write("chart.png", "shared")
	for i := 0; i <= MaxVersionsPerFile; i++ {
		body := "shared"
		if i > 0 {
			body = fmt.Sprint(i)
		}
		h.write("other.txt", body)
		if i == MaxVersionsPerFile {
			h.sess.IsTerminated = true
		}
		h.tick()
		h.tick()
	}
	if versions := h.versions("other.txt"); len(versions) != MaxVersionsPerFile || versions[len(versions)-1].Version != 2 {
		t.Fatal("expected oldest version to expire")
	}
	for path, want := range map[string]string{"report.md": "![chart](chart.png)", "chart.png": "shared"} {
		if got, err := os.ReadFile(filepath.Join(h.dir, path)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", path, got, err)
		}
		if rows := h.versions(path); len(rows) != 1 || rows[0].SHA256 != sum(want) {
			t.Fatalf("lost references for %s", path)
		}
		if got, ok := h.blob(sum(want)); !ok || got != want {
			t.Fatalf("lost snapshot for %s", path)
		}
	}
}

func TestDeleteSessionRefusesRedirectedArtifactsParent(t *testing.T) {
	h := newHarness(t)
	h.write("report.html", "original")
	h.tick()
	h.tick()

	parent := filepath.Dir(h.dir)
	if err := os.Rename(parent, parent+".saved"); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Symlink(other, parent); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	h.write("report.html", "unrelated")

	if err := h.cap.DeleteSession(h.ctx, h.sess.ID); err == nil {
		t.Error("DeleteSession accepted a redirected artifacts parent")
	}
	if got, err := os.ReadFile(filepath.Join(other, string(h.sess.ID), "report.html")); err != nil || string(got) != "unrelated" {
		t.Errorf("unrelated report = %q, err = %v", got, err)
	}
	if vs := h.versions("report.html"); len(vs) != 1 {
		t.Errorf("versions after refused delete = %d, want 1", len(vs))
	}
}
