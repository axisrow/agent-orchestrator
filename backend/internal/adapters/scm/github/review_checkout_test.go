package github

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestReviewCheckout(t *testing.T) {
	git := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	fork := t.TempDir()
	git(fork, "init", "-q")
	git(fork, "remote", "add", "origin", "https://github.com/upstream/repo.git")
	commit := func(msg string) string {
		git(fork, "-c", "user.name=fixture", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", msg)
		return git(fork, "rev-parse", "HEAD")
	}
	base, head := commit("base"), commit("head")
	git(fork, "update-ref", "refs/pull/42/head", head)
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Repo: "fork/repo", Owner: "fork", Name: "repo"}, URL: "https://github.com/fork/repo/pull/42", Number: 42}
	dest := t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(fork, ".git"))
	err := checkout(t.Context(), 42, base, head, dest, fork, "fixture")
	t.Setenv("GIT_DIR", filepath.Join(dest, ".git"))
	if err != nil || git(dest, "rev-parse", "HEAD") != head || git(dest, "rev-parse", "refs/ao/base") != base || git(dest, "remote") != "" || git(dest, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
		t.Fatalf("bad checkout: %v", err)
	}
	config, err := os.ReadFile(filepath.Join(dest, ".git", "config"))
	if err != nil || strings.Contains(string(config), "Authorization") {
		t.Fatal("unexpected git config")
	}
	dir := t.TempDir()
	source := CheckoutSource{SCMReviewSource: checkoutFixture{dir, head, base}, DataDir: dir, Logger: slog.Default(), Tokens: StaticTokenSource("")}
	if _, err := source.ReviewPatch(t.Context(), ref, base, head); !errors.Is(err, errAccess) {
		t.Fatal(err)
	}
	if got, err := source.verifiedPatch(t.Context(), ref, base, head, fork, "fixture"); err != nil || got != "patch" {
		t.Fatalf("verified patch: %s %v", got, err)
	}
	if _, err := source.verifiedPatch(t.Context(), ref, base, base, fork, "fixture"); !errors.Is(err, errMismatch) {
		t.Fatal("accepted changed head")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("checkout leaked: %v", entries)
	}
}

type checkoutFixture struct{ dir, head, base string }

func (f checkoutFixture) ReviewTarget(context.Context, ports.SCMPRRef) (ports.SCMPRObservation, error) {
	return ports.SCMPRObservation{HeadSHA: f.head, BaseSHA: f.base}, nil
}
func (f checkoutFixture) ReviewPatch(context.Context, ports.SCMPRRef, string, string) (string, error) {
	dirs, err := os.ReadDir(f.dir)
	if err != nil || len(dirs) != 1 {
		return "", errors.New("missing isolated checkout")
	}
	info, err := dirs[0].Info()
	if err != nil || info.Mode().Perm()&0o222 != 0 {
		return "", errors.New("writable checkout")
	}
	return "patch", nil
}

func TestReviewAccessAndForkIdentity(t *testing.T) {
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Repo: "fork/repo", Owner: "fork", Name: "repo"}, URL: "https://github.com/fork/repo/pull/42", Number: 42}
	for _, code := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/fork/repo/pulls/42" {
				t.Error("wrong repository")
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"number":42,"state":"open","html_url":"https://github.com/fork/repo/pull/42","base":{"repo":{"full_name":"upstream/repo"}},"message":"sensitive-detail"}`))
		}))
		provider, err := NewProvider(ProviderOptions{RESTBase: server.URL, Token: StaticTokenSource("fixture")})
		if err != nil {
			t.Fatal(err)
		}
		_, err = provider.ReviewTarget(t.Context(), ref)
		server.Close()
		if err == nil || strings.Contains(err.Error(), "sensitive-detail") || (code != http.StatusOK && !errors.Is(err, errAccess)) {
			t.Fatalf("unsafe response: %v", err)
		}
	}
}

func TestCheckoutPermissionsLeaveSymlinkTargetsAlone(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "untouched")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, writable := range []bool{false, true} {
		if err := permissions(root, writable); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(outside); err != nil || info.Mode().Perm()&0o200 == 0 {
			t.Fatal("changed external file")
		}
	}
}
