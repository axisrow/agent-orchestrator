package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestReadMergePreviewExactProviderFacts(t *testing.T) {
	for _, name := range []string{
		"exact", "repo ID", "repo name", "PR ID", "PR number", "PR URL", "head", "base", "target",
		"draft", "missing draft", "closed", "merged", "unknown mergeability", "conflict", "zero preview", "uppercase preview",
		"commit identity", "tree zero", "reversed parents", "wrong head parent", "extra parent", "missing parent", "304 PR", "304 commit",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGH(t)
			ref := validMergeRequest().PR
			req := ports.SCMMergePreviewRequest{PR: ref, RepositoryID: 123, ProviderPRID: "PR_exact",
				HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), TargetBranch: "main"}
			preview, tree := strings.Repeat("c", 40), strings.Repeat("d", 40)
			baseRepo := map[string]any{"id": req.RepositoryID, "full_name": ref.Repo.Repo}
			base := map[string]any{"sha": req.BaseSHA, "ref": req.TargetBranch, "repo": baseRepo}
			head := map[string]any{"sha": req.HeadSHA}
			pr := map[string]any{"number": ref.Number, "node_id": req.ProviderPRID, "html_url": ref.URL, "state": "open",
				"draft": false, "merged": false, "mergeable": true, "merge_commit_sha": preview, "head": head, "base": base}
			parents := []map[string]string{{"sha": req.BaseSHA}, {"sha": req.HeadSHA}}
			commitTree := map[string]string{"sha": tree}
			commit := map[string]any{"sha": preview, "tree": commitTree, "parents": parents}
			switch name {
			case "repo ID":
				baseRepo["id"] = 456
			case "repo name":
				baseRepo["full_name"] = "elsewhere/hello"
			case "PR ID":
				pr["node_id"] = "PR_other"
			case "PR number":
				pr["number"] = 43
			case "PR URL":
				pr["html_url"] = "https://github.com/octocat/hello/pull/43"
			case "head":
				head["sha"] = strings.Repeat("e", 40)
			case "base":
				base["sha"] = strings.Repeat("e", 40)
			case "target":
				base["ref"] = "release"
			case "draft":
				pr["draft"] = true
			case "missing draft":
				delete(pr, "draft")
			case "closed":
				pr["state"] = "closed"
			case "merged":
				pr["merged"] = true
			case "unknown mergeability":
				pr["mergeable"] = nil
			case "conflict":
				pr["mergeable"] = false
			case "zero preview":
				pr["merge_commit_sha"] = strings.Repeat("0", 40)
			case "uppercase preview":
				pr["merge_commit_sha"] = strings.ToUpper(preview)
			case "commit identity":
				commit["sha"] = strings.Repeat("e", 40)
			case "tree zero":
				commitTree["sha"] = strings.Repeat("0", 40)
			case "reversed parents":
				parents[0], parents[1] = parents[1], parents[0]
			case "wrong head parent":
				parents[1]["sha"] = strings.Repeat("e", 40)
			case "extra parent":
				commit["parents"] = append(parents, map[string]string{"sha": strings.Repeat("e", 40)})
			case "missing parent":
				commit["parents"] = parents[:1]
			}
			var calls atomic.Int32
			firstRead := make(chan time.Time, 2)
			f.on(http.MethodGet, "/repos/octocat/hello/pulls/42", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if name == "exact" {
					firstRead <- time.Now()
				}
				if r.Header.Get("If-None-Match") != "" {
					t.Error("preview read used cached ETag")
				}
				if name == "304 PR" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", "\"preview-v1\"")
				_ = json.NewEncoder(w).Encode(pr)
			})
			f.on(http.MethodGet, "/repos/octocat/hello/git/commits/"+preview, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if name == "exact" {
					time.Sleep(10 * time.Millisecond)
				}
				if r.Header.Get("If-None-Match") != "" {
					t.Error("preview commit used cached ETag")
				}
				if name == "304 commit" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				_ = json.NewEncoder(w).Encode(commit)
			})
			provider := newProviderForTest(t, f)
			got, err := provider.ReadMergePreview(ctx(), req)
			if name == "exact" {
				if err != nil || got.Request != req || got.PreviewCommit != preview || got.PreviewTree != tree || got.ObservedAt.IsZero() || calls.Load() != 2 {
					t.Fatalf("preview = %+v, calls=%d err=%v", got, calls.Load(), err)
				}
				if observed := <-firstRead; got.ObservedAt.After(observed) {
					t.Errorf("slow commit lookup restamped mutable PR observation: got %s, first read %s", got.ObservedAt, observed)
				}
				// Repeat with the same provider client; no compatibility ETag cache.
				again, err := provider.ReadMergePreview(ctx(), req)
				if err != nil || again.PreviewTree != tree || calls.Load() != 4 || again.ObservedAt.After(<-firstRead) {
					t.Fatalf("fresh repeat = %+v, calls=%d err=%v", again, calls.Load(), err)
				}
			} else if !errors.Is(err, errMergePreviewUnavailable) || got != (ports.SCMMergePreview{}) {
				t.Fatalf("unverified preview accepted: %+v %v", got, err)
			}
		})
	}
}

func TestReadMergePreviewRejectsUnboundRequest(t *testing.T) {
	for _, change := range []func(*ports.SCMMergePreviewRequest){
		func(r *ports.SCMMergePreviewRequest) { r.RepositoryID = 0 },
		func(r *ports.SCMMergePreviewRequest) { r.PR.Repo.Host = "elsewhere" },
		func(r *ports.SCMMergePreviewRequest) { r.PR.Repo.Name = ".." },
		func(r *ports.SCMMergePreviewRequest) { r.PR.URL += "?foreign=1" },
		func(r *ports.SCMMergePreviewRequest) { r.HeadSHA = strings.ToUpper(r.HeadSHA) },
		func(r *ports.SCMMergePreviewRequest) { r.BaseSHA = strings.Repeat("0", 40) },
	} {
		req := ports.SCMMergePreviewRequest{PR: validMergeRequest().PR, RepositoryID: 123, ProviderPRID: "PR_exact", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), TargetBranch: "main"}
		change(&req)
		if got, err := newProviderForTest(t, newFakeGH(t)).ReadMergePreview(ctx(), req); !errors.Is(err, errMergePreviewUnavailable) || got != (ports.SCMMergePreview{}) {
			t.Fatalf("invalid request accepted: %+v %v", got, err)
		}
	}
}

func TestReadMergePreviewOwnerAuthorshipFence(t *testing.T) {
	for _, name := range []string{"exact", "foreign login", "same login different ID", "unknown login", "missing ID", "bot", "whitespace", "legacy no owner", "malformed author ID", "legacy malformed author ID", "missing expected ID", "missing expected login"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGH(t)
			ref := validMergeRequest().PR
			req := ports.SCMMergePreviewRequest{PR: ref, RepositoryID: 123, ProviderPRID: "PR_exact", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), TargetBranch: "main", ExpectedAuthorLogin: ref.Repo.Owner, ExpectedAuthorID: 456}
			user := map[string]any{"login": ref.Repo.Owner, "id": 456, "type": "User"}
			switch name {
			case "foreign login":
				user["login"] = "other"
			case "same login different ID":
				user["id"] = 999
			case "unknown login":
				delete(user, "login")
			case "missing ID":
				delete(user, "id")
			case "bot":
				user["type"] = "Bot"
			case "whitespace":
				user["login"] = " " + ref.Repo.Owner
			case "legacy no owner":
				req.ExpectedAuthorLogin = ""
				req.ExpectedAuthorID = 0
				user = nil
			case "malformed author ID":
				user["id"] = "456"
			case "legacy malformed author ID":
				req.ExpectedAuthorLogin = ""
				req.ExpectedAuthorID = 0
				user["id"] = "456"
			case "missing expected ID":
				req.ExpectedAuthorID = 0
			case "missing expected login":
				req.ExpectedAuthorLogin = ""
			}
			preview, tree := strings.Repeat("c", 40), strings.Repeat("d", 40)
			pr := map[string]any{"number": ref.Number, "node_id": req.ProviderPRID, "html_url": ref.URL, "state": "open", "draft": false, "merged": false, "mergeable": true, "merge_commit_sha": preview, "user": user,
				"head": map[string]any{"sha": req.HeadSHA}, "base": map[string]any{"sha": req.BaseSHA, "ref": req.TargetBranch, "repo": map[string]any{"id": req.RepositoryID, "full_name": ref.Repo.Repo}}}
			commit := map[string]any{"sha": preview, "tree": map[string]string{"sha": tree}, "parents": []map[string]string{{"sha": req.BaseSHA}, {"sha": req.HeadSHA}}}
			f.on(http.MethodGet, "/repos/octocat/hello/pulls/42", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(pr) })
			f.on(http.MethodGet, "/repos/octocat/hello/git/commits/"+preview, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(commit) })
			got, err := newProviderForTest(t, f).ReadMergePreview(ctx(), req)
			valid := name == "exact" || name == "legacy no owner" || name == "legacy malformed author ID"
			if valid {
				if err != nil || got.Request != req || got.PreviewTree != tree {
					t.Fatalf("valid owner/legacy refused: %+v %v", got, err)
				}
			} else if !errors.Is(err, errMergePreviewUnavailable) || got != (ports.SCMMergePreview{}) || f.callsTo(http.MethodGet, "/repos/octocat/hello/git/commits/"+preview) != 0 {
				t.Fatalf("unverified author accepted or commit requested: %+v %v", got, err)
			}
		})
	}
}
