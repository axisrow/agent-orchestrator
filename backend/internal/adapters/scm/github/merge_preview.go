package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.SCMMergePreviewReader = (*Provider)(nil)

var errMergePreviewUnavailable = errors.New("github scm: exact merge preview unavailable")

// ReadMergePreview reads the actual GitHub test merge commit and its
// immutable tree. Both requests explicitly bypass the compatibility ETag
// cache; stale/unknown/mismatched facts do not authorize any mutation.
// This only proves the observed preview, not a provider-side base CAS.
func (p *Provider) ReadMergePreview(ctx context.Context, req ports.SCMMergePreviewRequest) (ports.SCMMergePreview, error) {
	if p == nil || p.client == nil || ctx == nil || !validMergePreviewRequest(req) {
		return ports.SCMMergePreview{}, errMergePreviewUnavailable
	}
	ref := req.PR
	// The mutable PR snapshot is no fresher than the start of its read,
	// even if the subsequent immutable commit lookup retries or is slow.
	observedAt := time.Now().UTC()
	row, err := p.client.doRESTWithETag(ctx, repoPath(ref.Repo.Owner, ref.Repo.Name, "pulls", strconv.Itoa(ref.Number)), nil, "")
	if err != nil {
		return ports.SCMMergePreview{}, err
	}
	if row.NotModified {
		return ports.SCMMergePreview{}, errMergePreviewUnavailable
	}
	var pr struct {
		Number         int             `json:"number"`
		NodeID         string          `json:"node_id"`
		HTMLURL        string          `json:"html_url"`
		State          string          `json:"state"`
		Draft          *bool           `json:"draft"`
		Merged         *bool           `json:"merged"`
		Mergeable      *bool           `json:"mergeable"`
		MergeCommitSHA string          `json:"merge_commit_sha"`
		User           json.RawMessage `json:"user"`
		Head           struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				ID       int64  `json:"id"`
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if err := json.Unmarshal(row.Body, &pr); err != nil {
		return ports.SCMMergePreview{}, fmt.Errorf("github scm: decode merge preview PR: %w", err)
	}
	if pr.Number != ref.Number || pr.NodeID != req.ProviderPRID || pr.HTMLURL != ref.URL ||
		pr.Base.Repo.ID != req.RepositoryID || pr.Base.Repo.FullName != ref.Repo.Repo ||
		pr.Head.SHA != req.HeadSHA || pr.Base.SHA != req.BaseSHA || pr.Base.Ref != req.TargetBranch ||
		pr.State != "open" || pr.Draft == nil || *pr.Draft || pr.Merged == nil || *pr.Merged ||
		pr.Mergeable == nil || !*pr.Mergeable || !validMergePreviewSHA(pr.MergeCommitSHA, req.HeadSHA) {
		return ports.SCMMergePreview{}, errMergePreviewUnavailable
	}
	if req.ExpectedAuthorID > 0 {
		var author struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
			Type  string `json:"type"`
		}
		if err := json.Unmarshal(pr.User, &author); err != nil || author.ID != req.ExpectedAuthorID || author.Login != req.ExpectedAuthorLogin || author.Type != "User" {
			return ports.SCMMergePreview{}, errMergePreviewUnavailable
		}
	}
	commitRow, err := p.client.doRESTWithETag(ctx, repoPath(ref.Repo.Owner, ref.Repo.Name, "git", "commits", pr.MergeCommitSHA), nil, "")
	if err != nil {
		return ports.SCMMergePreview{}, err
	}
	if commitRow.NotModified {
		return ports.SCMMergePreview{}, errMergePreviewUnavailable
	}
	var commit struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := json.Unmarshal(commitRow.Body, &commit); err != nil {
		return ports.SCMMergePreview{}, fmt.Errorf("github scm: decode merge preview commit: %w", err)
	}
	if commit.SHA != pr.MergeCommitSHA || !validMergePreviewSHA(commit.Tree.SHA, req.HeadSHA) ||
		len(commit.Parents) != 2 || commit.Parents[0].SHA != req.BaseSHA || commit.Parents[1].SHA != req.HeadSHA {
		return ports.SCMMergePreview{}, errMergePreviewUnavailable
	}
	if err := ctx.Err(); err != nil {
		return ports.SCMMergePreview{}, err
	}
	return ports.SCMMergePreview{Request: req, PreviewCommit: commit.SHA, PreviewTree: commit.Tree.SHA, ObservedAt: observedAt}, nil
}

func validMergePreviewRequest(req ports.SCMMergePreviewRequest) bool {
	ref := req.PR
	repo := ref.Repo
	if (req.ExpectedAuthorLogin != "" || req.ExpectedAuthorID != 0) &&
		(req.ExpectedAuthorID <= 0 || req.ExpectedAuthorLogin != repo.Owner || !validPreviewRepositoryPart(req.ExpectedAuthorLogin)) {
		return false
	}
	return repo.Provider == "github" && repo.Host == "github.com" && validPreviewRepositoryPart(repo.Owner) && validPreviewRepositoryPart(repo.Name) &&
		repo.Repo == repo.Owner+"/"+repo.Name && ref.Number > 0 &&
		ref.URL == "https://github.com/"+repo.Repo+"/pull/"+strconv.Itoa(ref.Number) &&
		req.RepositoryID > 0 && req.ProviderPRID != "" && strings.TrimSpace(req.ProviderPRID) == req.ProviderPRID &&
		req.TargetBranch != "" && strings.TrimSpace(req.TargetBranch) == req.TargetBranch &&
		validMergePreviewSHA(req.HeadSHA, req.HeadSHA) && validMergePreviewSHA(req.BaseSHA, req.HeadSHA) && req.HeadSHA != req.BaseSHA
}

func validPreviewRepositoryPart(part string) bool {
	if part == "" || part == "." || part == ".." {
		return false
	}
	for _, c := range part {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func validMergePreviewSHA(sha, reference string) bool {
	return len(sha) == len(reference) && mergeHeadSHAPattern.MatchString(sha) &&
		strings.ToLower(sha) == sha && strings.Trim(sha, "0") != ""
}
