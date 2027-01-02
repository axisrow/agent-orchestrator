package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ciFailureLogTailLines is the number of trailing lines of a failed job's
// log we splice into the observation. 20 lines is enough to catch the
// usual "X tests failed" tail without bloating the per-PR row.
const ciFailureLogTailLines = 20

// ProviderOptions configures a Provider. Production code typically sets
// Token; tests inject a pre-built Client pointed at httptest.
type ProviderOptions struct {
	Client     *Client
	HTTPClient *http.Client
	Token      TokenSource
	// SkipTokenPreflight defers token validation until the first provider call.
	// Daemon wiring uses this so gh-token shell-out never blocks readiness.
	SkipTokenPreflight bool
	RESTBase           string
	GraphQLURL         string
	UserAgent          string
	Logger             *slog.Logger
}

// Provider observes one GitHub pull request and returns a normalized
// ports.PRObservation for the PR Manager to persist. There is no polling
// loop in v1 — the loop is a follow-up PR (#35); this adapter is the
// observation primitive that loop will call.
type Provider struct {
	client           *Client
	logger           *slog.Logger
	identityMu       sync.Mutex
	identity         ports.SCMIdentity
	identityResolved bool
	// owners caches each repository's current owner login for head-filtered
	// branch lookups, keyed by the configured lowercase owner/name.
	ownersMu sync.Mutex
	owners   map[string]cachedOwner
}

type cachedOwner struct {
	login   string
	expires time.Time
}

// NewProvider returns a Provider. If opts.Client is supplied it is used
// verbatim; otherwise a Client is built from the other options. When a
// Token source is supplied it is exercised once so missing credentials
// surface at daemon startup rather than at first observation, unless
// SkipTokenPreflight is set. Tests that want an unauthenticated fake pass
// opts.Client directly.
func NewProvider(opts ProviderOptions) (*Provider, error) {
	if opts.Client == nil && opts.Token != nil && !opts.SkipTokenPreflight {
		if _, err := opts.Token.Token(context.Background()); err != nil {
			return nil, err
		}
	}
	c := opts.Client
	if c == nil {
		c = NewClient(ClientOptions{
			HTTPClient: opts.HTTPClient,
			Token:      opts.Token,
			RESTBase:   opts.RESTBase,
			GraphQLURL: opts.GraphQLURL,
			UserAgent:  opts.UserAgent,
		})
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{client: c, logger: logger}, nil
}

// SCMCredentialsAvailable checks whether this provider can obtain a token. The
// SCM observer calls it lazily during the first poll that has SCM subjects, so
// daemon readiness is not blocked by shelling out to gh auth token and idle
// daemons do not warn about missing credentials.
func (p *Provider) SCMCredentialsAvailable(ctx context.Context) (bool, error) {
	if p.client == nil || p.client.tokens == nil {
		return true, nil
	}
	if _, err := p.client.tokens.Token(ctx); err != nil {
		if errors.Is(err, ErrNoToken) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AuthenticatedIdentity returns the account associated with the active GitHub
// token. Successful results are cached for the provider's lifetime.
func (p *Provider) AuthenticatedIdentity(ctx context.Context) (ports.SCMIdentity, error) {
	p.identityMu.Lock()
	defer p.identityMu.Unlock()
	if p.identityResolved {
		return p.identity, nil
	}
	identity, err := p.ReadAuthenticatedIdentity(ctx)
	if err != nil {
		return ports.SCMIdentity{}, err
	}
	p.identity = identity
	p.identityResolved = true
	return p.identity, nil
}

// ReadAuthenticatedIdentity is the uncached native account read used at the
// ordinary automatic-merge evidence boundary. It does not grant permission.
func (p *Provider) ReadAuthenticatedIdentity(ctx context.Context) (ports.SCMIdentity, error) {
	user, err := p.readAuthenticatedUser(ctx)
	if err != nil {
		return ports.SCMIdentity{}, err
	}
	return ports.SCMIdentity{Login: strings.TrimSpace(user.Login), Human: strings.EqualFold(strings.TrimSpace(user.Type), "User")}, nil
}

type authenticatedGitHubUser struct {
	ID    json.RawMessage `json:"id"`
	Login string          `json:"login"`
	Type  string          `json:"type"`
}

func (p *Provider) readAuthenticatedUser(ctx context.Context) (authenticatedGitHubUser, error) {
	var user authenticatedGitHubUser
	resp, err := p.client.doREST(ctx, http.MethodGet, "/user", nil, nil)
	if err != nil {
		return user, err
	}
	if err := json.Unmarshal(resp.Body, &user); err != nil {
		return authenticatedGitHubUser{}, fmt.Errorf("github scm: decode authenticated user: %w", err)
	}
	return user, nil
}

// ReadAuthenticatedMergeOwner is uncached and preserves exact provider
// spelling for the explicit ordinary ownership fence. Missing/invalid
// native IDs, unknown/bot type, and malformed names cannot satisfy its grant.
func (p *Provider) ReadAuthenticatedMergeOwner(ctx context.Context) (ports.SCMMergeOwnerIdentity, error) {
	user, err := p.readAuthenticatedUser(ctx)
	if err != nil {
		return ports.SCMMergeOwnerIdentity{}, err
	}
	var id int64
	if len(user.ID) > 0 {
		if err := json.Unmarshal(user.ID, &id); err != nil {
			return ports.SCMMergeOwnerIdentity{}, fmt.Errorf("github scm: decode native account ID: %w", err)
		}
	}
	return ports.SCMMergeOwnerIdentity{Login: user.Login, ID: id, Human: user.Type == "User"}, nil
}

// Observe fetches the current state of one PR by its github.com URL and
// returns a normalized ports.PRObservation. Any required network call
// failing yields Fetched=false (caller must not infer "PR closed" from a
// failed observation).
func (p *Provider) Observe(ctx context.Context, prURL string) (ports.PRObservation, error) {
	out := ports.PRObservation{URL: prURL}
	owner, repo, number, err := parsePRURL(prURL)
	if err != nil {
		return out, err
	}
	out.Number = number

	rest, err := p.fetchRESTPull(ctx, owner, repo, number)
	if err != nil {
		// Network/auth/rate-limit failures must surface as Fetched:false.
		// Stable terminal states like 404 also surface that way — the PR
		// Manager keeps the prior row rather than fabricating closed/merged.
		return out, scmObserveError(err)
	}

	out.Draft = rest.Draft
	out.Merged = rest.Merged || (rest.MergedAt != "")
	out.Closed = strings.EqualFold(rest.State, "closed") && !out.Merged

	gq, err := p.fetchGraphQL(ctx, owner, repo, number)
	if err != nil {
		return out, scmObserveError(err)
	}

	out.CI = ciSummaryFromGraphQL(gq)
	out.Review = reviewDecisionFromGraphQL(gq)
	out.Mergeability = mergeabilityFromGraphQL(gq, rest, out.CI, out.Review)
	// Raw provider mergeability rides along so the lifecycle merge-conflict
	// re-arm can read "blocked/unknown but provider-confirmed clean" (upstream
	// #13524): the synthesized state alone must not decide a conflict ended.
	out.ProviderMergeable = str(gq["mergeable"])
	out.ProviderMergeStateStatus = firstNonEmpty(str(gq["mergeStateStatus"]), rest.MergeableState)
	out.Checks = checksFromGraphQL(gq, rest.Head.SHA)
	out.Comments = commentsFromGraphQL(gq)

	// Log-tail enrichment is best-effort: a job-log fetch failure must not
	// flip the observation to Fetched:false, because we already have the
	// authoritative CI summary from GraphQL. Stamp a one-liner instead.
	for i := range out.Checks {
		if !isFailingCheckStatus(out.Checks[i].Status) {
			continue
		}
		jobID := jobIDForCheck(gq, out.Checks[i].Name)
		if jobID == 0 {
			continue
		}
		log, fetchErr := p.fetchJobLogTail(ctx, owner, repo, jobID)
		if fetchErr != nil {
			out.Checks[i].LogTail = fmt.Sprintf("<log fetch failed: %s>", scrubError(fetchErr))
			continue
		}
		out.Checks[i].LogTail = tailLines(log, ciFailureLogTailLines)
	}

	out.Fetched = true
	return out, nil
}

func scmObserveError(err error) error {
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: %w", ports.ErrSCMPRNotFound, err)
	}
	return err
}

// ---------------------------------------------------------------------------
// REST: pull payload
// ---------------------------------------------------------------------------

type restPull struct {
	State    string `json:"state"`
	Draft    bool   `json:"draft"`
	Merged   bool   `json:"merged"`
	MergedAt string `json:"merged_at"`
	Head     struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
}

func (p *Provider) fetchRESTPull(ctx context.Context, owner, repo string, number int) (restPull, error) {
	resp, err := p.client.doREST(ctx, http.MethodGet, repoPath(owner, repo, "pulls", strconv.Itoa(number)), nil, nil)
	if err != nil {
		return restPull{}, err
	}
	if len(resp.Body) == 0 {
		return restPull{}, errors.New("github scm: empty pull response")
	}
	var pull restPull
	if err := json.Unmarshal(resp.Body, &pull); err != nil {
		return restPull{}, fmt.Errorf("github scm: decode pull: %w", err)
	}
	return pull, nil
}

// ---------------------------------------------------------------------------
// GraphQL: the heavy lift
// ---------------------------------------------------------------------------

// graphQLCheckContextLimit caps how many statusCheckRollup contexts we
// request in one GraphQL hop. 100 is GitHub's documented per-page max
// for the contexts connection. When the rollup has MORE than this many
// contexts the response surfaces pageInfo.hasNextPage=true and
// ciSummaryFromGraphQL is conservative (see the "CIUnknown on
// hasNextPage when not already CIFailing" branch — a partial visible
// set could hide a failure, so we degrade the verdict rather than
// risk reporting a broken PR as passing).
const graphQLCheckContextLimit = 100

// prObservationQuery is the GraphQL query (derived from PR #28, credited
// to @whoisasx) that pulls everything we need in one round trip:
//   - reviewDecision (APPROVED / CHANGES_REQUESTED / REVIEW_REQUIRED / null)
//   - mergeable + mergeStateStatus (DIRTY / BLOCKED / UNSTABLE / CLEAN / ...)
//   - latest commit's statusCheckRollup (CheckRuns + StatusContexts) so we
//     can derive a CIState without an extra REST hop, and so that bot vs
//     human is detected via __typename on review comments.
const prObservationQuery = `query($owner:String!,$repo:String!,$number:Int!){
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      number
      url
      state
      isDraft
      merged
      closed
      mergeable
      mergeStateStatus
      reviewDecision
      headRefOid
      commits(last:1){ nodes{ commit{
        oid
        statusCheckRollup{
          state
          contexts(first:CONTEXT_LIMIT){
            nodes{
              __typename
              ... on CheckRun  { name status conclusion detailsUrl url databaseId checkSuite{ workflowRun{ event runNumber runAttempt workflow{ databaseId } } } }
              ... on StatusContext { context state targetUrl }
            }
            pageInfo{ hasNextPage }
          }
        }
      } } }
      reviewThreads(last:100){ nodes{
        id
        isResolved
        comments(first:100){ nodes{
          id
          body
          path
          line
          url
          pullRequestReview{ databaseId }
          author{ login __typename }
        } }
      } }
    }
  }
}`

func (p *Provider) fetchGraphQL(ctx context.Context, owner, repo string, number int) (map[string]any, error) {
	q := strings.Replace(prObservationQuery, "CONTEXT_LIMIT", strconv.Itoa(graphQLCheckContextLimit), 1)
	data, err := p.client.doGraphQL(ctx, q, map[string]any{"owner": owner, "repo": repo, "number": number})
	if err != nil {
		return nil, err
	}
	repoData, _ := data["repository"].(map[string]any)
	pr, _ := repoData["pullRequest"].(map[string]any)
	if pr == nil {
		return nil, fmt.Errorf("%w: pull request not found in graphql response", ErrNotFound)
	}
	return pr, nil
}

// ---------------------------------------------------------------------------
// REST: per-job log tail
// ---------------------------------------------------------------------------

func (p *Provider) fetchJobLogTail(ctx context.Context, owner, repo string, jobID int64) (string, error) {
	logPath := repoPath(owner, repo, "actions", "jobs", strconv.FormatInt(jobID, 10), "logs")
	body, err := p.client.fetchPlainText(ctx, logPath)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// ---------------------------------------------------------------------------
// Projection helpers
// ---------------------------------------------------------------------------

// ciSummaryFromGraphQL maps the per-PR status rollup onto domain.CIState.
// The verdict follows the latest run per check name (see
// ciStateFromContextNodes): a complete, failure-free latest-run set is
// ground truth even when GitHub's aggregate state says FAILURE — the
// aggregate keeps counting superseded runs that GitHub's own check UI does
// not render (issue #230). While any latest run is still queued or in
// progress the verdict is pending: an in-flight run can still flip an
// earlier failure, so "running" must not be reported as failing
// (issue #227). A cancelled latest run is not a failure (#8000): with
// nothing running it settles as unknown — it proved nothing, so the PR
// must not read as passing. When the rollup is paginated (pageInfo.hasNextPage=true)
// the verdict is conservative: a known failure is still safe — failures
// don't get un-failed by more pages — but passing/pending/unknown verdicts
// could hide a failing context on the next page, so we degrade them to
// CIUnknown rather than risk reporting a broken PR as ready.
func ciSummaryFromGraphQL(pr map[string]any) domain.CIState {
	roll := statusRollup(pr)
	if roll == nil {
		// A PR always has at least one commit, so a missing rollup with a
		// present commit means GitHub returned no status blob at all: the head
		// commit has no checks (issue #170). Without a commit the payload is
		// incomplete, so stay unknown.
		if hasCommits(pr) {
			return domain.CINone
		}
		return domain.CIUnknown
	}
	contexts, _ := roll["contexts"].(map[string]any)
	rawNodes := nodes(contexts["nodes"])
	if len(rawNodes) == 0 {
		// GitHub returns a top-level "state" on the rollup even when the
		// nodes list is empty (e.g. SUCCESS / FAILURE / PENDING). Honor it
		// rather than returning CIUnknown for an otherwise-decided PR — but
		// never let the aggregate assert failing against a provider CLEAN
		// merge state (issue #230): CLEAN means GitHub considers every
		// required check green, so a FAILURE aggregate alongside it is the
		// stale-aggregate pattern, not a real failure.
		state := mapRollupState(str(roll["state"]))
		if state == domain.CIFailing && mergeStateStatusClean(pr) {
			return domain.CIPassing
		}
		if state == domain.CIUnknown && !pageInfoHasMore(contexts) {
			// Zero contexts with no decidable aggregate state is the terminal
			// "no checks" verdict (issue #170): a re-poll of the same commit
			// cannot produce a different answer.
			return domain.CINone
		}
		return state
	}
	state := ciStateFromContextNodes(rawNodes)
	if state != domain.CIFailing && pageInfoHasMore(contexts) {
		return domain.CIUnknown
	}
	return state
}

// ciStateFromContextNodes classifies a rollup context set by the LATEST run
// per check name (the rows GitHub's check UI renders): while any latest run
// is queued or in progress the verdict is pending — an in-flight run can
// still flip an earlier failure, so running must not read as failing
// (issue #227). With nothing running, failure-class entries win; a cancelled
// latest run is not a failure (#8000): it settles the set as unknown even
// beside passing checks, and only a failure-free, cancellation-free set is
// passing. An all-skipped set — nothing ran, so nothing can be red — reads
// vacuously green, but an unknown-class row (completed without a conclusion)
// keeps the set unknown (issue #319).
// Re-running a failed workflow creates a new CheckRun while the superseded
// red run stays in statusCheckRollup.contexts (issue #230, BeamCraft#407:
// 42 contexts for 32 checks; the aggregate counted the superseded runs and
// stayed FAILURE over an all-green latest set), so raw nodes must be
// collapsed before classification.
func ciStateFromContextNodes(rawNodes []map[string]any) domain.CIState {
	pending, failing, passing, cancelled, skipped, unknown := false, false, false, false, false, false
	for _, n := range latestRunNodesByName(rawNodes) {
		switch checkStatusFromGraphQL(n) {
		case domain.PRCheckFailed:
			failing = true
		case domain.PRCheckCancelled:
			cancelled = true
		case domain.PRCheckQueued, domain.PRCheckInProgress:
			pending = true
		case domain.PRCheckPassed:
			passing = true
		case domain.PRCheckSkipped:
			skipped = true
		default:
			unknown = true
		}
	}
	switch {
	case pending:
		return domain.CIPending
	case failing:
		return domain.CIFailing
	case cancelled:
		return domain.CIUnknown
	case passing:
		return domain.CIPassing
	case skipped && !unknown:
		// Every latest run skipped and nothing decided anything: a check
		// that never ran cannot be red, so the set is vacuously green
		// (issue #319 — a repo whose only workflow is a claude responder
		// skips on PRs). A mixed-in unknown row keeps the verdict unknown.
		return domain.CIPassing
	default:
		return domain.CIUnknown
	}
}

// workflowRunIdentity is the workflow-run coordinate a CheckRun belongs to:
// the workflow's database ID plus the event that triggered the run. Only a
// complete coordinate can be matched to its reruns.
type workflowRunIdentity struct {
	workflowID int64
	event      string
}

// workflowRunOf extracts a CheckRun's workflow-run coordinate, run number, and
// run attempt. A StatusContext, or a CheckRun without complete run metadata
// (another app, or a token without Actions access), reports ok=false: it can't
// be safely matched to its reruns and must always be kept.
func workflowRunOf(n map[string]any) (workflowRunIdentity, float64, float64, bool) {
	if str(n["__typename"]) != "CheckRun" {
		return workflowRunIdentity{}, 0, 0, false
	}
	suite, _ := n["checkSuite"].(map[string]any)
	run, _ := suite["workflowRun"].(map[string]any)
	workflow, _ := run["workflow"].(map[string]any)
	id := int64(num(workflow["databaseId"]))
	runNumber, runAttempt := num(run["runNumber"]), num(run["runAttempt"])
	event := str(run["event"])
	if id <= 0 || runNumber <= 0 || runAttempt <= 0 || event == "" || checkNodeName(n) == "" {
		return workflowRunIdentity{}, 0, 0, false
	}
	return workflowRunIdentity{workflowID: id, event: event}, runNumber, runAttempt, true
}

// dropSupersededWorkflowRuns removes check runs that a newer run of the same
// workflow and event, or a newer attempt of the same job within that run,
// superseded on this commit (upstream #13718). statusCheckRollup keeps every
// workflow run on the SHA — one cancelled when the workflow re-ran, a failed
// attempt before a green rerun — and the aggregate counts them, so a job that
// exists only in a superseded run (a gate retired from the workflow, a
// path-filtered matrix that shrank) would otherwise survive the name-based
// collapse below and pin the verdict on failing or unknown while its
// replacement run decides. Runs without complete workflow metadata are always
// kept (see workflowRunOf): conservative on unknown.
func dropSupersededWorkflowRuns(rawNodes []map[string]any) []map[string]any {
	type attemptKey struct {
		id   workflowRunIdentity
		name string
	}
	newestRun := make(map[workflowRunIdentity]float64, len(rawNodes))
	for _, n := range rawNodes {
		id, run, _, ok := workflowRunOf(n)
		if !ok {
			continue
		}
		if cur, seen := newestRun[id]; !seen || run > cur {
			newestRun[id] = run
		}
	}
	newestAttempt := make(map[attemptKey]float64, len(rawNodes))
	for _, n := range rawNodes {
		id, run, attempt, ok := workflowRunOf(n)
		if !ok || run != newestRun[id] {
			continue
		}
		key := attemptKey{id: id, name: checkNodeName(n)}
		if cur, seen := newestAttempt[key]; !seen || attempt > cur {
			newestAttempt[key] = attempt
		}
	}
	out := make([]map[string]any, 0, len(rawNodes))
	for _, n := range rawNodes {
		id, run, attempt, ok := workflowRunOf(n)
		if ok && (run != newestRun[id] || attempt != newestAttempt[attemptKey{id: id, name: checkNodeName(n)}]) {
			continue
		}
		out = append(out, n)
	}
	return out
}

// latestRunNodesByName projects rollup context nodes onto the view GitHub's
// check UI renders: one entry per check name — the latest run. Runs superseded
// by workflow-run identity are dropped first (see
// dropSupersededWorkflowRuns); the remaining same-name collisions resolve by
// recency: the latest run is the freshest by startedAt (issue #397: rerun
// semantics follow run recency, and a run queued early can start late enough
// to invert the id order); runs with equal or missing startedAt fall back to
// the greater CheckRun databaseId (re-running creates a new run with a new
// id), and a full tie keeps the later list position (reruns follow their
// superseded runs in connection order). StatusContext rows are unique per
// name by construction and pass through.
// Template-placeholder rows (issue #230, BeamCraft#415) are dropped: GitHub's
// own UI never renders them. The result keeps first-seen order and shares
// the input node maps.
func latestRunNodesByName(rawNodes []map[string]any) []map[string]any {
	rawNodes = dropSupersededWorkflowRuns(rawNodes)
	latest := make(map[string]map[string]any, len(rawNodes))
	order := make([]string, 0, len(rawNodes))
	for _, n := range rawNodes {
		name := checkNodeName(n)
		if name == "" {
			continue
		}
		// The expression template only ever leaks into Actions CheckRun
		// names; a StatusContext context string is set verbatim by the API
		// caller and passes through untouched.
		if str(n["__typename"]) == "CheckRun" && templatePlaceholderName(name) {
			continue
		}
		prev, seen := latest[name]
		if !seen {
			latest[name] = n
			order = append(order, name)
			continue
		}
		if checkRunStartedMoreRecently(n, prev) {
			latest[name] = n
		}
	}
	out := make([]map[string]any, 0, len(order))
	for _, name := range order {
		out = append(out, latest[name])
	}
	return out
}

// checkRunStartedMoreRecently reports whether candidate a is the fresher run
// of one check name: a later startedAt wins; with equal startedAt the greater
// CheckRun databaseId decides; a full tie defers to the later list position
// (reruns follow their superseded runs in connection order). A missing
// startedAt — a queued rerun has none yet — skips the timestamp comparison
// and falls to the id: zero would lose to every real timestamp and let the
// superseded red stay latest, so the queued window would read failing
// instead of pending (issue #227 rule; #397 review).
func checkRunStartedMoreRecently(a, b map[string]any) bool {
	if ta, tb := parseGitHubTime(str(a["startedAt"])), parseGitHubTime(str(b["startedAt"])); !ta.IsZero() && !tb.IsZero() && !ta.Equal(tb) {
		return ta.After(tb)
	}
	if ida, idb := checkRunDatabaseID(a), checkRunDatabaseID(b); ida != idb {
		return ida > idb
	}
	return true
}

// checkNodeName extracts a check's display name from a rollup context node
// (CheckRun.name vs StatusContext.context). Consumers key checks by this
// name — including the pr_checks (pr_url, name, commit_hash) rows.
func checkNodeName(n map[string]any) string {
	if str(n["__typename"]) == "StatusContext" {
		return str(n["context"])
	}
	return str(n["name"])
}

// templatePlaceholderName reports CheckRun names that are not real check
// runs: GitHub matrix-workflow placeholders carry the raw expression
// template in the name ("quality (${{ matrix.os }})", "test (ubuntu-latest,
// shard ${{ matrix.shard }}/4)") when a run is cancelled before the matrix
// jobs materialize. The check UI never renders them (BeamCraft#415: 70
// rollup contexts, UI shows 26 success + 3 skipped — every non- `${{` name),
// so they must not key a check row or carry the verdict; a cancelled
// placeholder otherwise reads as a red latest run over an all-green real
// set. Known ceiling: a real matrix job whose substituted value itself
// embeds a literal "${{...}}" also matches — exotic (template-engine
// test repos); if such a job fails, GitHub reports mergeStateStatus
// UNSTABLE/BLOCKED, so the merge verdict stays conservative and only the
// CI label can diverge.
func templatePlaceholderName(name string) bool {
	return strings.Contains(name, "${{")
}

func checkRunDatabaseID(n map[string]any) int64 {
	if str(n["__typename"]) != "CheckRun" {
		return 0
	}
	return int64(num(n["databaseId"]))
}

// mergeStateStatusClean reports whether the PR payload's GraphQL
// mergeStateStatus is CLEAN — GitHub's own verdict that every required check
// is green and nothing blocks the merge.
func mergeStateStatusClean(pr map[string]any) bool {
	return strings.EqualFold(strings.TrimSpace(str(pr["mergeStateStatus"])), "CLEAN")
}

// pageInfoHasMore reports whether the rollup contexts have a next page
// the current request didn't fetch. We treat a missing pageInfo block
// as "no more" (older API shapes that don't expose pagination simply
// return everything in one page).
func pageInfoHasMore(contexts map[string]any) bool {
	pi, ok := contexts["pageInfo"].(map[string]any)
	if !ok {
		return false
	}
	return boolv(pi["hasNextPage"])
}

func mapRollupState(s string) domain.CIState {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "SUCCESS":
		return domain.CIPassing
	case "FAILURE", "ERROR":
		return domain.CIFailing
	case "PENDING", "EXPECTED":
		return domain.CIPending
	default:
		return domain.CIUnknown
	}
}

// reviewDecisionFromGraphQL normalizes the GraphQL reviewDecision enum
// onto the domain vocabulary. Re-implemented inline because the helper
// referenced in the task brief lived against types that no longer exist.
func reviewDecisionFromGraphQL(pr map[string]any) domain.ReviewDecision {
	switch strings.ToUpper(strings.TrimSpace(str(pr["reviewDecision"]))) {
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

// mergeabilityFromGraphQL composes the merge verdict from three signals:
// the REST mergeable/rebaseable booleans, the GraphQL mergeStateStatus,
// and the already-derived CIState + ReviewDecision. The rules follow the
// spec table in doc.go.
func mergeabilityFromGraphQL(pr map[string]any, rest restPull, ci domain.CIState, review domain.ReviewDecision) domain.Mergeability {
	// A merged PR has no mergeability; GitHub's cached mergeable fields stay
	// stale after the merge, so never map them to a conflict (or any verdict).
	if rest.Merged || boolv(pr["merged"]) {
		return domain.MergeUnknown
	}
	// REST's mergeable_state is the tiebreaker: GraphQL's
	// mergeStateStatus enum (DIRTY / BLOCKED / UNSTABLE / CLEAN /
	// UNKNOWN) is the primary; if it is empty we fall back to the
	// REST string (lowercase: "dirty" / "blocked" / "unstable" /
	// "clean" / "behind" / "unknown") uppercased so the same switch
	// covers both shapes. The REST API does NOT expose a
	// `merge_state_status` field — earlier revs of this code chased
	// that ghost; we use mergeable_state instead.
	state := strings.ToUpper(strings.TrimSpace(firstNonEmpty(str(pr["mergeStateStatus"]), rest.MergeableState)))
	rawMergeable := strings.ToUpper(strings.TrimSpace(str(pr["mergeable"])))

	switch state {
	case "DIRTY":
		return domain.MergeConflicting
	case "BLOCKED":
		return domain.MergeBlocked
	case "UNSTABLE":
		return domain.MergeUnstable
	}
	if rawMergeable == "CONFLICTING" {
		return domain.MergeConflicting
	}

	if rest.Draft || boolv(pr["isDraft"]) {
		return domain.MergeBlocked
	}
	if review == domain.ReviewChangesRequest || review == domain.ReviewRequired {
		return domain.MergeBlocked
	}
	if ci == domain.CIFailing {
		return domain.MergeBlocked
	}

	// REST's mergeable_state ("clean" / "blocked" / "behind" / "dirty" / "unstable"
	// / "draft" / "unknown") backs up the GraphQL view when GitHub hasn't
	// computed the rollup yet.
	switch strings.ToLower(strings.TrimSpace(rest.MergeableState)) {
	case "clean":
		if rawMergeable == "MERGEABLE" || (rest.Mergeable != nil && *rest.Mergeable) {
			return domain.MergeMergeable
		}
	case "dirty":
		return domain.MergeConflicting
	case "blocked":
		return domain.MergeBlocked
	case "unstable":
		return domain.MergeUnstable
	}

	if rawMergeable == "MERGEABLE" && state == "CLEAN" {
		return domain.MergeMergeable
	}
	return domain.MergeUnknown
}

// checksFromGraphQL projects each context node into a PRCheckObservation.
// StatusContext (commit-status) and CheckRun (Actions) are both flattened
// into the same slice because downstream consumers don't distinguish.
// Superseded runs are collapsed to the latest run per name first (see
// latestRunNodesByName), so the projected checks match GitHub's check UI.
func checksFromGraphQL(pr map[string]any, headSHA string) []ports.PRCheckObservation {
	roll := statusRollup(pr)
	contexts, _ := roll["contexts"].(map[string]any)
	rawNodes := latestRunNodesByName(nodes(contexts["nodes"]))
	if len(rawNodes) == 0 {
		return nil
	}
	out := make([]ports.PRCheckObservation, 0, len(rawNodes))
	for _, n := range rawNodes {
		typ := str(n["__typename"])
		var name, urlOut string
		switch typ {
		case "CheckRun":
			name = str(n["name"])
			urlOut = firstNonEmpty(str(n["detailsUrl"]), str(n["url"]))
		case "StatusContext":
			name = str(n["context"])
			urlOut = str(n["targetUrl"])
		default:
			continue
		}
		if name == "" {
			continue
		}
		out = append(out, ports.PRCheckObservation{
			Name:       name,
			CommitHash: headSHA,
			Status:     checkStatusFromGraphQL(n),
			URL:        urlOut,
		})
	}
	return out
}

// commentsFromGraphQL flattens unresolved review threads into one comment
// per node, dropping bot authors entirely (the spec keeps Resolved=false
// always since we filter resolved threads out client-side).
func commentsFromGraphQL(pr map[string]any) []ports.PRCommentObservation {
	threads, _ := pr["reviewThreads"].(map[string]any)
	rawNodes := nodes(threads["nodes"])
	if len(rawNodes) == 0 {
		return nil
	}
	var out []ports.PRCommentObservation
	for _, th := range rawNodes {
		if boolv(th["isResolved"]) {
			continue
		}
		comments, _ := th["comments"].(map[string]any)
		for _, cn := range nodes(comments["nodes"]) {
			author, _ := cn["author"].(map[string]any)
			parentReview, _ := cn["pullRequestReview"].(map[string]any)
			if isBotAuthor(author) {
				continue
			}
			out = append(out, ports.PRCommentObservation{
				ID:       str(cn["id"]),
				ThreadID: str(th["id"]),
				ReviewID: decimalID(parentReview["databaseId"]),
				Author:   str(author["login"]),
				File:     str(cn["path"]),
				Line:     int(num(cn["line"])),
				Body:     str(cn["body"]),
				URL:      str(cn["url"]),
				Resolved: false,
			})
		}
	}
	return out
}

// isBotAuthor uses ONLY GitHub's typed signal (__typename or User.Type
// === "Bot"). The strings.Contains(login, "bot") fallback from PR #28
// was deliberately dropped — aa-18 flagged it as a false-positive
// magnet (logins like "robothon", "lambot123" tripped it).
func isBotAuthor(author map[string]any) bool {
	if strings.EqualFold(str(author["__typename"]), "Bot") {
		return true
	}
	if strings.EqualFold(str(author["type"]), "Bot") {
		return true
	}
	return false
}

// jobIDForCheck looks up the Actions job ID for a check by name, so we
// can call /actions/jobs/{job_id}/logs. StatusContext rows have no job
// ID (they're commit statuses, not Actions runs); those return 0 and
// the log fetch is skipped for them. The lookup runs over the
// latest-run-per-name projection so a rerun's log is fetched from the
// current run, not a superseded one sharing the name.
func jobIDForCheck(pr map[string]any, name string) int64 {
	roll := statusRollup(pr)
	contexts, _ := roll["contexts"].(map[string]any)
	for _, n := range latestRunNodesByName(nodes(contexts["nodes"])) {
		if str(n["__typename"]) != "CheckRun" {
			continue
		}
		if str(n["name"]) != name {
			continue
		}
		return int64(num(n["databaseId"]))
	}
	return 0
}

// hasCommits reports whether the GraphQL pullRequest payload carries at
// least one commit node. Paired with statusRollup it distinguishes "the
// commit exists and has no status blob" (no checks) from "the payload is
// incomplete" (unknown).
func hasCommits(pr map[string]any) bool {
	commits, _ := pr["commits"].(map[string]any)
	return len(nodes(commits["nodes"])) > 0
}

// statusRollup extracts the commits[0].commit.statusCheckRollup blob
// from the GraphQL pullRequest payload. Nil when the PR has no commits
// or GitHub hasn't computed the rollup yet.
func statusRollup(pr map[string]any) map[string]any {
	commits, _ := pr["commits"].(map[string]any)
	for _, n := range nodes(commits["nodes"]) {
		commit, _ := n["commit"].(map[string]any)
		roll, _ := commit["statusCheckRollup"].(map[string]any)
		if roll != nil {
			return roll
		}
	}
	return nil
}

// checkStatusFromGraphQL maps the (status, conclusion) tuple of one node
// onto the domain enum. Failure-class conclusions always win — pending
// status with a final conclusion of "failure" is still a failed check.
func checkStatusFromGraphQL(n map[string]any) domain.PRCheckStatus {
	typ := str(n["__typename"])
	if typ == "StatusContext" {
		switch strings.ToUpper(strings.TrimSpace(str(n["state"]))) {
		case "SUCCESS":
			return domain.PRCheckPassed
		case "FAILURE", "ERROR":
			return domain.PRCheckFailed
		case "PENDING", "EXPECTED":
			return domain.PRCheckInProgress
		default:
			return domain.PRCheckUnknown
		}
	}
	conclusion := strings.ToUpper(strings.TrimSpace(str(n["conclusion"])))
	status := strings.ToUpper(strings.TrimSpace(str(n["status"])))
	switch conclusion {
	case "SUCCESS", "NEUTRAL":
		return domain.PRCheckPassed
	case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
		return domain.PRCheckFailed
	case "CANCELLED":
		return domain.PRCheckCancelled
	case "SKIPPED", "STALE":
		return domain.PRCheckSkipped
	}
	switch status {
	case "QUEUED", "PENDING", "REQUESTED", "WAITING":
		return domain.PRCheckQueued
	case "IN_PROGRESS":
		return domain.PRCheckInProgress
	case "COMPLETED":
		// Completed without a conclusion is unusual but reachable — treat
		// it as unknown so the caller does not over-trust an absent state.
		return domain.PRCheckUnknown
	}
	return domain.PRCheckUnknown
}

func isFailingCheckStatus(s domain.PRCheckStatus) bool {
	return s == domain.PRCheckFailed
}

// ---------------------------------------------------------------------------
// URL + path helpers
// ---------------------------------------------------------------------------

// parsePRURL accepts both the canonical github.com web URL and the API
// pulls URL. Returns owner, repo, number or an error wrapping ErrNotFound
// for shapes we don't recognise (so the caller surfaces them like any
// other "PR isn't on GitHub" outcome).
func parsePRURL(prURL string) (string, string, int, error) {
	if prURL == "" {
		return "", "", 0, fmt.Errorf("%w: empty PR url", ErrNotFound)
	}
	u, err := url.Parse(prURL)
	if err != nil {
		return "", "", 0, fmt.Errorf("%w: parse url: %w", ErrNotFound, err)
	}
	host := strings.ToLower(u.Host)
	// Accept github.com (web) and api.github.com (REST/GraphQL). GitHub
	// Enterprise hosts must end in .github.com or .ghe.io (GitHub's own
	// dedicated TLDs); anything else looks like a bad URL or a different
	// SCM and is rejected.
	switch {
	case host == "":
		// Allow path-only URLs (parsePRURL is also exercised via API
		// paths without a host in some tests).
	case host == "github.com", host == "www.github.com", host == "api.github.com":
		// canonical
	case strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.io"):
		// enterprise
	default:
		return "", "", 0, fmt.Errorf("%w: host %q is not a github host", ErrNotFound, host)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	// Web form: /owner/repo/pull/123
	if len(parts) >= 4 && (parts[2] == "pull" || parts[2] == "pulls") {
		owner, repo := parts[0], parts[1]
		n, err := strconv.Atoi(parts[3])
		if err != nil || n <= 0 {
			return "", "", 0, fmt.Errorf("%w: bad PR number %q", ErrNotFound, parts[3])
		}
		return owner, repo, n, nil
	}
	// API form: /repos/owner/repo/pulls/123
	if len(parts) >= 5 && parts[0] == "repos" && parts[3] == "pulls" {
		owner, repo := parts[1], parts[2]
		n, err := strconv.Atoi(parts[4])
		if err != nil || n <= 0 {
			return "", "", 0, fmt.Errorf("%w: bad PR number %q", ErrNotFound, parts[4])
		}
		return owner, repo, n, nil
	}
	return "", "", 0, fmt.Errorf("%w: not a github PR url: %s", ErrNotFound, prURL)
}

func repoPath(owner, repo string, elems ...string) string {
	all := append([]string{"repos", owner, repo}, elems...)
	for i := range all {
		all[i] = url.PathEscape(all[i])
	}
	return "/" + path.Join(all...)
}

// ---------------------------------------------------------------------------
// Small JSON-ish accessors
// ---------------------------------------------------------------------------

func nodes(v any) []map[string]any {
	a, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(a))
	for _, item := range a {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func boolv(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

func num(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	default:
		return 0
	}
}

func decimalID(v any) string {
	switch value := v.(type) {
	case json.Number:
		return value.String()
	case float64:
		if value > 0 {
			return strconv.FormatInt(int64(value), 10)
		}
	case int:
		if value > 0 {
			return strconv.Itoa(value)
		}
	case int64:
		if value > 0 {
			return strconv.FormatInt(value, 10)
		}
	case string:
		return strings.TrimSpace(value)
	}
	return ""
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func tailLines(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n")
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// scrubError keeps the error message single-line so the LogTail field
// stays a tidy one-liner instead of leaking multi-line API payloads
// into the PR row.
func scrubError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = strings.ReplaceAll(msg, "\n", " ")
	msg = strings.ReplaceAll(msg, "\r", " ")
	return strings.TrimSpace(msg)
}
