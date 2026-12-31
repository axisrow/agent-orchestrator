package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

func TestPRFilesDoNotFetchOnUnansweredCommitLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git process wrapper requires a POSIX shell")
	}
	repo := newWorkspaceRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://github.com/acme/repo.git")
	base := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	runGit(t, repo, "switch", "-c", "feature")
	writeWorkspaceFile(t, repo, "README.md", "pull request\n")
	runGit(t, repo, "commit", "-am", "pr change")
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	st := newFakeStore()
	st.sessions["ao-1"] = domain.SessionRecord{ID: "ao-1", Metadata: domain.SessionMetadata{WorkspacePath: repo}}
	st.prs["ao-1"] = []domain.PullRequest{{
		Number: 42, URL: "https://github.com/acme/repo/pull/42", Provider: "github",
		Host: "github.com", Repo: "acme/repo", TargetBranch: "main", BaseSHA: base, HeadSHA: head,
	}}
	svc := &Service{store: st}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	fetchLog := filepath.Join(shim, "fetch-called")
	const wrapper = `#!/bin/sh
for arg do
    case "$arg" in
        fetch) echo fetch >> "$AO_TEST_FETCH_LOG"; exit 91 ;;
        cat-file)
            if [ "$AO_TEST_FAIL_CAT_FILE" = 1 ]; then
                echo "fatal: unable to read synthetic object database" >&2
                exit 128
            fi
            if [ "$GIT_NO_LAZY_FETCH" != 1 ]; then
                echo "probe did not disable lazy fetch" >&2
                exit 92
            fi
            break ;;
    esac
done
exec "$AO_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	t.Setenv("AO_TEST_REAL_GIT", git)
	t.Setenv("AO_TEST_FETCH_LOG", fetchLog)
	t.Setenv("AO_TEST_FAIL_CAT_FILE", "1")
	_, err = svc.ListPRFiles(context.Background(), "ao-1", 42, "")
	if _, statErr := os.Stat(fetchLog); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("fetch was attempted despite an unanswered local lookup: %v (ListPRFiles: %v)", statErr, err)
	}
	var gitErr *apierr.Error
	if !errors.As(err, &gitErr) || gitErr.Code != "WORKSPACE_GIT_READ_FAILED" {
		t.Fatalf("ListPRFiles error = %v, want the local read failure", err)
	}

	t.Setenv("AO_TEST_FAIL_CAT_FILE", "0")
	files, err := svc.ListPRFiles(context.Background(), "ao-1", 42, "")
	if err != nil || len(files.Files) != 1 || files.Files[0].Path != "README.md" {
		t.Fatalf("retry with available local commits = %#v, %v", files.Files, err)
	}
	if _, statErr := os.Stat(fetchLog); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("known present revisions attempted fetch: %v", statErr)
	}
}
