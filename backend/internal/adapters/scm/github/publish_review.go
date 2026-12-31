package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.SCMReviewPublisher = (*Provider)(nil)
var _ ports.SCMReviewPublicationFinder = (*Provider)(nil)

// PublishReview creates a discussion comment for standalone runs and a
// commit-anchored review for session runs. The daemon owns publication.
func (p *Provider) PublishReview(ctx context.Context, request ports.SCMReviewPublishRequest) (ports.SCMReviewPublishResult, error) {
	if p == nil || p.client == nil {
		return ports.SCMReviewPublishResult{}, fmt.Errorf("github scm: review publisher is not configured")
	}
	if request.PR.Number <= 0 || strings.TrimSpace(request.PR.Repo.Owner) == "" || strings.TrimSpace(request.PR.Repo.Name) == "" {
		return ports.SCMReviewPublishResult{}, fmt.Errorf("github scm: invalid pull request reference")
	}
	if request.ConversationComment {
		path := repoPath(request.PR.Repo.Owner, request.PR.Repo.Name, "issues", strconv.Itoa(request.PR.Number), "comments")
		resp, err := p.client.doREST(ctx, http.MethodPost, path, nil, map[string]string{"body": request.Body})
		if resp.StatusCode == http.StatusForbidden && errors.Is(err, ErrAuthFailed) {
			return ports.SCMReviewPublishResult{}, fmt.Errorf("cannot post the PR comment: %w. Check that your GitHub account can comment on this PR, then resubmit the URL", ports.ErrSCMAccessDenied)
		}
		if errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrNotFound) {
			// A missing credential can fail before the POST has a status code.
			return ports.SCMReviewPublishResult{}, fmt.Errorf("cannot post the PR comment: %w", standaloneAccessError(resp.StatusCode, err))
		}
		return publicationResult(resp, err, true)
	}
	// Fork issue #372: GitHub rejects the whole review with 422 "Path could not
	// be resolved" when any inline anchor names a path outside the PR diff —
	// the service then fell back to a plain COMMENT and the verdict was lost.
	// Resolve every anchor against the diff's file list first: paths that match
	// stay inline, the rest are demoted into the body so the verdict survives.
	body, comments := p.resolveAnchors(ctx, request)
	event := strings.TrimSpace(request.Event)
	if event == "" {
		event = "COMMENT"
	}
	payload := struct {
		Event    string                   `json:"event"`
		CommitID string                   `json:"commit_id,omitempty"`
		Body     string                   `json:"body"`
		Comments []map[string]interface{} `json:"comments,omitempty"`
	}{Event: event, CommitID: strings.TrimSpace(request.CommitSHA), Body: body}
	for _, comment := range comments {
		payload.Comments = append(payload.Comments, map[string]interface{}{
			"path": comment.Path,
			"line": comment.Line,
			"body": comment.Body,
		})
	}
	resp, err := p.client.doREST(ctx, http.MethodPost,
		repoPath(request.PR.Repo.Owner, request.PR.Repo.Name, "pulls", strconv.Itoa(request.PR.Number), "reviews"),
		nil, payload)
	return publicationResult(resp, err, false)
}

func publicationResult(resp RESTResponse, err error, comment bool) (ports.SCMReviewPublishResult, error) {
	if err != nil {
		// A transport failure (status unset) or a 5xx leaves the review's
		// existence unknown: GitHub may have processed the request before the
		// failure. 4xx rejections are definitive — no review was created. The
		// service maps the unknown case to an uncertain publication instead of
		// a failed one, so a rerun cannot post a duplicate review.
		if resp.StatusCode == 0 || resp.StatusCode >= 500 {
			return ports.SCMReviewPublishResult{}, fmt.Errorf("%w: %w", ports.ErrSCMPublishOutcomeUnknown, err)
		}
		return ports.SCMReviewPublishResult{}, err
	}
	var created struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
	}
	// A 2xx response means GitHub accepted the review; only the handle is
	// unreadable. Like a transport outage, the review's existence is known and
	// its identity is not, so the service must record uncertainty instead of a
	// definitive failure a rerun would turn into a duplicate review.
	if err := json.Unmarshal(resp.Body, &created); err != nil {
		return ports.SCMReviewPublishResult{}, fmt.Errorf("%w: github scm: decode created review: %w", ports.ErrSCMPublishOutcomeUnknown, err)
	}
	if created.ID <= 0 {
		return ports.SCMReviewPublishResult{}, fmt.Errorf("%w: github scm: created review returned no id", ports.ErrSCMPublishOutcomeUnknown)
	}
	if comment {
		return ports.SCMReviewPublishResult{CommentID: strconv.FormatInt(created.ID, 10), HTMLURL: created.HTMLURL}, nil
	}
	return ports.SCMReviewPublishResult{ReviewID: strconv.FormatInt(created.ID, 10), HTMLURL: created.HTMLURL, State: strings.TrimSpace(created.State)}, nil
}

// reviewListPageSize is the page size every publication-lookup list request
// uses; a shorter page ends the walk.
const reviewListPageSize = 100

// FindPublishedReview locates a publication of this run on a pull request: a
// previously posted review whose body carries the marker, or — fork issue #407
// — a PR conversation comment an operator pasted the saved verdict into,
// matched by the marker or by the saved body text. Every page of both lists is
// read before the publication is called absent: a read that fails on any page
// (transport error, 5xx, undecodable body) is returned unresolved, never as
// "not found", so the caller keeps the run's outcome unknown and does not
// republish on a truncated scan. A found review proves the publication
// happened, so the run can be marked published instead of guessing or
// reposting a duplicate. A found comment proves the verdict is visible but is
// not a review: the caller records it separately and never counts it as an
// approval.
func (p *Provider) FindPublishedReview(ctx context.Context, ref ports.SCMPRRef, lookup ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	if p == nil || p.client == nil {
		return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("github scm: review publisher is not configured")
	}
	if ref.Number <= 0 || strings.TrimSpace(ref.Repo.Owner) == "" || strings.TrimSpace(ref.Repo.Name) == "" || lookup.BodyMarker == "" {
		return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("github scm: invalid review lookup reference")
	}
	if lookup.OwnCommentOnly {
		return p.findPublicationComment(ctx, ref, lookup)
	}
	for page := 1; ; page++ {
		reviews, err := p.listPullRequestReviews(ctx, ref, page)
		if err != nil {
			return ports.SCMReviewPublicationMatch{}, false, err
		}
		for _, review := range reviews {
			if strings.Contains(review.Body, lookup.BodyMarker) {
				return ports.SCMReviewPublicationMatch{ReviewID: strconv.FormatInt(review.ID, 10), HTMLURL: review.HTMLURL, State: strings.TrimSpace(review.State)}, true, nil
			}
		}
		if len(reviews) < reviewListPageSize {
			break
		}
	}
	return p.findPublicationComment(ctx, ref, lookup)
}

// githubReview is one entry of the pull request's review list.
type githubReview struct {
	ID      int64  `json:"id"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
	State   string `json:"state"`
}

// listPullRequestReviews reads one page of the pull request's reviews. A
// transport failure, a 5xx, or an undecodable body leaves the read
// incomplete: transport failures and 5xx report the provider's own
// outcome-unknown sentinel, and callers treat every error the same way — as
// no information, never as evidence of absence.
func (p *Provider) listPullRequestReviews(ctx context.Context, ref ports.SCMPRRef, page int) ([]githubReview, error) {
	q := url.Values{"per_page": []string{strconv.Itoa(reviewListPageSize)}, "page": []string{strconv.Itoa(page)}}
	resp, err := p.client.doREST(ctx, http.MethodGet,
		repoPath(ref.Repo.Owner, ref.Repo.Name, "pulls", strconv.Itoa(ref.Number), "reviews"),
		q, nil)
	if err != nil {
		if resp.StatusCode == 0 || resp.StatusCode >= 500 {
			return nil, fmt.Errorf("%w: %w", ports.ErrSCMPublishOutcomeUnknown, err)
		}
		return nil, err
	}
	var reviews []githubReview
	if err := json.Unmarshal(resp.Body, &reviews); err != nil {
		return nil, fmt.Errorf("github scm: decode review list: %w", err)
	}
	return reviews, nil
}

// findPublicationComment walks the pull request's conversation comments for a
// manual publication of this run: an operator-pasted copy of the saved
// verdict, carrying the marker (when the copy source included it) or matching
// the saved body text. The saved body refines the match but is not required —
// a comment carrying the marker alone matches too. Pages are read to the end;
// a failed page is an incomplete read and is reported as such, never as
// absence.
func (p *Provider) findPublicationComment(ctx context.Context, ref ports.SCMPRRef, lookup ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	savedBody := strings.TrimSpace(lookup.Body)
	var author string
	var authorID int64
	if lookup.OwnCommentOnly {
		// GET /user is not an installation-token endpoint. Resolve the
		// current token's viewer on each reconciliation, including Actions
		// bots. Never infer the publisher from a runner variable or a login
		// copied into the comment.
		data, err := p.client.doGraphQL(ctx, `query { viewer { login databaseId } }`, nil)
		if errors.Is(err, ErrAuthFailed) {
			return ports.SCMReviewPublicationMatch{}, false, standaloneAccessError(0, err)
		}
		viewer, _ := data["viewer"].(map[string]any)
		author = strings.TrimSpace(str(viewer["login"]))
		id := num(viewer["databaseId"])
		authorID = int64(id)
		if err != nil || author == "" || authorID <= 0 || float64(authorID) != id || !strings.Contains(savedBody, lookup.BodyMarker) {
			return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("%w: cannot verify GitHub comment author or run marker. Check access and resubmit the PR URL to check again without reposting", ports.ErrSCMPublishOutcomeUnknown)
		}
	}
	for page := 1; ; page++ {
		q := url.Values{"per_page": []string{strconv.Itoa(reviewListPageSize)}, "page": []string{strconv.Itoa(page)}}
		resp, err := p.client.doREST(ctx, http.MethodGet,
			repoPath(ref.Repo.Owner, ref.Repo.Name, "issues", strconv.Itoa(ref.Number), "comments"),
			q, nil)
		if err != nil {
			if lookup.OwnCommentOnly {
				err = standaloneAccessError(resp.StatusCode, err)
			}
			if resp.StatusCode == 0 || resp.StatusCode >= 500 {
				return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("%w: %w", ports.ErrSCMPublishOutcomeUnknown, err)
			}
			return ports.SCMReviewPublicationMatch{}, false, err
		}
		var comments []struct {
			ID      int64  `json:"id"`
			HTMLURL string `json:"html_url"`
			Body    string `json:"body"`
			User    struct {
				ID    int64  `json:"id"`
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(resp.Body, &comments); err != nil {
			return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("github scm: decode issue comment list: %w", err)
		}
		for _, comment := range comments {
			// For automatic publication the manual-paste heuristic below is
			// insufficient. Never infer a verdict from third-party text.
			if lookup.OwnCommentOnly && (comment.ID <= 0 || comment.User.ID != authorID || !strings.EqualFold(comment.User.Login, author) || comment.Body != lookup.Body) {
				continue
			}
			if strings.Contains(comment.Body, lookup.BodyMarker) || (savedBody != "" && strings.Contains(comment.Body, savedBody)) {
				return ports.SCMReviewPublicationMatch{ReviewID: strconv.FormatInt(comment.ID, 10), HTMLURL: comment.HTMLURL, Comment: true}, true, nil
			}
		}
		if len(comments) < reviewListPageSize {
			return ports.SCMReviewPublicationMatch{}, false, nil
		}
	}
}

// resolveAnchors splits a review's inline comments into anchors GitHub will
// accept and anchors it would reject with 422 "Path could not be resolved".
// Accepted anchors keep their inline placement (with the path rewritten to the
// diff's spelling when it differed only by a repo-root/worktree prefix);
// rejected anchors are demoted into the body as text, each keeping its
// path:line binding, so one bad path can no longer cost the review its
// verdict or its valid inlines (fork issue #372). A files-list failure leaves
// the request untouched: the service's rejection fallback chain (#221) stays
// the safety net for what resolution could not see.
func (p *Provider) resolveAnchors(ctx context.Context, request ports.SCMReviewPublishRequest) (string, []ports.SCMReviewComment) {
	if len(request.Comments) == 0 {
		return request.Body, request.Comments
	}
	files, err := p.pullRequestDiffPaths(ctx, request.PR)
	if err != nil {
		slog.Default().WarnContext(ctx, "review anchor resolution skipped: pull request file list unavailable", "pr", request.PR.Number, "err", err)
		return request.Body, request.Comments
	}
	kept := make([]ports.SCMReviewComment, 0, len(request.Comments))
	var demoted []ports.SCMReviewComment
	var rewritten []string
	for _, comment := range request.Comments {
		path, ok := matchDiffPath(comment.Path, files)
		if !ok {
			demoted = append(demoted, comment)
			continue
		}
		if path != comment.Path {
			rewritten = append(rewritten, comment.Path+" -> "+path)
			comment.Path = path
		}
		kept = append(kept, comment)
	}
	if len(demoted) > 0 {
		anchors := make([]string, 0, len(demoted))
		for _, comment := range demoted {
			anchors = append(anchors, fmt.Sprintf("%s:%d", comment.Path, comment.Line))
		}
		slog.Default().WarnContext(ctx, "review inline anchors not in PR diff; demoting to body", "pr", request.PR.Number, "anchors", strings.Join(anchors, ", "))
	}
	if len(rewritten) > 0 {
		slog.Default().InfoContext(ctx, "review inline anchors rewritten to diff paths", "pr", request.PR.Number, "rewrites", strings.Join(rewritten, ", "))
	}
	if len(demoted) == 0 {
		return request.Body, kept
	}
	var b strings.Builder
	b.WriteString(request.Body)
	b.WriteString("\n\n**Findings without a diff anchor (path not in the PR diff; kept as text):**")
	for _, comment := range demoted {
		fmt.Fprintf(&b, "\n- `%s:%d` — %s", comment.Path, comment.Line, comment.Body)
	}
	return b.String(), kept
}

// matchDiffPath maps an anchor path onto the PR diff's file list. Exact names
// pass through. A path differing only by a repo-root or worktree-subdir prefix
// is rewritten to the diff's spelling — but only when exactly one diff file
// matches, so an ambiguous prefix can never anchor a finding to the wrong
// file. Anything else is unresolvable and must be demoted instead.
func matchDiffPath(path string, files []string) (string, bool) {
	for _, file := range files {
		if file == path {
			return file, true
		}
	}
	match := ""
	for _, file := range files {
		if strings.HasSuffix(file, "/"+path) || strings.HasSuffix(path, "/"+file) {
			if match != "" {
				return "", false
			}
			match = file
		}
	}
	return match, match != ""
}

// pullRequestDiffPaths lists the file paths in the pull request's diff — the
// only paths GitHub accepts as inline review anchors. Page size matches the
// API maximum; the loop walks pages until a short page ends the list.
func (p *Provider) pullRequestDiffPaths(ctx context.Context, ref ports.SCMPRRef) ([]string, error) {
	var paths []string
	for page := 1; ; page++ {
		q := url.Values{"per_page": []string{"100"}, "page": []string{strconv.Itoa(page)}}
		resp, err := p.client.doREST(ctx, http.MethodGet,
			repoPath(ref.Repo.Owner, ref.Repo.Name, "pulls", strconv.Itoa(ref.Number), "files"),
			q, nil)
		if err != nil {
			return nil, err
		}
		var files []struct {
			Filename string `json:"filename"`
		}
		if err := json.Unmarshal(resp.Body, &files); err != nil {
			return nil, fmt.Errorf("github scm: decode pull request files: %w", err)
		}
		for _, file := range files {
			paths = append(paths, file.Filename)
		}
		if len(files) < 100 {
			return paths, nil
		}
	}
}
