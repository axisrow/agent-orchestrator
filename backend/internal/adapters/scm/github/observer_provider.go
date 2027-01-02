package github

// This file contains the GitHub implementation of the provider-neutral SCM observer contract.
// It handles repository parsing, REST ETag guards, branch PR discovery, GraphQL
// batch PR reads, failed-check log tails, and review-thread pagination.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const scmBatchCheckContextLimit = 100

const (
	// githubReviewThreadPageSize fetches the latest review window cheaply for
	// the common case while still covering active review feedback.
	githubReviewThreadPageSize = 50
	// githubReviewCommentLimitPerThread stores only the leading comments needed
	// to understand a thread without making one pathological thread dominate
	// GraphQL cost.
	githubReviewCommentLimitPerThread = 5
	// githubReviewThreadMaxPages bounds the explicit older-thread fallback.
	githubReviewThreadMaxPages = 2
	// githubReviewSummaryLimit bounds submitted decisive reviews used for summary links.
	githubReviewSummaryLimit = 20
	// githubCheckRunsMaxPages bounds the pagination when fetching all check runs
	// for a commit. This prevents unbounded pagination on malformed responses.
	githubCheckRunsMaxPages = 10
)

// ParseRepository normalizes a GitHub remote/origin URL into a provider-neutral
// repository key. It accepts https://github.com/owner/repo(.git),
// git@github.com:owner/repo(.git), and path-only owner/repo inputs used by tests.
func (p *Provider) ParseRepository(remote string) (ports.SCMRepo, bool) {
	repo, ok := parseGitHubRepo(remote)
	return repo, ok
}

// RepoPRListGuard checks GitHub's cheap open-PR-list ETag guard.
func (p *Provider) RepoPRListGuard(ctx context.Context, repo ports.SCMRepo, etag string) (ports.SCMGuardResult, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("sort", "updated")
	q.Set("direction", "desc")
	q.Set("per_page", "1")
	resp, err := p.client.doRESTWithETag(ctx, repoPath(repo.Owner, repo.Name, "pulls"), q, etag)
	if err != nil {
		return ports.SCMGuardResult{}, err
	}
	return ports.SCMGuardResult{ETag: firstNonEmptyHeader(resp.ETag, etag), NotModified: resp.NotModified}, nil
}

// ListPRsByRepo lists pull requests in the repository, optionally filtered to
// those updated after updatedAfter (zero = full listing). It paginates the REST
// pulls endpoint using state=open and sort=updated
func (p *Provider) ListPRsByRepo(ctx context.Context, repo ports.SCMRepo, updatedAfter time.Time) ([]ports.SCMPRObservation, error) {
	const perPage = 100
	out := []ports.SCMPRObservation{}
	for page := 1; ; page++ {
		q := url.Values{}
		q.Set("state", "open")
		q.Set("sort", "updated")
		q.Set("direction", "desc")
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		if !updatedAfter.IsZero() {
			q.Set("since", updatedAfter.UTC().Format(time.RFC3339Nano))
		}
		// The (page, since) cursor differs on every call, so the shared ETag
		// cache would retain one full response body per cursor (issue #97).
		// doRESTWithETag skips that cache; the list is never 304-guarded.
		resp, err := p.client.doRESTWithETag(ctx, repoPath(repo.Owner, repo.Name, "pulls"), q, "")
		if err != nil {
			return nil, err
		}
		var pulls []restListPull
		if err := json.Unmarshal(resp.Body, &pulls); err != nil {
			return nil, fmt.Errorf("github scm: decode open PR list: %w", err)
		}
		for _, pull := range pulls {
			out = append(out, restListPullToSCM(pull))
		}
		if len(pulls) < perPage {
			return out, nil
		}
	}
}

// ListOpenPRsByBranch lists the open pull requests whose head is branch in
// repo itself (head=<owner>:<branch>), so PRs from forks are not returned. One
// request: GitHub filters on the server, so a repository's other open PRs
// are never paged through. Reading only the first page of 100 is deliberate:
// GitHub allows one open PR per head and base, so a branch with more than 100
// open PRs would need more than 100 base branches. The GitLab provider pages
// because its client already has a pagination helper; this one has none.
func (p *Provider) ListOpenPRsByBranch(ctx context.Context, repo ports.SCMRepo, branch string) ([]ports.SCMPRObservation, error) {
	pulls, err := p.openPullsByHead(ctx, repo, branch, 100)
	if err != nil {
		return nil, err
	}
	out := make([]ports.SCMPRObservation, 0, len(pulls))
	for _, pull := range pulls {
		out = append(out, restListPullToSCM(pull))
	}
	return out, nil
}

// openPullsByHead lists repo's open pull requests whose head is branch in repo
// itself. GitHub's head filter matches the head repository's current owner. A
// transferred repository still answers under its old name through a redirect,
// but a filter built from the old owner then matches nothing, so an empty
// answer is asked again once under the owner GitHub reports for repo now.
func (p *Provider) openPullsByHead(ctx context.Context, repo ports.SCMRepo, branch string, perPage int) ([]restListPull, error) {
	list := func(owner string) ([]restListPull, error) {
		q := url.Values{}
		q.Set("state", "open")
		q.Set("head", owner+":"+branch)
		q.Set("per_page", strconv.Itoa(perPage))
		resp, err := p.client.doREST(ctx, http.MethodGet, repoPath(repo.Owner, repo.Name, "pulls"), q, nil)
		if err != nil {
			return nil, err
		}
		var pulls []restListPull
		if err := json.Unmarshal(resp.Body, &pulls); err != nil {
			return nil, fmt.Errorf("github scm: decode branch PR list: %w", err)
		}
		return pulls, nil
	}
	pulls, err := list(repo.Owner)
	if err != nil || len(pulls) > 0 {
		return pulls, err
	}
	owner, ok := p.currentOwner(ctx, repo)
	if !ok || strings.EqualFold(owner, repo.Owner) {
		return pulls, nil
	}
	return list(owner)
}

// currentOwnerTTL bounds how long a repository's owner is remembered. Branch
// lookups that find nothing, the common case for a stack parent lookup, would
// otherwise read the repository on every call.
const currentOwnerTTL = 10 * time.Minute

// currentOwner reads the login GitHub reports as repo's owner today, following
// the redirect a renamed or transferred repository answers with. A failed read
// leaves the caller's first answer standing and is not remembered.
func (p *Provider) currentOwner(ctx context.Context, repo ports.SCMRepo) (string, bool) {
	key := strings.ToLower(repo.Owner + "/" + repo.Name)
	now := time.Now()
	p.ownersMu.Lock()
	cached, ok := p.owners[key]
	p.ownersMu.Unlock()
	if ok && now.Before(cached.expires) {
		return cached.login, true
	}
	resp, err := p.client.doREST(ctx, http.MethodGet, repoPath(repo.Owner, repo.Name), nil, nil)
	if err != nil {
		return "", false
	}
	var meta struct {
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if json.Unmarshal(resp.Body, &meta) != nil {
		return "", false
	}
	login := strings.TrimSpace(meta.Owner.Login)
	if login == "" {
		return "", false
	}
	p.ownersMu.Lock()
	if p.owners == nil {
		p.owners = map[string]cachedOwner{}
	}
	p.owners[key] = cachedOwner{login: login, expires: now.Add(currentOwnerTTL)}
	p.ownersMu.Unlock()
	return login, true
}

// githubCheckRunsPageSize fetches the complete check-run set for a commit in a
// single REST page when the commit has no more than this many runs. A commit
// virtually never exceeds GitHub's 100-result cap, so one request carries the
// whole representation and GitHub's ETag reflects every contributing run.
const githubCheckRunsPageSize = 100

// restCheckRunsPage is the GitHub list-check-runs response envelope.
type restCheckRunsPage struct {
	TotalCount int                  `json:"total_count"`
	CheckRuns  []restCommitCheckRun `json:"check_runs"`
}

// restCommitCheckRun is the subset of a GitHub check-run we condition the
// aggregate CI-state guard on.
type restCommitCheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// CommitChecksGuard checks GitHub's per-commit check-runs guard. It conditions
// the fast CI-state guard on the complete check-run set rather than a single
// item: GitHub's ETag for a per_page=1 response only reflects that one run, so
// a different workflow finishing (or failing, or going pending) can leave the
// returned item unchanged and GitHub answers 304 even though the aggregate CI
// state AO displays has changed. Requesting the full page makes the guard
// represent all runs that contribute to the state, and paginating plus
// fingerprinting stays correct when a commit carries more than one page of
// runs. DefaultPRMaxAge remains the safety backstop for PR metadata changes not
// represented by check-state guards.
func (p *Provider) CommitChecksGuard(ctx context.Context, repo ports.SCMRepo, headSHA, etag string) (ports.SCMGuardResult, error) {
	if strings.TrimSpace(headSHA) == "" {
		return ports.SCMGuardResult{}, fmt.Errorf("%w: empty head sha", ErrNotFound)
	}
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(githubCheckRunsPageSize))
	resp, err := p.client.doRESTWithETag(ctx, repoPath(repo.Owner, repo.Name, "commits", headSHA, "check-runs"), q, etag)
	if err != nil {
		return ports.SCMGuardResult{}, err
	}
	if resp.NotModified {
		// GitHub confirmed the whole first page is unchanged, which covers every
		// run for the overwhelmingly common single-page case.
		return ports.SCMGuardResult{ETag: firstNonEmptyHeader(resp.ETag, etag), NotModified: true}, nil
	}
	page, err := decodeRestCheckRunsPage(resp.Body)
	if err != nil {
		// Decode failure is unexpected but shouldn't block the whole repo poll.
		// Return NotModified=false with no ETag so the observer falls back to the
		// full GraphQL refresh path; DefaultPRMaxAge bounds staleness.
		return ports.SCMGuardResult{}, nil //nolint:nilerr // decode failure falls back to the max-age refresh path
	}
	if page.TotalCount > len(page.CheckRuns) {
		// The commit has more runs than one page fits; rely on a stable
		// fingerprint over the complete set instead of a single page's ETag so a
		// transition on a later page still invalidates the guard.
		runs, err := p.fetchRemainingCommitCheckRuns(ctx, repo, headSHA, page)
		if err != nil {
			return ports.SCMGuardResult{}, err
		}
		fp := commitCheckRunsFingerprint(runs)
		if etag == fp {
			return ports.SCMGuardResult{ETag: fp, NotModified: true}, nil
		}
		return ports.SCMGuardResult{ETag: fp}, nil
	}
	// A single page carried the whole representation: GitHub's ETag is the
	// correct validator, so any run transition yields a fresh ETag.
	return ports.SCMGuardResult{ETag: firstNonEmptyHeader(resp.ETag, etag)}, nil
}

// decodeRestCheckRunsPage unmarshals a GitHub list-check-runs body.
func decodeRestCheckRunsPage(body []byte) (restCheckRunsPage, error) {
	var page restCheckRunsPage
	if err := json.Unmarshal(body, &page); err != nil {
		return restCheckRunsPage{}, fmt.Errorf("github scm: decode check runs: %w", err)
	}
	return page, nil
}

// fetchRemainingCommitCheckRuns gathers the check runs a commit carries beyond
// the first page and returns every run across all pages.
func (p *Provider) fetchRemainingCommitCheckRuns(ctx context.Context, repo ports.SCMRepo, headSHA string, page restCheckRunsPage) ([]restCommitCheckRun, error) {
	runs := append([]restCommitCheckRun(nil), page.CheckRuns...)
	for pageNum := 2; len(runs) < page.TotalCount && pageNum <= githubCheckRunsMaxPages; pageNum++ {
		q := url.Values{}
		q.Set("per_page", strconv.Itoa(githubCheckRunsPageSize))
		q.Set("page", strconv.Itoa(pageNum))
		resp, err := p.client.doREST(ctx, http.MethodGet, repoPath(repo.Owner, repo.Name, "commits", headSHA, "check-runs"), q, nil)
		if err != nil {
			return nil, err
		}
		next, err := decodeRestCheckRunsPage(resp.Body)
		if err != nil {
			return nil, err
		}
		runs = append(runs, next.CheckRuns...)
		if len(next.CheckRuns) == 0 {
			break
		}
	}
	return runs, nil
}

// commitCheckRunsFingerprint is a stable hash of a commit's complete check-run
// set, sorted so the order GitHub returns runs in cannot matter. It only hashes
// the fields that determine the aggregate CI state (name, status, conclusion).
func commitCheckRunsFingerprint(runs []restCommitCheckRun) string {
	parts := make([]string, len(runs))
	for i, r := range runs {
		parts[i] = strings.Join([]string{r.Name, r.Status, r.Conclusion}, "\x00")
	}
	return stableCheckFingerprint(parts)
}

// stableCheckFingerprint computes a stable SHA256 hash of a sorted string slice.
// The slice is sorted, joined with "\x1e", then hashed. This shared logic is
// used by both commitCheckRunsFingerprint and githubFailedFingerprint.
func stableCheckFingerprint(parts []string) string {
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1e")))
	return hex.EncodeToString(sum[:])
}

// FetchPullRequests fetches normalized PR/check metadata for up to 25 PR refs
// in one GraphQL request, positionally aligned with refs: out[i] answers
// refs[i]. A PR the batch query could not resolve (deleted repo, permissions,
// an old name recreated so the redirect no longer lands) leaves a
// Fetched=false placeholder carrying ErrNotFound at its index, so the
// observer marks that ref refresh-incomplete and can log the permanent miss
// distinctly from a transient provider failure. The observer owns chunking;
// this method rejects larger batches so tests catch accidental over-batching.
func (p *Provider) FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > 25 {
		return nil, fmt.Errorf("github scm: batch size %d exceeds 25", len(refs))
	}
	query, aliases := buildSCMBatchQuery(refs)
	data, err := p.client.doGraphQL(ctx, query, nil)
	if err != nil && !onlyPRsNotFound(err, data, aliases) {
		return nil, err
	}
	out := make([]ports.SCMObservation, len(refs))
	for i, ref := range refs {
		repoData, _ := data[aliases[i]].(map[string]any)
		pr, _ := repoData["pullRequest"].(map[string]any)
		if pr == nil {
			out[i] = ports.SCMObservation{
				Fetched:  false,
				Provider: ref.Repo.Provider,
				Host:     ref.Repo.Host,
				Repo:     repoFullName(ref.Repo),
				PR:       ports.SCMPRObservation{Number: ref.Number, URL: ref.URL},
				Error:    fmt.Errorf("%w: pull request %s#%d not in batch response", ErrNotFound, repoFullName(ref.Repo), ref.Number),
			}
			continue
		}
		if scmContextsPaginated(pr) {
			if err := p.fetchRemainingCheckContexts(ctx, ref, pr); err != nil {
				// Degrade to a per-ref failure instead of aborting the whole
				// batch (issue #199): a PR with more check contexts than the
				// first page poisoned every other PR sharing its batch, so its
				// snapshot never refreshed and stale check generations lived on
				// the card indefinitely. The observer treats Fetched=false as a
				// transient failure: no durable facts are overwritten and the
				// repo stays refresh-incomplete until a retry succeeds.
				out[i] = ports.SCMObservation{
					Fetched:  false,
					Provider: ref.Repo.Provider,
					Host:     ref.Repo.Host,
					Repo:     repoFullName(ref.Repo),
					PR:       ports.SCMPRObservation{Number: ref.Number, URL: ref.URL},
					Error:    fmt.Errorf("fetch remaining check contexts for %s#%d: %w", repoFullName(ref.Repo), ref.Number, err),
				}
				continue
			}
		}
		out[i] = scmObservationFromGraphQL(ref, pr)
	}
	return out, nil
}

// onlyPRsNotFound reports whether err only says that some of the batch's
// repositories or pull requests were not found, so data still holds the
// others. A NOT_FOUND on a field inside a PR still fails the batch, since
// that PR's data is incomplete.
func onlyPRsNotFound(err error, data map[string]any, aliases []string) bool {
	var miss *notFoundError
	if data == nil || !errors.As(err, &miss) {
		return false
	}
	for _, path := range miss.paths {
		alias, _ := path[0].(string)
		if !slices.Contains(aliases, alias) || len(path) > 2 || (len(path) == 2 && path[1] != "pullRequest") {
			return false
		}
	}
	return true
}

// FetchFailedCheckLogTail fetches and tails a failed GitHub Actions job log.
func (p *Provider) FetchFailedCheckLogTail(ctx context.Context, repo ports.SCMRepo, check ports.SCMCheckObservation) (string, error) {
	if check.ProviderID == "" {
		return "", nil
	}
	jobID, err := strconv.ParseInt(check.ProviderID, 10, 64)
	if err != nil {
		return "", fmt.Errorf("github scm: parse check provider id %q: %w", check.ProviderID, err)
	}
	if jobID <= 0 {
		return "", nil
	}
	log, err := p.fetchJobLogTail(ctx, repo.Owner, repo.Name, jobID)
	if err != nil {
		return "", err
	}
	return tailLines(log, ciFailureLogTailLines), nil
}

// FetchReviewThreads fetches review threads separately from the fast PR/CI path.
func (p *Provider) FetchReviewThreads(ctx context.Context, ref ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	latest, reviews, decision, pi, err := p.fetchReviewThreadPage(ctx, ref, "", true)
	if err != nil {
		return ports.SCMReviewObservation{}, err
	}
	return p.completeReviewWindow(ctx, ref, latest, reviews, decision, pi)
}

// reviewThreadsBatchLimit caps one batched review-thread query, matching the
// alias count the PR-facts batch query carries.
const reviewThreadsBatchLimit = 25

// FetchReviewThreadsBatch fetches review facts for up to 25 PR refs in one
// GraphQL request, positionally aligned with refs. A ref whose PR is missing
// from the response — or whose rare older-window pagination failed — carries
// its error in SCMReviewObservation.Error instead of failing the whole batch,
// so one deleted PR can no longer cost every other ref its review refresh
// (the per-ref failure mode before batching).
func (p *Provider) FetchReviewThreadsBatch(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMReviewObservation, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > reviewThreadsBatchLimit {
		return nil, fmt.Errorf("github scm: batch size %d exceeds %d", len(refs), reviewThreadsBatchLimit)
	}
	query, aliases := buildReviewThreadsBatchQuery(refs)
	data, err := p.client.doGraphQL(ctx, query, nil)
	if err != nil && data == nil {
		return nil, err
	}
	out := make([]ports.SCMReviewObservation, len(refs))
	for i, ref := range refs {
		repoData, _ := data[aliases[i]].(map[string]any)
		pr, _ := repoData["pullRequest"].(map[string]any)
		if pr == nil {
			if err != nil {
				out[i].Error = err
			} else {
				out[i].Error = fmt.Errorf("%w: pull request %s#%d not in review batch response", ErrNotFound, repoFullName(ref.Repo), ref.Number)
			}
			continue
		}
		threads, reviews, decision, pi := parseReviewThreadNode(pr)
		obs, pageErr := p.completeReviewWindow(ctx, ref, threads, reviews, decision, pi)
		if pageErr != nil {
			out[i].Error = pageErr
			continue
		}
		out[i] = obs
	}
	return out, nil
}

// completeReviewWindow adopts the latest review window and, when the window
// boundary is an unresolved thread, fetches one older page so active review
// feedback is not hidden behind the 50-thread cost cap. Shared by the
// single-ref and batched fetch paths.
func (p *Provider) completeReviewWindow(ctx context.Context, ref ports.SCMPRRef, latest []ports.SCMReviewThreadObservation, reviews []ports.SCMReviewSummaryObservation, decision string, pi map[string]any) (ports.SCMReviewObservation, error) {
	if !boolv(pi["hasPreviousPage"]) {
		return ports.SCMReviewObservation{Decision: decision, Reviews: reviews, Threads: latest}, nil
	}
	out := latest
	startCursor := str(pi["startCursor"])
	// GitHub returns nodes in connection order even when selecting last:N, so
	// latest[0] is the oldest thread in the latest window. If that boundary
	// thread is still unresolved, fetch one older window to avoid hiding older
	// active review feedback behind the normal 50-thread cost cap.
	oldestLatestUnresolved := len(latest) == 0 || !latest[0].Resolved
	if oldestLatestUnresolved {
		if startCursor == "" {
			p.logger.Warn("github scm: review thread page is partial but missing start cursor",
				"repo", repoFullName(ref.Repo), "pr", ref.Number)
		} else {
			older, _, _, olderPI, err := p.fetchReviewThreadPage(ctx, ref, startCursor, false)
			if err != nil {
				return ports.SCMReviewObservation{}, err
			}
			combined := make([]ports.SCMReviewThreadObservation, 0, len(older)+len(latest))
			combined = append(combined, older...)
			combined = append(combined, latest...)
			out = combined
			if boolv(olderPI["hasPreviousPage"]) {
				p.logger.Warn("github scm: review thread page limit reached",
					"repo", repoFullName(ref.Repo), "pr", ref.Number,
					"max_pages", githubReviewThreadMaxPages)
			}
		}
	}
	return ports.SCMReviewObservation{Decision: decision, Reviews: reviews, Threads: out, Partial: true}, nil
}

type restListPull struct {
	URL     string `json:"url"`
	HTMLURL string `json:"html_url"`
	NodeID  string `json:"node_id"`
	Number  int    `json:"number"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Head    struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	User struct {
		Login     string `json:"login"`
		AvatarURL string `json:"avatar_url"`
	} `json:"user"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

func restListPullToSCM(pull restListPull) ports.SCMPRObservation {
	closed := strings.EqualFold(pull.State, "closed")
	return ports.SCMPRObservation{
		ProviderID:        pull.NodeID,
		URL:               firstNonEmpty(pull.HTMLURL, pull.URL),
		Number:            pull.Number,
		State:             normalizePRState(pull.Draft, false, closed),
		Draft:             pull.Draft,
		Closed:            closed,
		SourceBranch:      pull.Head.Ref,
		HeadRepo:          pull.Head.Repo.FullName,
		BaseRepo:          pull.Base.Repo.FullName,
		TargetBranch:      pull.Base.Ref,
		HeadSHA:           pull.Head.SHA,
		Title:             pull.Title,
		Description:       pull.Body,
		Author:            pull.User.Login,
		AuthorAvatarURL:   pull.User.AvatarURL,
		BaseSHA:           pull.Base.SHA,
		ProviderState:     pull.State,
		HTMLURL:           pull.HTMLURL,
		CreatedAtProvider: parseGitHubTime(pull.CreatedAt),
		UpdatedAtProvider: parseGitHubTime(pull.UpdatedAt),
	}
}

func buildSCMBatchQuery(refs []ports.SCMPRRef) (string, []string) {
	aliases := make([]string, len(refs))
	var b strings.Builder
	b.WriteString("query{\n")
	for i, ref := range refs {
		alias := fmt.Sprintf("pr%d", i)
		aliases[i] = alias
		_, _ = fmt.Fprintf(&b, "%s: repository(owner:%s,name:%s){ pullRequest(number:%d){ %s } }\n",
			alias, graphQLString(ref.Repo.Owner), graphQLString(ref.Repo.Name), ref.Number, scmPRFields())
	}
	b.WriteString("}")
	return b.String(), aliases
}

func scmPRFields() string {
	return strings.ReplaceAll(`
number id url state isDraft merged closed title body additions deletions changedFiles
mergeable mergeStateStatus reviewDecision headRefName headRefOid baseRefName baseRefOid
createdAt updatedAt mergedAt closedAt
author{ login avatarUrl }
mergeCommit{ oid }
mergedBy{ login }
commits(last:1){ nodes{ commit{ oid statusCheckRollup{ state contexts(first:CONTEXT_LIMIT){ nodes{
  __typename
  ... on CheckRun { name status conclusion startedAt detailsUrl url databaseId checkSuite{ workflowRun{ event runNumber runAttempt workflow{ databaseId } } } }
  ... on StatusContext { context state targetUrl }
} pageInfo{ hasNextPage endCursor } } } } } }
`, "CONTEXT_LIMIT", strconv.Itoa(scmBatchCheckContextLimit))
}

func (p *Provider) fetchRemainingCheckContexts(ctx context.Context, ref ports.SCMPRRef, pr map[string]any) error {
	contexts := statusContexts(pr)
	if contexts == nil {
		return nil
	}
	cursor := pageInfoEndCursor(contexts)
	if cursor == "" {
		return fmt.Errorf("github scm: paginated check contexts for %s#%d missing end cursor", repoFullName(ref.Repo), ref.Number)
	}
	for {
		query := buildCheckContextsQuery(ref, cursor)
		data, err := p.client.doGraphQL(ctx, query, nil)
		if err != nil {
			return fmt.Errorf("github scm: fetch remaining check contexts for %s#%d: %w", repoFullName(ref.Repo), ref.Number, err)
		}
		repoData, _ := data["repo"].(map[string]any)
		pagePR, _ := repoData["pullRequest"].(map[string]any)
		if pagePR == nil {
			return fmt.Errorf("%w: pull request not found in check context response", ErrNotFound)
		}
		pageContexts := statusContexts(pagePR)
		if pageContexts == nil {
			return fmt.Errorf("github scm: check context fallback for %s#%d returned no contexts", repoFullName(ref.Repo), ref.Number)
		}
		appendStatusContextNodes(contexts, pageContexts)
		if !pageInfoHasMore(pageContexts) {
			break
		}
		cursor = pageInfoEndCursor(pageContexts)
		if cursor == "" {
			return fmt.Errorf("github scm: paginated check context page for %s#%d missing end cursor", repoFullName(ref.Repo), ref.Number)
		}
	}
	return nil
}

func buildCheckContextsQuery(ref ports.SCMPRRef, cursor string) string {
	return fmt.Sprintf(`query{
repo: repository(owner:%s,name:%s){ pullRequest(number:%d){
  commits(last:1){ nodes{ commit{ statusCheckRollup{ contexts(first:%d, after:%s){ nodes{
    __typename
    ... on CheckRun { name status conclusion startedAt detailsUrl url databaseId checkSuite{ workflowRun{ event runNumber runAttempt workflow{ databaseId } } } }
    ... on StatusContext { context state targetUrl }
  } pageInfo{ hasNextPage endCursor } } } } } }
} }
}`, graphQLString(ref.Repo.Owner), graphQLString(ref.Repo.Name), ref.Number, scmBatchCheckContextLimit, graphQLString(cursor))
}

func statusContexts(pr map[string]any) map[string]any {
	roll := statusRollup(pr)
	if roll == nil {
		return nil
	}
	contexts, _ := roll["contexts"].(map[string]any)
	return contexts
}

func appendStatusContextNodes(dst, src map[string]any) {
	if dst == nil || src == nil {
		return
	}
	merged, _ := dst["nodes"].([]any)
	for _, n := range nodes(src["nodes"]) {
		merged = append(merged, n)
	}
	dst["nodes"] = merged
	dst["pageInfo"] = src["pageInfo"]
}

func pageInfoEndCursor(connection map[string]any) string {
	pi, _ := connection["pageInfo"].(map[string]any)
	return str(pi["endCursor"])
}

func scmObservationFromGraphQL(ref ports.SCMPRRef, pr map[string]any) ports.SCMObservation {
	checks := scmChecksFromGraphQL(pr)
	failed := failedSCMChecks(checks)
	ci := string(ciSummaryFromRollupState(pr))
	prURL := firstNonEmpty(str(pr["url"]), ref.URL)
	review := string(reviewDecisionFromGraphQL(pr))
	providerMergeable := str(pr["mergeable"])
	providerMergeState := str(pr["mergeStateStatus"])
	mergedAt := parseGitHubTime(str(pr["mergedAt"]))
	merged := boolv(pr["merged"]) || !mergedAt.IsZero()
	closed := boolv(pr["closed"]) && !merged
	draft := boolv(pr["isDraft"])
	canonicalRepo := repoFullName(ref.Repo)
	if owner, repoName, _, err := parsePRURL(prURL); err == nil {
		canonicalRepo = owner + "/" + repoName
	}
	urlAlias := strings.TrimSpace(ref.URL)
	if urlAlias == strings.TrimSpace(prURL) {
		urlAlias = ""
	}
	obs := ports.SCMObservation{
		Fetched:  true,
		Provider: ref.Repo.Provider,
		Host:     ref.Repo.Host,
		Repo:     canonicalRepo,
		PR: ports.SCMPRObservation{
			ProviderID:               str(pr["id"]),
			URL:                      prURL,
			URLAlias:                 urlAlias,
			Number:                   int(num(pr["number"])),
			State:                    normalizePRState(draft, merged, closed),
			Draft:                    draft,
			Merged:                   merged,
			Closed:                   closed,
			SourceBranch:             str(pr["headRefName"]),
			TargetBranch:             str(pr["baseRefName"]),
			HeadSHA:                  firstNonEmpty(str(pr["headRefOid"]), latestCommitOID(pr)),
			Title:                    str(pr["title"]),
			Description:              str(pr["body"]),
			Additions:                int(num(pr["additions"])),
			Deletions:                int(num(pr["deletions"])),
			ChangedFiles:             int(num(pr["changedFiles"])),
			Author:                   authorLogin(pr["author"]),
			AuthorAvatarURL:          authorAvatarURL(pr["author"]),
			BaseSHA:                  str(pr["baseRefOid"]),
			MergeCommitSHA:           mergeCommitOID(pr),
			MergedBy:                 authorLogin(pr["mergedBy"]),
			ProviderState:            str(pr["state"]),
			ProviderMergeable:        providerMergeable,
			ProviderMergeStateStatus: providerMergeState,
			HTMLURL:                  str(pr["url"]),
			CreatedAtProvider:        parseGitHubTime(str(pr["createdAt"])),
			UpdatedAtProvider:        parseGitHubTime(str(pr["updatedAt"])),
			MergedAtProvider:         mergedAt,
			ClosedAtProvider:         parseGitHubTime(str(pr["closedAt"])),
		},
		CI: ports.SCMCIObservation{
			Summary:           ci,
			HeadSHA:           firstNonEmpty(str(pr["headRefOid"]), latestCommitOID(pr)),
			Checks:            checks,
			FailedChecks:      failed,
			FailedFingerprint: githubFailedFingerprint(firstNonEmpty(str(pr["headRefOid"]), latestCommitOID(pr)), failed),
		},
		Review: ports.SCMReviewObservation{Decision: review},
	}
	obs.Mergeability = mergeabilityObservation(providerMergeable, providerMergeState, ci, review, draft, merged)
	return obs
}

// ciSummaryFromRollupState maps the batch-query rollup onto domain.CIState.
// With a complete (non-paginated) context set the nodes are ground truth —
// classified by the latest run per check name (ciStateFromContextNodes):
// GitHub's aggregate state can stay FAILURE while re-run superseded red
// checks already show green (issue #230), and trusting it froze
// ci_state=failing over zero failing checks with mergeability blocked on
// ci_failing. The shared classifier also keeps any latest run that is
// queued or in progress at pending: an in-flight run can still flip an
// earlier failure, so running must not read as failing (issue #227). A
// paginated view still defaults to the conservative aggregate verdict (a
// failure could hide on the unseen page) — except when the visible nodes
// themselves prove the aggregate's failure signal benign: a superseded
// failure-class run whose name's latest run is green. An empty view falls
// back to the aggregate, but a FAILURE verdict is dropped when the provider
// reports mergeStateStatus CLEAN (the same stale-aggregate pattern;
// UNSTABLE/BLOCKED keep it). An empty view with no decidable aggregate is
// the terminal "no checks" verdict (issue #170): a commit with neither
// check runs nor status contexts will never produce a different answer on
// re-poll, so it must not read as an in-flight load.
func ciSummaryFromRollupState(pr map[string]any) domain.CIState {
	roll := statusRollup(pr)
	if roll == nil {
		if hasCommits(pr) {
			return domain.CINone
		}
		return domain.CIUnknown
	}
	contexts, _ := roll["contexts"].(map[string]any)
	rawNodes := nodes(contexts["nodes"])
	if len(rawNodes) == 0 {
		state := mapRollupState(str(roll["state"]))
		if state == domain.CIFailing && mergeStateStatusClean(pr) {
			return domain.CIPassing
		}
		if state == domain.CIUnknown && !pageInfoHasMore(contexts) {
			return domain.CINone
		}
		return state
	}
	state := ciStateFromContextNodes(rawNodes)
	if !pageInfoHasMore(contexts) {
		return state
	}
	if state == domain.CIFailing {
		return domain.CIFailing
	}
	if state == domain.CIPassing && nodesHideSupersededFailures(rawNodes) {
		return domain.CIPassing
	}
	// A FAILURE aggregate over a latest set whose runs are all cancelled is
	// the rollup counting cancelled as failed (#8000): nothing failed and
	// nothing is running, so settle unknown instead of failing.
	if state == domain.CIUnknown && hasCancelledCheck(rawNodes) {
		return domain.CIUnknown
	}
	return mapRollupState(str(roll["state"]))
}

// nodesHideSupersededFailures reports whether collapsing rawNodes to the
// latest run per check name removed at least one failure-class run whose
// replacement is not failure-class — i.e. the visible set contains a
// superseded red run (cancelled/failed) that GitHub's check UI does not
// render, which explains a FAILURE aggregate without any current failure.
// Template-placeholder rows (issue #230, BeamCraft#415) are hidden by
// construction — the UI never renders a "(${{ matrix.os }})" name — so a
// cancelled placeholder itself explains the aggregate with no replacement
// needed.
func nodesHideSupersededFailures(rawNodes []map[string]any) bool {
	latest := make(map[string]int, len(rawNodes))
	for i, n := range rawNodes {
		name := checkNodeName(n)
		if name == "" {
			continue
		}
		prev, seen := latest[name]
		if !seen || checkRunDatabaseID(n) >= checkRunDatabaseID(rawNodes[prev]) {
			latest[name] = i
		}
	}
	for i, n := range rawNodes {
		st := checkStatusFromGraphQL(n)
		if st != domain.PRCheckFailed && st != domain.PRCheckCancelled {
			continue
		}
		if str(n["__typename"]) == "CheckRun" && templatePlaceholderName(checkNodeName(n)) {
			return true
		}
		keptIdx, ok := latest[checkNodeName(n)]
		if !ok || keptIdx == i {
			continue
		}
		if ks := checkStatusFromGraphQL(rawNodes[keptIdx]); ks != domain.PRCheckFailed && ks != domain.PRCheckCancelled {
			return true
		}
	}
	return false
}

// hasCancelledCheck reports whether any latest run per check name is
// cancelled (#8000): the rollup aggregate counts cancelled as failure, so a
// FAILURE aggregate over an all-cancelled latest set settles as unknown
// instead of failing.
func hasCancelledCheck(rawNodes []map[string]any) bool {
	for _, n := range latestRunNodesByName(rawNodes) {
		if checkStatusFromGraphQL(n) == domain.PRCheckCancelled {
			return true
		}
	}
	return false
}

func scmContextsPaginated(pr map[string]any) bool {
	return pageInfoHasMore(statusContexts(pr))
}

func scmChecksFromGraphQL(pr map[string]any) []ports.SCMCheckObservation {
	roll := statusRollup(pr)
	contexts, _ := roll["contexts"].(map[string]any)
	rawNodes := latestRunNodesByName(nodes(contexts["nodes"]))
	out := make([]ports.SCMCheckObservation, 0, len(rawNodes))
	for _, n := range rawNodes {
		typ := str(n["__typename"])
		var ch ports.SCMCheckObservation
		switch typ {
		case "CheckRun":
			ch.Name = str(n["name"])
			ch.Status = string(checkStatusFromGraphQL(n))
			ch.Conclusion = strings.ToLower(str(n["conclusion"]))
			ch.URL = firstNonEmpty(str(n["detailsUrl"]), str(n["url"]))
			if id := int64(num(n["databaseId"])); id > 0 {
				ch.ProviderID = strconv.FormatInt(id, 10)
			}
		case "StatusContext":
			ch.Name = str(n["context"])
			ch.Status = string(checkStatusFromGraphQL(n))
			ch.Conclusion = strings.ToLower(str(n["state"]))
			ch.URL = str(n["targetUrl"])
		default:
			continue
		}
		if ch.Name == "" {
			continue
		}
		out = append(out, ch)
	}
	return out
}

func failedSCMChecks(checks []ports.SCMCheckObservation) []ports.SCMCheckObservation {
	out := make([]ports.SCMCheckObservation, 0, len(checks))
	for _, ch := range checks {
		if isFailingCheckStatus(domain.PRCheckStatus(ch.Status)) {
			out = append(out, ch)
		}
	}
	return out
}

func githubFailedFingerprint(head string, checks []ports.SCMCheckObservation) string {
	if len(checks) == 0 {
		return ""
	}
	parts := make([]string, len(checks))
	for i, ch := range checks {
		parts[i] = strings.Join([]string{head, ch.Name, ch.Status, ch.Conclusion, ch.URL, ch.ProviderID}, "\x00")
	}
	return stableCheckFingerprint(parts)
}

// mergeabilityObservation derives the mergeability verdict from the provider
// facts of one observation. A merged PR has no mergeability: GitHub keeps
// serving its cached mergeable/mergeStateStatus after the merge, so the
// DIRTY/CONFLICTING branch must be unreachable for one.
func mergeabilityObservation(providerMergeable, providerMergeState, ci, review string, draft, merged bool) ports.SCMMergeabilityObservation {
	state := strings.ToUpper(strings.TrimSpace(providerMergeState))
	mergeable := strings.ToUpper(strings.TrimSpace(providerMergeable))
	out := ports.SCMMergeabilityObservation{State: string(domain.MergeUnknown)}
	addBlocker := func(b string) { out.Blockers = append(out.Blockers, b) }
	if merged {
		return out
	}
	if state == "DIRTY" || mergeable == "CONFLICTING" {
		out.State = string(domain.MergeConflicting)
		out.Conflict = true
		addBlocker("conflicts")
		return out
	}
	if state == "BEHIND" || state == "BEHIND_BASE" {
		out.BehindBase = true
		addBlocker("behind_base")
	}
	if state == "BLOCKED" {
		out.State = string(domain.MergeBlocked)
		addBlocker("blocked_by_provider")
	}
	// UNSTABLE outranks draft / CI / review (doc.go rule 3, and the
	// mergeabilityFromGraphQL sibling): GitHub reports UNSTABLE when the PR
	// *is* mergeable but a non-required check failed or is pending. Such a PR
	// also has a FAILURE rollup (-> ci == failing), so leaving this below the
	// blockers downgraded every genuinely-mergeable UNSTABLE PR to blocked.
	// That failing check can be pure history: a superseded red run whose
	// name's latest run is already green leaves our latest-per-name
	// aggregate passing while GitHub still serves UNSTABLE from the raw
	// rollup (issue #397). GitHub itself calls such a head mergeable
	// (mergeable=MERGEABLE), so with a green aggregate, no draft, and no
	// review blocker the head is mergeable here too. A pending aggregate
	// keeps UNSTABLE: a run can still flip an earlier failure.
	if state == "UNSTABLE" {
		if ci == string(domain.CIPassing) && mergeable == "MERGEABLE" && !draft &&
			(review == "" || review == string(domain.ReviewApproved) || review == string(domain.ReviewNone)) {
			out.State = string(domain.MergeMergeable)
			out.Mergeable = true
			return out
		}
		out.State = string(domain.MergeUnstable)
		return out
	}
	if draft {
		out.State = string(domain.MergeBlocked)
		addBlocker("draft")
	}
	if ci == string(domain.CIFailing) {
		out.State = string(domain.MergeBlocked)
		addBlocker("ci_failing")
	}
	switch review {
	case string(domain.ReviewChangesRequest):
		out.State = string(domain.MergeBlocked)
		addBlocker("changes_requested")
	case string(domain.ReviewRequired):
		out.State = string(domain.MergeBlocked)
		addBlocker("review_required")
	}
	if out.State == string(domain.MergeBlocked) {
		return out
	}
	if mergeable == "MERGEABLE" && (state == "CLEAN" || state == "HAS_HOOKS" || state == "") &&
		(review == "" || review == string(domain.ReviewApproved) || review == string(domain.ReviewNone)) && !draft {
		out.State = string(domain.MergeMergeable)
		out.Mergeable = true
		return out
	}
	return out
}

func (p *Provider) fetchReviewThreadPage(ctx context.Context, ref ports.SCMPRRef, beforeCursor string, includeReviews bool) ([]ports.SCMReviewThreadObservation, []ports.SCMReviewSummaryObservation, string, map[string]any, error) {
	query := buildReviewThreadsQuery(ref, beforeCursor, includeReviews)
	data, err := p.client.doGraphQL(ctx, query, nil)
	if err != nil {
		return nil, nil, "", nil, err
	}
	repoData, _ := data["repo"].(map[string]any)
	pr, _ := repoData["pullRequest"].(map[string]any)
	if pr == nil {
		return nil, nil, "", nil, fmt.Errorf("%w: pull request not found in review response", ErrNotFound)
	}
	threads, reviews, decision, pi := parseReviewThreadNode(pr)
	return threads, reviews, decision, pi, nil
}

// parseReviewThreadNode reads one pullRequest node's review facts: the
// thread list, submitted review summaries, the decision, and the thread
// pagination info. Shared by the single-ref and batched fetch paths.
func parseReviewThreadNode(pr map[string]any) ([]ports.SCMReviewThreadObservation, []ports.SCMReviewSummaryObservation, string, map[string]any) {
	decision := string(reviewDecisionFromGraphQL(pr))
	reviewSummaries, _ := pr["reviewSummaries"].(map[string]any)
	reviews := make([]ports.SCMReviewSummaryObservation, 0, len(nodes(reviewSummaries["nodes"])))
	for _, review := range nodes(reviewSummaries["nodes"]) {
		summary := scmReviewSummaryFromGraphQL(review)
		if summary.ID == "" && summary.URL == "" {
			continue
		}
		reviews = append(reviews, summary)
	}
	threads, _ := pr["reviewThreads"].(map[string]any)
	out := make([]ports.SCMReviewThreadObservation, 0, len(nodes(threads["nodes"])))
	for _, th := range nodes(threads["nodes"]) {
		out = append(out, scmThreadFromGraphQL(th))
	}
	pi, _ := threads["pageInfo"].(map[string]any)
	return out, reviews, decision, pi
}

func buildReviewThreadsQuery(ref ports.SCMPRRef, beforeCursor string, includeReviews bool) string {
	before := "null"
	if beforeCursor != "" {
		before = graphQLString(beforeCursor)
	}
	reviewSelection := ""
	if includeReviews {
		reviewSelection = fmt.Sprintf(" reviewSummaries: reviews(last:%d, states:[APPROVED,CHANGES_REQUESTED,COMMENTED]){ nodes{ id state url submittedAt body commit{ oid } author{ login __typename } } }", githubReviewSummaryLimit)
	}
	return fmt.Sprintf(`query{
repo: repository(owner:%s,name:%s){ pullRequest(number:%d){ reviewDecision%s reviewThreads(last:%d, before:%s){ nodes{
  id isResolved isOutdated path line
  comments(first:%d){ nodes{ id body url pullRequestReview{ databaseId } author{ login __typename } } }
} pageInfo{ hasPreviousPage startCursor } } } }
}`, graphQLString(ref.Repo.Owner), graphQLString(ref.Repo.Name), ref.Number, reviewSelection, githubReviewThreadPageSize, before, githubReviewCommentLimitPerThread)
}

// buildReviewThreadsBatchQuery builds one query carrying every ref's review
// facts under an alias, positionally aligned with refs — the same alias
// pattern as the PR-facts batch query.
func buildReviewThreadsBatchQuery(refs []ports.SCMPRRef) (string, []string) {
	aliases := make([]string, len(refs))
	var b strings.Builder
	b.WriteString("query{\n")
	for i, ref := range refs {
		alias := fmt.Sprintf("pr%d", i)
		aliases[i] = alias
		_, _ = fmt.Fprintf(&b, "%s: repository(owner:%s,name:%s){ pullRequest(number:%d){ reviewDecision reviewSummaries: reviews(last:%d, states:[APPROVED,CHANGES_REQUESTED,COMMENTED]){ nodes{ id state url submittedAt body commit{ oid } author{ login __typename } } } reviewThreads(last:%d){ nodes{"+
			" id isResolved isOutdated path line"+
			" comments(first:%d){ nodes{ id body url pullRequestReview{ databaseId } author{ login __typename } } }"+
			" } pageInfo{ hasPreviousPage startCursor } } } }\n", // closes the thread nodes; after pageInfo: reviewThreads, pullRequest, repository
			alias, graphQLString(ref.Repo.Owner), graphQLString(ref.Repo.Name), ref.Number, githubReviewSummaryLimit, githubReviewThreadPageSize, githubReviewCommentLimitPerThread)
	}
	b.WriteString("}")
	return b.String(), aliases
}

func scmReviewSummaryFromGraphQL(review map[string]any) ports.SCMReviewSummaryObservation {
	author, _ := review["author"].(map[string]any)
	commit, _ := review["commit"].(map[string]any)
	return ports.SCMReviewSummaryObservation{
		ID:          str(review["id"]),
		Author:      str(author["login"]),
		State:       string(reviewStateFromGraphQL(review["state"])),
		URL:         str(review["url"]),
		Body:        str(review["body"]),
		TargetSHA:   str(commit["oid"]),
		IsBot:       isBotAuthor(author),
		SubmittedAt: parseGitHubTime(str(review["submittedAt"])),
	}
}

func reviewStateFromGraphQL(state any) domain.ReviewDecision {
	switch strings.ToUpper(strings.TrimSpace(str(state))) {
	case "APPROVED":
		return domain.ReviewApproved
	case "CHANGES_REQUESTED":
		return domain.ReviewChangesRequest
	case "REVIEW_REQUIRED":
		return domain.ReviewRequired
	default:
		return domain.ReviewNone
	}
}

func scmThreadFromGraphQL(th map[string]any) ports.SCMReviewThreadObservation {
	out := ports.SCMReviewThreadObservation{
		ID:       str(th["id"]),
		Path:     str(th["path"]),
		Line:     int(num(th["line"])),
		Resolved: boolv(th["isResolved"]),
		Outdated: boolv(th["isOutdated"]),
	}
	comments, _ := th["comments"].(map[string]any)
	commentNodes := nodes(comments["nodes"])
	allCommentsBot := len(commentNodes) > 0
	for _, cn := range commentNodes {
		author, _ := cn["author"].(map[string]any)
		parentReview, _ := cn["pullRequestReview"].(map[string]any)
		isBot := isBotAuthor(author)
		if !isBot {
			allCommentsBot = false
		}
		out.Comments = append(out.Comments, ports.SCMReviewCommentObservation{
			ID:       str(cn["id"]),
			ReviewID: decimalID(parentReview["databaseId"]),
			Author:   str(author["login"]),
			Body:     str(cn["body"]),
			URL:      str(cn["url"]),
			IsBot:    isBot,
		})
	}
	out.IsBot = allCommentsBot
	return out
}

func parseGitHubRepo(remote string) (ports.SCMRepo, bool) {
	raw := strings.TrimSpace(remote)
	if raw == "" {
		return ports.SCMRepo{}, false
	}
	if strings.HasPrefix(raw, "git@") {
		raw = strings.TrimPrefix(raw, "git@")
		parts := strings.SplitN(raw, ":", 2)
		if len(parts) != 2 {
			return ports.SCMRepo{}, false
		}
		host := strings.ToLower(parts[0])
		owner, name, ok := splitOwnerRepo(parts[1])
		return makeGitHubRepo(host, owner, name), ok && isGitHubHost(host)
	}
	if !strings.Contains(raw, "://") && strings.Count(strings.Trim(raw, "/"), "/") == 1 {
		owner, name, ok := splitOwnerRepo(raw)
		return makeGitHubRepo("github.com", owner, name), ok
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ports.SCMRepo{}, false
	}
	host := strings.ToLower(u.Host)
	owner, name, ok := splitOwnerRepo(u.Path)
	return makeGitHubRepo(host, owner, name), ok && isGitHubHost(host)
}

func splitOwnerRepo(p string) (string, string, bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) < 2 {
		return "", "", false
	}
	owner := parts[0]
	name := strings.TrimSuffix(parts[1], ".git")
	return owner, name, owner != "" && name != ""
}

func makeGitHubRepo(host, owner, name string) ports.SCMRepo {
	return ports.SCMRepo{Provider: "github", Host: host, Owner: owner, Name: name, Repo: owner + "/" + name}
}

func isGitHubHost(host string) bool {
	return host == "github.com" || host == "www.github.com" || host == "api.github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.io")
}

func graphQLString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

func repoFullName(repo ports.SCMRepo) string {
	if repo.Repo != "" {
		return repo.Repo
	}
	return repo.Owner + "/" + repo.Name
}

func normalizePRState(draft, merged, closed bool) string {
	switch {
	case merged:
		return string(domain.PRStateMerged)
	case closed:
		return string(domain.PRStateClosed)
	case draft:
		return string(domain.PRStateDraft)
	default:
		return string(domain.PRStateOpen)
	}
}

func parseGitHubTime(s string) time.Time {
	if strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func authorLogin(v any) string {
	author, _ := v.(map[string]any)
	return str(author["login"])
}

func authorAvatarURL(v any) string {
	author, _ := v.(map[string]any)
	return str(author["avatarUrl"])
}

func mergeCommitOID(pr map[string]any) string {
	mc, _ := pr["mergeCommit"].(map[string]any)
	return str(mc["oid"])
}

func latestCommitOID(pr map[string]any) string {
	commits, _ := pr["commits"].(map[string]any)
	for _, n := range nodes(commits["nodes"]) {
		commit, _ := n["commit"].(map[string]any)
		if oid := str(commit["oid"]); oid != "" {
			return oid
		}
	}
	return ""
}
