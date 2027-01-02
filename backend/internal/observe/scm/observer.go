// Package scm implements the provider-neutral SCM polling observer. It owns the
// polling loop, ETag/cache checks, semantic diffing, DB persistence, and
// lifecycle notification; provider adapters only normalize provider-specific
// APIs into ports.SCMObservation values.
package scm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const (
	// DefaultTickInterval is the SCM observer's PR/CI polling cadence.
	DefaultTickInterval = 30 * time.Second
	// DefaultReviewInterval is the minimum interval between review-thread polls
	// for a PR whose review state warrants thread refresh.
	DefaultReviewInterval = 2 * time.Minute
	// DefaultUnresolvedThreadRecheckInterval bounds re-reads on an open PR
	// with a stored unresolved thread. Resolving a thread need not move the
	// PR's updated_at or its review decision.
	DefaultUnresolvedThreadRecheckInterval = 5 * time.Minute
	// DefaultCacheMax bounds each in-memory ETag/review cache map.
	DefaultCacheMax = 512
	// DefaultPRMaxAge bounds how long a locally-open tracked PR may go without a
	// forced re-fetch. It is a bounded-staleness backstop, not a distrust of the
	// ETag: the refresh signals the observer consults (the repo PR-list guard and
	// the per-commit checks guard) do not track a PR's own state, so a merged or
	// closed PR whose head SHA is unchanged can otherwise read stale. This caps
	// how long that inference can persist.
	DefaultPRMaxAge = 5 * time.Minute
	// BatchSize is the maximum number of PRs in one provider batch fetch.
	BatchSize = 25
	// DefaultLifecycleTimeout bounds a poll's open-PR lifecycle reactions.
	// Reactions write into agent panes and chat hosts. Poll runs each session's
	// reactions on its own goroutine and gives them all this one budget, so
	// wedged sessions cost a poll one budget however many there are. A
	// timed-out reaction takes the ordinary lifecycle-failure path: its hashes
	// stay unacknowledged and the next poll retries it. It only cuts work that
	// honors cancellation; a wake or a teardown runs on its own budget. Merged
	// and closed PRs are exempt.
	DefaultLifecycleTimeout = 30 * time.Second
	// DefaultGuardTimeout bounds one CommitChecksGuard provider call. The
	// check-runs guard is a refresh-eligibility optimization, not the source
	// of readiness facts — the PR detail fetch is — so a hung guard response
	// must not consume the HTTP client's full 30s timeout per tracked PR and
	// stretch the sequential poll loop past its tick.
	DefaultGuardTimeout = 10 * time.Second
	// readinessBackoffBase is the first retry delay after a readiness-pipeline
	// failure. Each consecutive failure doubles it, capped at
	// readinessBackoffMax, so a dead provider endpoint is retried on an
	// exponential schedule (10s, 20s, 40s, 80s, 120s, …) instead of every 30s
	// tick while recovery within seconds-to-minutes stays possible.
	readinessBackoffBase = 10 * time.Second
	readinessBackoffMax  = 2 * time.Minute
	// readinessFailureReportThreshold is the attempt count from which a PR's
	// readiness failures are surfaced to the UI. A single failed try is
	// transient noise that usually self-heals on the next poll; from the
	// second consecutive failure the card shows an explicit error state.
	readinessFailureReportThreshold = 2
)

// identityKey builds the cache key for a per-provider, per-host identity.
// GitHub repos carry Host="github.com" but GitHub identity is not
// host-scoped, so all GitHub hosts collapse to the same key. GitLab repos
// on self-managed hosts get a distinct key from gitlab.com.
func identityKey(provider, host string) string {
	if provider == "github" {
		return provider // GitHub identity is not host-scoped
	}
	return provider + "|" + host
}

// Provider is the normalized SCM provider contract used by the observer.
type Provider interface {
	ParseRepository(remote string) (ports.SCMRepo, bool)
	RepoPRListGuard(ctx context.Context, repo ports.SCMRepo, etag string) (ports.SCMGuardResult, error)
	ListPRsByRepo(ctx context.Context, repo ports.SCMRepo, updatedAfter time.Time) ([]ports.SCMPRObservation, error)
	CommitChecksGuard(ctx context.Context, repo ports.SCMRepo, headSHA, etag string) (ports.SCMGuardResult, error)
	// FetchPullRequests returns observations positionally aligned with refs:
	// result[i] answers refs[i], with a Fetched=false placeholder (optionally
	// carrying a per-observation Error) when refs[i] could not be fetched.
	// The observer relies on this alignment to attribute each observation to
	// the subject it was requested for — repo renames make any content-based
	// re-derivation (repo name, URL) ambiguous.
	FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error)
	FetchFailedCheckLogTail(ctx context.Context, repo ports.SCMRepo, check ports.SCMCheckObservation) (string, error)
	FetchReviewThreads(ctx context.Context, ref ports.SCMPRRef) (ports.SCMReviewObservation, error)
}

// ReviewThreadsBatcher is the optional provider capability of fetching review
// facts for several PRs in one round trip. Providers without it keep the
// per-ref FetchReviewThreads path. Results are positionally aligned with
// refs; a failed ref carries its error in SCMReviewObservation.Error, so a
// batch never fails wholesale on one bad ref.
type ReviewThreadsBatcher interface {
	FetchReviewThreadsBatch(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMReviewObservation, error)
}

// Store is the persistence contract the observer needs for discovery, local
// hash reads, and transactional SCM writes.
type Store interface {
	ListAllSessions(ctx context.Context) ([]domain.SessionRecord, error)
	GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error)
	UpsertProject(ctx context.Context, row domain.ProjectRecord) error
	ListWorkspaceRepos(ctx context.Context, projectID string) ([]domain.WorkspaceRepoRecord, error)
	ListPRsBySession(ctx context.Context, sessionID domain.SessionID) ([]domain.PullRequest, error)
	ListChecks(ctx context.Context, prURL string) ([]domain.PullRequestCheck, error)
	ListPRReviewThreads(ctx context.Context, prURL string) ([]domain.PullRequestReviewThread, error)
	TouchPRSeen(ctx context.Context, prURL string, at time.Time) error
	WriteSCMObservation(ctx context.Context, pr domain.PullRequest, checks []domain.PullRequestCheck, reviews []domain.PullRequestReview, threads []domain.PullRequestReviewThread, comments []domain.PullRequestComment, reviewMode ports.ReviewWriteMode) error
	RecordRepositoryRename(ctx context.Context, r domain.RepositoryRename) error
}

// Lifecycle is the provider-neutral lifecycle notification sink.
type Lifecycle interface {
	ApplySCMObservation(ctx context.Context, sessionID domain.SessionID, obs ports.SCMObservation) error
}

type credentialChecker interface {
	SCMCredentialsAvailable(ctx context.Context) (bool, error)
}

// rateLimitedError is the optional capability of a provider error that carries
// structured retry hints (Retry-After / RateLimit-Reset). The gitlab and
// github adapters' RateLimitError types both satisfy this via errors.As; a
// bare sentinel without structured hints falls through to the bounded default.
type rateLimitedError interface {
	GetRetryAfter() time.Duration
	GetResetAt() time.Time
}

// rateLimitCooldown extracts the cooldown duration from a provider rate-limit
// error. It prefers the provider's Retry-After, falls back to ResetAt, and
// finally to a bounded default with jitter so the observer does not hammer
// the API every 30s while rate-limited. Returns ok=false
// when err is not a rate-limit error.
func rateLimitCooldown(now time.Time, err error) (time.Duration, bool) {
	var rl rateLimitedError
	if !errors.As(err, &rl) {
		return 0, false
	}
	if ra := rl.GetRetryAfter(); ra > 0 {
		return boundedCooldown(ra), true
	}
	if reset := rl.GetResetAt(); !reset.IsZero() && reset.After(now) {
		return boundedCooldown(reset.Sub(now)), true
	}
	return defaultRateLimitCooldown(now), true
}

// boundedCooldown clamps the provider-suggested cooldown to a sane window so a
// misbehaving server cannot force the observer to sleep for hours.
const (
	minRateLimitCooldown = 30 * time.Second
	maxRateLimitCooldown = 10 * time.Minute
	// incrementalDiscoveryOverlap is subtracted from the last sync cursor so
	// MRs updated near the cursor boundary are not missed due to clock skew
	// or updated_at granularity
	incrementalDiscoveryOverlap = 5 * time.Minute
)

func boundedCooldown(d time.Duration) time.Duration {
	if d < minRateLimitCooldown {
		d = minRateLimitCooldown
	}
	if d > maxRateLimitCooldown {
		d = maxRateLimitCooldown
	}
	return d
}

func defaultRateLimitCooldown(now time.Time) time.Duration {
	// 60s ± 15s jitter, deterministic per clock tick so tests using a fixed
	// clock are reproducible.
	base := 60 * time.Second
	jitter := time.Duration(now.UnixNano()%int64(15*time.Second)) - 7*time.Second
	return boundedCooldown(base + jitter)
}

// Config holds optional observer knobs. Zero values use production defaults.
type Config struct {
	// Tick is the fast PR/CI polling interval. Zero uses DefaultTickInterval.
	Tick time.Duration
	// ReviewInterval is the slower review-thread refresh interval.
	ReviewInterval time.Duration
	// Clock supplies timestamps for observations and tests. Nil uses time.Now.
	Clock func() time.Time
	// Logger receives operational diagnostics for provider/store/lifecycle failures.
	Logger *slog.Logger
	// CacheMax bounds each in-memory ETag/review cache. Zero uses DefaultCacheMax.
	CacheMax int
	// ScopedIdentityResolver resolves the active human account per provider and
	// host. Without a matching identity, new automatic attachments are disabled;
	// existing attachments continue to refresh and explicit claims still work.
	ScopedIdentityResolver ports.ScopedIdentityResolver
	// GuardTimeout bounds one CommitChecksGuard provider call. Zero uses
	// DefaultGuardTimeout. The poll loop runs guards sequentially, so one
	// hung check-runs response would otherwise consume the HTTP client's
	// full timeout for every tracked PR in the same poll.
	GuardTimeout time.Duration
	// PRCommitted is a bounded, nonblocking notification after a changed
	// authoritative PR observation and its freshness cursor are committed.
	// The consumer still re-reads all facts. No callback when config is nil.
	PRCommitted func(domain.SessionID, string)
}

// ObserverCache stores provider ETags and review polling timestamps in memory.
// It is intentionally non-persistent for v1; cold restarts simply revalidate.
type ObserverCache struct {
	// RepoPRListETag maps repository keys to the last open-PR-list ETag.
	RepoPRListETag map[string]string
	// CommitChecksETag maps repo+commit keys to the last check-runs ETag.
	CommitChecksETag map[string]string
	// LastReviewPollAt maps PR keys to the last review-thread fetch timestamp.
	LastReviewPollAt map[string]time.Time
	// ReviewRefreshFailed marks PRs whose review-thread refresh failed; the
	// next poll retries regardless of the normal review cadence/status rules.
	ReviewRefreshFailed map[string]bool
	// LastPRFetchAt maps PR keys to the last time the PR was successfully fetched from the provider.
	LastPRFetchAt map[string]time.Time
	// lastPRFetchOrder tracks FIFO eviction order for LastPRFetchAt.
	lastPRFetchOrder []string
	// LastSyncCursor maps repository keys to the last successful incremental
	// PR-list sync timestamp. ListPRsByRepo is called with updated_after =
	// cursor - overlap; the cursor advances only after successful persistence
	//
	LastSyncCursor map[string]time.Time
	// repoOrder tracks FIFO eviction order for RepoPRListETag.
	repoOrder []string
	// commitOrder tracks FIFO eviction order for CommitChecksETag.
	commitOrder []string
	// lastReviewPollOrder tracks FIFO eviction order for LastReviewPollAt.
	lastReviewPollOrder []string
	// reviewFailedOrder tracks FIFO eviction order for ReviewRefreshFailed.
	reviewFailedOrder []string
	// max is the maximum number of entries each cache map retains.
	max int
}

func newCache(maxEntries int) ObserverCache {
	if maxEntries <= 0 {
		maxEntries = DefaultCacheMax
	}
	return ObserverCache{
		RepoPRListETag:      map[string]string{},
		CommitChecksETag:    map[string]string{},
		LastReviewPollAt:    map[string]time.Time{},
		ReviewRefreshFailed: map[string]bool{},
		LastPRFetchAt:       map[string]time.Time{},
		LastSyncCursor:      map[string]time.Time{},
		max:                 maxEntries,
	}
}

// Observer coordinates provider polling, semantic diffing, persistence, and
// lifecycle notifications for SCM observations.
type Observer struct {
	// provider is the SCM adapter used for all provider/network operations.
	provider Provider
	// store supplies sessions/projects/local PR state and receives transactional writes.
	store Store
	// lifecycle is notified after successful persistence of meaningful changes.
	lifecycle Lifecycle
	// tick is the active PR/CI polling cadence.
	tick time.Duration
	// reviewInterval is the minimum duration between review-thread fetches per PR.
	reviewInterval time.Duration
	// clock supplies observation timestamps.
	clock func() time.Time
	// logger receives non-fatal operational failures.
	logger *slog.Logger
	// credentialsChecked records whether an optional provider credential gate ran.
	credentialsChecked bool
	// disabled is set while the credential gate reports unavailable credentials.
	disabled bool
	// scopedIdentityResolver resolves the authenticated identity per provider key.
	scopedIdentityResolver ports.ScopedIdentityResolver
	// rateLimitUntil records, per provider key, the time until which that
	// provider's calls should be skipped. Set when a provider returns a
	// rate-limit error so the observer applies a cooldown instead of polling
	// every 30s
	rateLimitUntil map[string]time.Time
	// Cache holds bounded in-memory provider ETags and review poll timestamps.
	Cache ObserverCache
	// renames holds the repository renames already recorded, keyed
	// host/old name. One entry per renamed scan repository.
	renames map[string]repoRename
	// forcedReviews holds PR URLs whose metadata and review threads the next
	// poll fetches regardless of guards and review cadence. Each request is
	// consumed by exactly one poll, whatever its outcome.
	forcedReviews map[string]bool
	// forcedSessions holds sessions whose open PRs the next poll fetches
	// regardless of guards. Guarded by forceMu.
	forcedSessions map[domain.SessionID]bool
	// sessionRefreshArmed is true while a debounce timer is pending. Guarded by
	// forceMu.
	sessionRefreshArmed bool
	// sessionRefreshDebounce coalesces a burst of session refresh requests.
	sessionRefreshDebounce time.Duration
	// forceMu guards the forced-refresh request state (forcedReviews and the
	// forcedSessions debounce) against the poll loop and HTTP handlers.
	forceMu sync.Mutex
	// trigger wakes the poll loop for a forced refresh.
	trigger chan struct{}
	// lifecycleTimeout bounds a poll's open-PR lifecycle notifications.
	lifecycleTimeout time.Duration
	// guardTimeout bounds one CommitChecksGuard provider call.
	guardTimeout time.Duration
	prCommitted  func(domain.SessionID, string)
	// readinessMu guards readinessFailures and readinessCheckingSince. The
	// poll goroutine writes; HTTP handlers read via ReadinessFailures.
	readinessMu sync.Mutex
	// readinessFailures tracks consecutive readiness-pipeline failures per PR
	// URL (commit check-runs guard and PR detail fetch), with an exponential
	// retry backoff. Cleared on the first successful refresh.
	readinessFailures map[string]*readinessFailure
	// readinessCheckingSince records, per PR URL, when an observation last
	// left the PR not-ready-to-merge. When the PR reaches ready-to-merge the
	// elapsed time is logged so "Checking merge readiness" durations become
	// measurable; entries are otherwise unobservable internal state.
	readinessCheckingSince map[string]time.Time
}

// New constructs an Observer with default cadence/cache settings for zero
// values in cfg.
func New(provider Provider, store Store, lifecycle Lifecycle, cfg Config) *Observer {
	o := &Observer{provider: provider, store: store, lifecycle: lifecycle, tick: cfg.Tick, reviewInterval: cfg.ReviewInterval, clock: cfg.Clock, logger: cfg.Logger, scopedIdentityResolver: cfg.ScopedIdentityResolver, Cache: newCache(cfg.CacheMax), rateLimitUntil: map[string]time.Time{}, lifecycleTimeout: DefaultLifecycleTimeout, forcedReviews: map[string]bool{}, forcedSessions: map[domain.SessionID]bool{}, sessionRefreshDebounce: 500 * time.Millisecond, trigger: make(chan struct{}, 1), readinessFailures: map[string]*readinessFailure{}, readinessCheckingSince: map[string]time.Time{}}
	if o.tick <= 0 {
		o.tick = DefaultTickInterval
	}
	o.guardTimeout = cfg.GuardTimeout
	o.prCommitted = cfg.PRCommitted
	if o.guardTimeout <= 0 {
		o.guardTimeout = DefaultGuardTimeout
	}
	if o.reviewInterval <= 0 {
		o.reviewInterval = DefaultReviewInterval
	}
	if o.clock == nil {
		o.clock = time.Now
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	return o
}

// Start launches the observer loop. The first Poll runs immediately inside the
// goroutine so daemon startup is not blocked; subsequent polls run on the tick.
//
// The first invocation of poll inside the supervisor also runs checkCredentials
// up front. That way the "scm observer disabled: provider credentials
// unavailable" warning is emitted on a fresh daemon even if discoverSubjects
// has no subjects yet (which would otherwise short-circuit Poll before
// checkCredentials). The wrapper runs once per process; a failed credential
// verdict is retried by Poll when subjects become available, while a successful
// verdict is cached.
func (o *Observer) Start(ctx context.Context) <-chan struct{} {
	var credentialGate sync.Once
	poll := func(ctx context.Context) error {
		credentialGate.Do(func() {
			if _, err := o.checkCredentials(ctx); err != nil && !errors.Is(err, context.Canceled) {
				o.logger.Error("scm observer: initial credential check failed", "err", err)
			}
		})
		return o.Poll(ctx)
	}
	return observe.StartTriggeredPollLoop(ctx, o.tick, o.trigger, poll, o.logger, "scm observer")
}

// RequestPoll wakes the poll loop for an immediate observation cycle. A worker
// push is such a moment: the pushed PR head reaches the durable facts on this
// poll instead of the next tick. Non-blocking; a trigger arriving mid-poll runs
// one more poll right after it, and the tick cadence stays the fallback.
func (o *Observer) RequestPoll() {
	select {
	case o.trigger <- struct{}{}:
	default:
	}
}

type subject struct {
	session domain.SessionRecord
	repo    ports.SCMRepo
	branch  string
	known   domain.PullRequest
	hasPR   bool
}

// Head names are scoped to repo's provider and host. Each base has a separate
// set because overlapping workspace checkouts can have different push targets.
type sessionRepo struct {
	session   domain.SessionRecord
	repo      ports.SCMRepo
	headNames map[string]struct{}
	branch    string
	workspace bool
}

type repoGuardState struct {
	result  ports.SCMGuardResult
	hadETag bool
	err     error
}

type pendingCacheString struct {
	key   string
	value string
}

type refreshSelection struct {
	// refs and refKeys are parallel: refKeys[i] is the subject key
	// refs[i] was issued for.
	refs          []ports.SCMPRRef
	refKeys       []string
	subjectsByPR  map[string]*subject
	commitETags   map[string]pendingCacheString
	candidateKeys map[string]bool
}

type persistenceOptions struct {
	ciFetched                   bool
	reviewFetched               bool
	preserveLocalMetadataHash   bool
	preserveLocalCIHash         bool
	preserveLocalReviewHash     bool
	preserveLocalReviewDecision bool
}

// RequestSessionRefresh asks the poll loop to re-fetch sessionID's open PRs
// after a short debounce, for a local signal that they probably just changed
// on the provider (the agent ran `gh pr merge`). It does not wait; the regular
// cadence remains the fallback.
func (o *Observer) RequestSessionRefresh(sessionID domain.SessionID) {
	if sessionID == "" {
		return
	}
	o.forceMu.Lock()
	defer o.forceMu.Unlock()
	o.forcedSessions[sessionID] = true
	if o.sessionRefreshArmed {
		return
	}
	o.sessionRefreshArmed = true
	time.AfterFunc(o.sessionRefreshDebounce, func() {
		o.forceMu.Lock()
		o.sessionRefreshArmed = false
		o.forceMu.Unlock()
		select {
		case o.trigger <- struct{}{}:
		default:
		}
	})
}

// takeForcedSessions returns and clears the pending forced sessions.
func (o *Observer) takeForcedSessions() map[domain.SessionID]bool {
	o.forceMu.Lock()
	defer o.forceMu.Unlock()
	forced := o.forcedSessions
	o.forcedSessions = map[domain.SessionID]bool{}
	return forced
}

// Poll runs one synchronous SCM observation cycle.
func (o *Observer) Poll(ctx context.Context) (pollErr error) {
	pollStarted := time.Now()
	o.logger.Debug("scm observer: poll started", "started_at", pollStarted.UTC())
	defer func() {
		completedAt := time.Now()
		duration := completedAt.Sub(pollStarted)
		attrs := []any{
			"stage", "poll",
			"started_at", pollStarted.UTC(),
			"completed_at", completedAt.UTC(),
			"duration_ms", duration.Milliseconds(),
		}
		if pollErr != nil {
			attrs = append(attrs, "err", pollErr)
		}
		if duration >= o.tick {
			o.logger.Warn("scm observer: slow poll completed", attrs...)
			return
		}
		o.logger.Debug("scm observer: poll completed", attrs...)
	}()
	now := o.clock().UTC()
	forcedSessions := o.takeForcedSessions()
	if err := ctx.Err(); err != nil {
		return err
	}
	subjects, sessionRepos, err := o.discoverSubjects(ctx)
	if err != nil {
		return err
	}
	sessionRepos = o.skipRenamedRepos(sessionRepos, now)
	if len(sessionRepos) == 0 && len(subjects) == 0 {
		return nil
	}
	proceed, err := o.checkCredentials(ctx)
	if err != nil {
		return err
	}
	if !proceed || o.disabled {
		return nil
	}

	repoGuards := o.guardRepos(ctx, sessionRepos)
	repoRefreshOK := pendingRepoRefreshes(repoGuards)
	// repoListFailed records repos whose PR listing (ListPRsByRepo) failed
	// during this poll. markRepoRefreshOK checks this set and refuses to
	// flip a repo back to OK when the listing itself failed — without this,
	// a successful PR write for a different PR in the same repo would clear
	// the listing failure and advance the ETag/cursor, making the failed
	// listing unrecoverable on the next poll.
	repoListFailed := map[string]bool{}
	markRepoRefreshFailed := func(repo ports.SCMRepo) {
		key := prKey(repo, 0)
		if _, ok := repoRefreshOK[key]; ok {
			repoRefreshOK[key] = false
		}
	}
	// markRepoListFailed marks incomplete discovery (a failed listing or missing
	// human identity). It sets repoListFailed so
	// markRepoRefreshOK cannot clear it within the same poll, and also
	// marks the repo refresh-incomplete via markRepoRefreshFailed.
	markRepoListFailed := func(repo ports.SCMRepo) {
		repoListFailed[prKey(repo, 0)] = true
		markRepoRefreshFailed(repo)
	}
	// markRepoRefreshOK un-marks a repo as refresh-incomplete. It is used by
	// the terminal-reconciliation path: a reconciled PR that turns out to be
	// a terminal transition (merged/closed) is persisted normally, and the
	// repo ETag/cursor may advance. A "still open" no-op result does NOT
	// call this, so the ETag/cursor stay pinned (cross-cutting durable-state
	// preservation rule).
	//
	// Monotonicity guard: if the repo's listing failed this poll
	// (repoListFailed), do NOT flip it back to OK. A successful PR write for
	// a different PR must not clear a listing-level failure.
	markRepoRefreshOK := func(repo ports.SCMRepo) {
		key := prKey(repo, 0)
		if repoListFailed[key] {
			return
		}
		if g, ok := repoGuards[key]; ok && g.err == nil && g.result.ETag != "" {
			repoRefreshOK[key] = true
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listedPRs, listedRepos := o.discoverNewPRs(ctx, sessionRepos, subjects, repoGuards, now, markRepoListFailed)
	if err := ctx.Err(); err != nil {
		return err
	}
	selection := o.selectRefreshCandidates(ctx, subjects, repoGuards, listedPRs, forcedSessions, markRepoRefreshFailed, now)
	// Item 2 — terminal-state reconciliation for GitHub: tracked open PRs
	// not in the current state=open listing may have transitioned to
	// merged/closed. Run a reconciliation pass that issues a full detail
	// fetch per reconciled PR so terminal transitions are not permanently
	// missed. The pass runs only when the repo-list guard is not a 304,
	// and only for GitHub (asymmetry — see reconcileTerminalGitHubPRs).
	// Terminal observations are routed through the normal persistence path;
	// "still open" results are no-op persists that mark the repo
	// refresh-incomplete so the ETag/cursor do not advance.
	reconciledObs := o.reconcileTerminalGitHubPRs(ctx, subjects, repoGuards, listedPRs, &selection, now, markRepoRefreshFailed)
	observations := map[string]ports.SCMObservation{}
	for key, obs := range reconciledObs {
		observations[key] = obs
	}
	prRefreshOK := map[string]bool{}
	for key := range selection.candidateKeys {
		prRefreshOK[key] = false
	}
	for start := 0; start < len(selection.refs); start += BatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+BatchSize, len(selection.refs))
		// Filter out cooled-down providers so a rate-limited GitLab does not
		// suppress healthy GitHub refs in the same chunk. activeKeys stays
		// positionally aligned with active: FetchPullRequests answers
		// result[i] for active[i], so activeKeys[i] is the subject key each
		// observation is attributed to — no content-based matching, which a
		// repo rename would make ambiguous.
		active := make([]ports.SCMPRRef, 0, end-start)
		activeKeys := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			ref := selection.refs[i]
			if o.inRateLimitCooldown(now, ref.Repo.Provider) {
				// Item 3 — cooldown-skip marks refresh-incomplete: when a ref
				// is skipped under cooldown, its repository is marked as
				// refresh-incomplete so the repo ETag and LastSyncCursor do
				// not advance without an observation being fetched. Without
				// this, a subsequent 304 can make the skipped update
				// unrecoverable (cross-cutting durable-state preservation
				// rule, review finding #1).
				markRepoRefreshFailed(ref.Repo)
				continue
			}
			if o.readinessBackoffActive(ref.URL, now) {
				// Readiness backoff gates the fetch too: a PR whose pipeline
				// keeps failing retries on the recorded schedule instead of
				// hammering the provider every tick. The skip pins the repo
				// refresh state for the same durable-state reason as the
				// cooldown skip above.
				markRepoRefreshFailed(ref.Repo)
				continue
			}
			active = append(active, ref)
			activeKeys = append(activeKeys, selection.refKeys[i])
		}
		if len(active) == 0 {
			continue
		}
		started := time.Now()
		batch, err := o.provider.FetchPullRequests(ctx, active)
		o.logProviderRequest("fetch_pull_requests", repoNames(active), started, err)
		if err != nil {
			// If the failure is a rate-limit error, apply a per-provider
			// cooldown so subsequent polls back off instead of hammering
			// every 30s
			if cooldown, ok := rateLimitCooldown(now, err); ok {
				for _, ref := range active {
					o.setRateLimitCooldown(now, ref.Repo.Provider, cooldown)
				}
				o.logger.Warn("scm observer: provider rate-limited; entering cooldown", "cooldown", cooldown, "err", err)
				for _, ref := range active {
					markRepoRefreshFailed(ref.Repo)
				}
				continue
			}
			o.logger.Error("scm observer: GraphQL PR batch failed", "err", err)
			for _, ref := range active {
				o.recordReadinessFailure(ref.URL, now, err)
				markRepoRefreshFailed(ref.Repo)
			}
			continue
		}
		for i, ref := range active {
			// Reject Fetched=false observations (missing PR, or a transient
			// failure attached by the multi dispatcher as per-observation
			// Error metadata) so they do not overwrite durable facts, and
			// mark the ref's repo refresh-incomplete either way:
			//   - rate-limit error → per-provider cooldown;
			//   - other/no error → the repo ETag/cursor simply must not
			//     advance without an observation (review finding #1).
			if i >= len(batch) || !batch[i].Fetched {
				if i < len(batch) && batch[i].Error != nil {
					fetchErr := batch[i].Error
					providerKey := firstNonEmpty(batch[i].Provider, ref.Repo.Provider)
					if errors.Is(fetchErr, ports.ErrSCMNotFound) {
						// A permanent miss (deleted repo, revoked access, dead
						// redirect), re-observed every tick — Debug, not Warn,
						// so a broken tracked PR does not flood the log. It is
						// an access problem, not a retryable pipeline failure,
						// so it stays out of the readiness-failure tracker.
						o.logger.Debug("scm observer: tracked PR not found at provider; marking refresh-incomplete", "provider", providerKey, "pr", ref.URL, "err", fetchErr)
					} else {
						if cooldown, ok := rateLimitCooldown(now, fetchErr); ok {
							o.setRateLimitCooldown(now, providerKey, cooldown)
							o.logger.Warn("scm observer: provider rate-limited (per-observation); entering cooldown", "provider", providerKey, "cooldown", cooldown, "err", fetchErr)
						} else {
							o.logger.Warn("scm observer: provider fetch failed (per-observation); marking refresh-incomplete", "provider", providerKey, "err", fetchErr)
						}
						o.recordReadinessFailure(ref.URL, now, fetchErr)
					}
				} else {
					// A candidate ref came back with no observation and no
					// error: the provider could not resolve it this poll, so
					// its readiness facts stay unobserved. Record that as a
					// pipeline failure so the card does not read as healthy.
					o.recordReadinessFailure(ref.URL, now, fmt.Errorf("provider returned no observation for %s", ref.URL))
				}
				markRepoRefreshFailed(ref.Repo)
				continue
			}
			obs := batch[i]
			obs.ObservedAt = now
			observations[activeKeys[i]] = obs
		}
	}

	for key, subj := range selection.subjectsByPR {
		if err := ctx.Err(); err != nil {
			return err
		}
		obs, ok := observations[key]
		if !ok {
			continue
		}
		local := subj.known
		if staleSameHeadSnapshot(local, obs) {
			o.recordReadinessFailure(local.URL, now, errStaleSameHeadSnapshot)
			markRepoRefreshFailed(subj.repo)
			// Keep the candidate pending. Exclude it from review-only refresh
			// too, or that fallback could mark the cached PR fresh.
			delete(observations, key)
			delete(subjects, key)
			continue
		}
		o.enrichFailureLogs(ctx, &obs, local)
		observations[key] = obs
	}

	reviewModes := map[string]ports.ReviewWriteMode{}
	localOnlyObservations := map[string]bool{}
	reviewStale := map[string]bool{}
	o.refreshReviews(ctx, subjects, observations, selection.subjectsByPR, reviewModes, localOnlyObservations, reviewStale, now)
	if err := ctx.Err(); err != nil {
		return err
	}

	keys := dispatchOrder(observations, selection.subjectsByPR)
	keyIndex := make(map[string]int, len(keys))
	for i, key := range keys {
		keyIndex[key] = i
	}
	// appliedFacts is what the post-dispatch loop needs from a finished apply.
	// facts is indexed by dispatch slot and each slot is written by one
	// goroutine only, so the shared readiness maps stay on the poll goroutine.
	type appliedFacts struct {
		prURL   string
		merged  bool
		closed  bool
		passing bool
	}
	facts := make([]appliedFacts, len(keys))

	apply := func(lifecycleCtx context.Context, key string, subj *subject) dispatchOutcome {
		obs := observations[key]
		// Nil out transient per-observation failure metadata before persistence.
		// obs.Error is routing-only metadata (review Item 7): it carries a
		// provider failure for cooldown/refresh-incomplete routing above, and
		// must never reach the storage layer or lifecycle so durable state is
		// not corrupted by transient failures (cross-cutting rule, finding 1).
		obs.Error = nil
		local := subj.known
		reviewMode := reviewModes[key]
		opts := persistenceOptions{
			ciFetched:                   !localOnlyObservations[key] && !obs.CI.Partial,
			reviewFetched:               reviewMode != ports.ReviewWritePreserve,
			preserveLocalMetadataHash:   localOnlyObservations[key],
			preserveLocalCIHash:         localOnlyObservations[key] || obs.CI.Partial,
			preserveLocalReviewHash:     reviewStale[key],
			preserveLocalReviewDecision: reviewStale[key],
		}
		prepared := o.prepareForPersistence(obs, local, opts, now)
		prepared.Review.CurrentPRHeadObserved = prepared.Review.CurrentPRHeadObserved && !localOnlyObservations[key] && opts.reviewFetched && !reviewStale[key] && !prepared.Review.Partial && prepared.Review.Error == nil
		needsPendingStart := opts.ciFetched && prepared.CI.Summary == string(domain.CIPending) && local.CIPendingSince.IsZero()
		if !prepared.Changed.Metadata && !prepared.Changed.CI && !prepared.Changed.Review && !needsPendingStart {
			// No-op poll: content hashes matched, nothing is written, so the
			// observation stamps stay frozen. Advance the last_seen freshness
			// cursor instead — a healthy observer must keep quiet PRs reading
			// as fresh (issue #199 review).
			if !localOnlyObservations[key] {
				if err := o.store.TouchPRSeen(ctx, local.URL, now); err != nil {
					o.logger.Warn("scm observer: pr seen touch failed", "pr", local.URL, "err", err)
				} else if local.LastSeenAt.IsZero() && o.prCommitted != nil && subj.session.ID != "" {
					// First committed cursor can follow an earlier PR CDC event.
					// An unchanged already-seen poll is not a new merge wake.
					o.prCommitted(subj.session.ID, local.URL)
				}
			}
			// A review watch deferred by the delivery guard can still be active
			// when the next complete, combined provider read is unchanged. Retry
			// only this explicit watch, not the general lifecycle reactions.
			if prepared.Review.CurrentPRHeadObserved && subj.session.ID != "" {
				if sink, ok := o.lifecycle.(interface {
					ApplyPRReviewWatchObservation(context.Context, domain.SessionID, ports.SCMObservation) error
				}); ok {
					if err := sink.ApplyPRReviewWatchObservation(lifecycleCtx, subj.session.ID, prepared); err != nil {
						o.logger.Warn("scm observer: review watch reaction failed", "pr", local.URL, "err", err)
						return dispatchFailed
					}
				}
			}
			facts[keyIndex[key]] = appliedFacts{prURL: local.URL, merged: prepared.PR.Merged, closed: prepared.PR.Closed,
				passing: prepared.CI.Summary == string(domain.CIPassing) && prepared.Mergeability.State == string(domain.MergeMergeable)}
			return dispatchUnchanged
		}
		finalPR, finalChecks, finalReviews, finalThreads, finalComments := domainFromObservation(subj.session.ID, subj.session, prepared, local, opts, now)
		pr, checks, reviews, threads, comments := finalPR, finalChecks, finalReviews, finalThreads, finalComments
		// Lifecycle is allowed to run only after the observed facts are durable,
		// but semantic hashes are the observer's acknowledgement cursor. Keep
		// changed hashes at their local values until lifecycle succeeds; if the
		// daemon restarts after a lifecycle failure, the stale hashes force the
		// same observation to be fetched and delivered again.
		if o.lifecycle != nil && subj.session.ID != "" {
			pendingOpts := opts
			if prepared.Changed.Metadata {
				pendingOpts.preserveLocalMetadataHash = true
			}
			if prepared.Changed.CI {
				pendingOpts.preserveLocalCIHash = true
			}
			if prepared.Changed.Review {
				pendingOpts.preserveLocalReviewHash = true
			}
			pr, checks, reviews, threads, comments = domainFromObservation(subj.session.ID, subj.session, prepared, local, pendingOpts, now)
			if prepared.Changed.Review && opts.reviewFetched && !prepared.PR.Merged && !prepared.PR.Closed {
				// A quiet PR can persist its last resolved thread without a
				// provider metadata change. Keep an empty acknowledgement hash
				// until lifecycle succeeds so restart still forces a review read.
				pr.ReviewHash = ""
			}
		}
		if err := o.store.WriteSCMObservation(ctx, pr, checks, reviews, threads, comments, reviewMode); err != nil {
			o.logger.Error("scm observer: DB write failed", "session", subj.session.ID, "pr", pr.URL, "err", err)
			return dispatchFailed
		}
		if o.lifecycle != nil && subj.session.ID != "" {
			// A merged or closed PR is not selected again after a failed
			// reaction, so its one reaction (teardown, final notifications)
			// runs unbounded. An open PR is retried on the next poll.
			reactionCtx := ctx
			if !prepared.PR.Merged && !prepared.PR.Closed {
				reactionCtx = lifecycleCtx
			}
			if err := o.lifecycle.ApplySCMObservation(reactionCtx, subj.session.ID, prepared); err != nil {
				o.logger.Error("scm observer: lifecycle notification failed", "session", subj.session.ID, "pr", firstNonEmpty(prepared.PR.URL, prepared.PR.HTMLURL, local.URL), "err", err)
				return dispatchFailed
			}
			if err := o.store.WriteSCMObservation(ctx, finalPR, finalChecks, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
				o.logger.Error("scm observer: DB lifecycle acknowledgement failed", "session", subj.session.ID, "pr", finalPR.URL, "err", err)
				return dispatchFailed
			}
		}
		if !localOnlyObservations[key] {
			if err := o.store.TouchPRSeen(ctx, finalPR.URL, now); err != nil {
				o.logger.Warn("scm observer: pr seen touch failed", "pr", finalPR.URL, "err", err)
			} else if o.prCommitted != nil && subj.session.ID != "" {
				o.prCommitted(subj.session.ID, finalPR.URL)
			}
		}
		facts[keyIndex[key]] = appliedFacts{prURL: firstNonEmpty(prepared.PR.URL, local.URL), merged: prepared.PR.Merged, closed: prepared.PR.Closed,
			passing: prepared.CI.Summary == string(domain.CIPassing) && prepared.Mergeability.State == string(domain.MergeMergeable)}
		return dispatchApplied
	}
	outcomes := o.dispatchObservations(ctx, keys, selection.subjectsByPR, apply)
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, key := range keys {
		// A successful review-only read acknowledges the review, but cannot
		// confirm cached PR/CI facts or clear a failed readiness fetch.
		if localOnlyObservations[key] && (outcomes[i] == dispatchApplied || outcomes[i] == dispatchUnchanged) {
			o.cacheSetTime(o.Cache.LastReviewPollAt, &o.Cache.lastReviewPollOrder, key, now)
			continue
		}
		f := facts[i]
		switch outcomes[i] {
		case dispatchUnchanged:
			o.clearReadinessFailure(f.prURL)
			o.noteReadinessOutcome(f.prURL, f.merged, f.closed, f.passing, now)
			prRefreshOK[key] = true
		case dispatchFailed:
			markRepoRefreshFailed(selection.subjectsByPR[key].repo)
			if reviewModes[key] != ports.ReviewWritePreserve {
				// The fetched review was not acknowledged. A successful write
				// can already have made every thread resolved, so the idle
				// recheck cannot drive the lifecycle retry on its own.
				o.cacheMarkReviewRefreshFailed(key)
			}
		case dispatchApplied:
			// If this observation came from terminal reconciliation, a
			// successful terminal persistence (merged/closed transition
			// observed and persisted) un-marks the repo refresh-incomplete so
			// the repo ETag/cursor may advance. A "still open" no-op result
			// never reaches this branch (it ends dispatchUnchanged), so its
			// repo stays refresh-incomplete and the ETag/cursor stay pinned.
			markRepoRefreshOK(selection.subjectsByPR[key].repo)
			o.clearReadinessFailure(f.prURL)
			o.noteReadinessOutcome(f.prURL, f.merged, f.closed, f.passing, now)
			prRefreshOK[key] = true
		}
	}
	for key, ok := range prRefreshOK {
		if !ok {
			continue
		}
		if pending, found := selection.commitETags[key]; found {
			o.cacheSetString(o.Cache.CommitChecksETag, &o.Cache.commitOrder, pending.key, pending.value)
		}
		if reviewModes[key] != ports.ReviewWritePreserve {
			o.cacheSetTime(o.Cache.LastReviewPollAt, &o.Cache.lastReviewPollOrder, key, now)
		}
		o.cacheSetTime(o.Cache.LastPRFetchAt, &o.Cache.lastPRFetchOrder, key, now)
	}
	// Per-ref monotonicity (finding #1): build a map of repoKey → candidate
	// PR keys so the final cursor-advance loop can verify that every ref in
	// a repo succeeded before advancing the repo-level ETag/cursor. Without
	// this, a single failed ref followed by a successful observation for a
	// different PR in the same repo restores repoRefreshOK=true and advances
	// the cursor, making the failed update unrecoverable.
	repoCandidateKeys := map[string][]string{}
	for pk := range selection.candidateKeys {
		subj, ok := selection.subjectsByPR[pk]
		if !ok {
			continue
		}
		rk := prKey(subj.repo, 0)
		repoCandidateKeys[rk] = append(repoCandidateKeys[rk], pk)
	}
	for key, ok := range repoRefreshOK {
		if !ok {
			continue
		}
		// The repo ETag/cursor advances only when every candidate ref in
		// that repo has prRefreshOK == true. A single failed ref prevents
		// the cursor from advancing so the failed update is recoverable on
		// the next poll.
		allRefsOK := true
		for _, pk := range repoCandidateKeys[key] {
			if !prRefreshOK[pk] {
				allRefsOK = false
				break
			}
		}
		if !allRefsOK {
			continue
		}
		if etag := repoGuards[key].result.ETag; etag != "" {
			o.cacheSetString(o.Cache.RepoPRListETag, &o.Cache.repoOrder, key, etag)
		}
		// Advance the incremental-discovery cursor only after the repo's PR
		// list was fetched AND all its observations were successfully
		// persisted, so a transient failure does not skip MRs updated during
		// the failed poll
		if listedRepos[key] {
			o.Cache.LastSyncCursor[key] = now
		}
	}
	return nil
}

var errStaleSameHeadSnapshot = errors.New("cannot confirm freshness of same-head PR snapshot")

// Once an open head has a provider timestamp, an older or undated
// snapshot cannot supersede it. Checks can change without moving the PR
// timestamp, so break ties using the poll clock, including no-op refreshes.
func staleSameHeadSnapshot(local domain.PullRequest, obs ports.SCMObservation) bool {
	pr := obs.PR
	if pr.Merged || pr.Closed || local.HeadSHA == "" || pr.HeadSHA != local.HeadSHA || local.UpdatedAtProvider.IsZero() {
		return false
	}
	if !pr.UpdatedAtProvider.Equal(local.UpdatedAtProvider) {
		return pr.UpdatedAtProvider.IsZero() || pr.UpdatedAtProvider.Before(local.UpdatedAtProvider)
	}
	return !obs.ObservedAt.After(local.ObservedAt) || !obs.ObservedAt.After(local.LastSeenAt)
}

// dispatchOrder returns observation keys in a deterministic order so lifecycle
// notifications for a session are stable across polls.
func dispatchOrder(observations map[string]ports.SCMObservation, subjectsByPR map[string]*subject) []string {
	keys := make([]string, 0, len(observations))
	for key := range observations {
		keys = append(keys, key)
	}
	sessionOf := func(key string) string {
		if s := subjectsByPR[key]; s != nil {
			return string(s.session.ID)
		}
		return ""
	}
	sort.Slice(keys, func(i, j int) bool {
		if si, sj := sessionOf(keys[i]), sessionOf(keys[j]); si != sj {
			return si < sj
		}
		if ni, nj := observations[keys[i]].PR.Number, observations[keys[j]].PR.Number; ni != nj {
			return ni < nj
		}
		return keys[i] < keys[j]
	})
	return keys
}

// dispatchOutcome is how one observation left the persist → lifecycle →
// acknowledge pipeline. The zero value means it never entered: no subject owns
// the key, or the poll was cancelled first.
type dispatchOutcome int

const (
	// dispatchUnchanged: the observation matched the local hashes.
	dispatchUnchanged dispatchOutcome = iota + 1
	// dispatchFailed: a write or the lifecycle reaction failed, so the next
	// poll must fetch and deliver it again.
	dispatchFailed
	// dispatchApplied: persisted and, with a lifecycle, delivered and
	// acknowledged.
	dispatchApplied
)

// dispatchObservations runs apply for each key and returns the outcomes
// aligned with keys. Each session's keys run in order on their own goroutine,
// so a session wedged in a reaction delays only its own later PRs. All open-PR
// reactions share one lifecycleCtx budget.
func (o *Observer) dispatchObservations(ctx context.Context, keys []string, subjectsByPR map[string]*subject, apply func(lifecycleCtx context.Context, key string, subj *subject) dispatchOutcome) []dispatchOutcome {
	lifecycleCtx, cancel := context.WithTimeout(ctx, o.lifecycleTimeout)
	defer cancel()
	bySession := map[domain.SessionID][]int{}
	for i, key := range keys {
		if subj, ok := subjectsByPR[key]; ok {
			bySession[subj.session.ID] = append(bySession[subj.session.ID], i)
		}
	}
	outcomes := make([]dispatchOutcome, len(keys))
	var wg sync.WaitGroup
	for _, indexes := range bySession {
		wg.Go(func() {
			for _, i := range indexes {
				if ctx.Err() != nil {
					return
				}
				outcomes[i] = apply(lifecycleCtx, keys[i], subjectsByPR[keys[i]])
			}
		})
	}
	wg.Wait()
	return outcomes
}

func (o *Observer) checkCredentials(ctx context.Context) (bool, error) {
	var probe observe.CredentialProbe
	if checker, ok := o.provider.(credentialChecker); ok {
		probe = checker.SCMCredentialsAvailable
	}
	return observe.CheckCredentialsOnce(ctx, probe, &o.credentialsChecked, &o.disabled, o.logger, "scm observer")
}

// discoverSubjects builds the per-PR refresh subjects (normally one per open
// tracked PR)
// and the per-session repo list used for branch-prefix discovery of new PRs. A
// session may own several PRs, so each open tracked PR becomes its own subject.
// Terminal PRs stay eligible only for an opted-in live session, allowing an
// unacknowledged teardown failure to be delivered again on a later poll.
func (o *Observer) discoverSubjects(ctx context.Context) (map[string]*subject, []sessionRepo, error) {
	sessions, err := o.store.ListAllSessions(ctx)
	if err != nil {
		return nil, nil, err
	}
	projects := map[domain.ProjectID]domain.ProjectRecord{}
	scanRepos := map[domain.ProjectID][]ports.SCMRepo{}
	out := map[string]*subject{}
	var sessionRepos []sessionRepo
	for _, sess := range sessions {
		if sess.IsTerminated {
			continue
		}
		branch := strings.TrimSpace(sess.Metadata.Branch)
		if branch == "" {
			continue
		}
		proj, ok := projects[sess.ProjectID]
		if !ok {
			p, found, err := o.store.GetProject(ctx, string(sess.ProjectID))
			if err != nil {
				return nil, nil, err
			}
			if !found || !p.ArchivedAt.IsZero() {
				continue
			}
			if p.RepoOriginURL == "" && p.Path != "" {
				if url := resolveGitOriginURL(p.Path); url != "" {
					p.RepoOriginURL = url
					if err := o.store.UpsertProject(ctx, p); err != nil {
						o.logger.Warn("scm observer: backfill origin URL persist failed", "project", p.ID, "err", err)
					}
				}
			}
			projects[sess.ProjectID] = p
			proj = p
			if origin, ok := o.provider.ParseRepository(p.RepoOriginURL); ok {
				scanRepos[sess.ProjectID] = o.resolveScanRepos(ctx, p, origin)
			}
		}
		repos := append([]ports.SCMRepo(nil), scanRepos[sess.ProjectID]...)
		sessionRepos = append(sessionRepos, checkoutSessionRepos(sess, branch, proj.Kind.WithDefault() == domain.ProjectKindWorkspace, repos)...)
		childRepos, err := o.workspaceSCMSessionRepos(ctx, proj, sess, branch)
		if err != nil {
			return nil, nil, err
		}
		for _, child := range childRepos {
			sessionRepos = append(sessionRepos, child)
			repos = append(repos, child.repo)
		}
		if len(repos) == 0 {
			o.logger.Debug("scm observer: project has no supported SCM origins", "project", proj.ID)
			continue
		}
		prs, err := o.store.ListPRsBySession(ctx, sess.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, pr := range trackedPRsForSession(sess, prs) {
			prRepo, ok := repoForTrackedPR(pr, repos)
			if !ok {
				o.logger.Warn("scm observer: tracked PR repo no longer belongs to project", "session", sess.ID, "pr", pr.URL, "repo", pr.Repo)
				continue
			}
			// Provider-native identity keeps this subject's key stable across
			// repository renames; legacy id-less rows retain the name-based key
			// until their first successful detail fetch stamps an identity.
			key := keyForTrackedPR(pr, prRepo)
			if existing, ok := out[key]; ok {
				o.logger.Warn("scm observer: duplicate tracked PR subject skipped", "pr", key, "kept_session", existing.session.ID, "skipped_session", sess.ID)
				continue
			}
			out[key] = &subject{session: sess, repo: prRepo, branch: branch, known: pr, hasPR: true}
		}
	}
	o.addDetachedPRSubjects(ctx, out)
	return out, sessionRepos, nil
}

type detachedPRSourceStore interface {
	ListDetachedOpenPRs(ctx context.Context) ([]domain.PullRequest, error)
}

// addDetachedPRSubjects keeps refreshing open PRs whose owning session is
// terminated or gone, so review and merge facts observed later still persist.
func (o *Observer) addDetachedPRSubjects(ctx context.Context, out map[string]*subject) {
	src, ok := o.store.(detachedPRSourceStore)
	if !ok {
		return
	}
	prs, err := src.ListDetachedOpenPRs(ctx)
	if err != nil {
		o.logger.Debug("scm observer: list detached PRs failed", "err", err)
		return
	}
	for _, pr := range prs {
		covered := false
		for _, subj := range out {
			if subj.known.URL == pr.URL || (pr.HTMLURL != "" && subj.known.HTMLURL == pr.HTMLURL) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		ownerRec := domain.SessionRecord{ID: pr.SessionID, IsTerminated: true}
		prRepo, ok := repoForTrackedPR(pr, nil)
		if !ok {
			continue
		}
		key := keyForTrackedPR(pr, prRepo)
		if _, exists := out[key]; exists {
			continue
		}
		out[key] = &subject{session: ownerRec, repo: prRepo, branch: pr.SourceBranch, known: pr, hasPR: true}
	}
}

// The stored origin remains usable when the checkout is temporarily unavailable.
func (o *Observer) resolveScanRepos(ctx context.Context, proj domain.ProjectRecord, origin ports.SCMRepo) []ports.SCMRepo {
	repos := []ports.SCMRepo{origin}
	if strings.TrimSpace(proj.Path) == "" {
		return repos
	}
	seen := map[string]bool{strings.ToLower(prKey(origin, 0)): true}
	for _, url := range gitRemoteURLsFunc(ctx, proj.Path) {
		repo, ok := o.provider.ParseRepository(url)
		if !ok {
			continue
		}
		key := strings.ToLower(prKey(repo, 0))
		if seen[key] {
			continue
		}
		seen[key] = true
		repos = append(repos, repo)
	}
	return repos
}

func checkoutSessionRepos(sess domain.SessionRecord, branch string, workspace bool, checkouts ...[]ports.SCMRepo) []sessionRepo {
	var result []sessionRepo
	byBase := make(map[string]int)
	for _, checkout := range checkouts {
		for _, base := range checkout {
			key := strings.ToLower(prKey(base, 0))
			position, exists := byBase[key]
			if !exists {
				position = len(result)
				byBase[key] = position
				result = append(result, sessionRepo{
					session: sess, repo: base, branch: branch, workspace: workspace,
					headNames: make(map[string]struct{}),
				})
			}
			for _, destination := range checkout {
				if !strings.EqualFold(base.Provider, destination.Provider) || !strings.EqualFold(base.Host, destination.Host) {
					continue
				}
				result[position].headNames[strings.ToLower(repoFullName(destination))] = struct{}{}
			}
		}
	}
	return result
}

func (o *Observer) workspaceSCMSessionRepos(ctx context.Context, proj domain.ProjectRecord, sess domain.SessionRecord, branch string) ([]sessionRepo, error) {
	if proj.Kind.WithDefault() != domain.ProjectKindWorkspace {
		return nil, nil
	}
	childRepos, err := o.store.ListWorkspaceRepos(ctx, proj.ID)
	if err != nil {
		return nil, err
	}
	var checkouts [][]ports.SCMRepo
	for _, child := range childRepos {
		if strings.TrimSpace(child.RepoOriginURL) == "" {
			continue
		}
		repo, ok := o.provider.ParseRepository(child.RepoOriginURL)
		if !ok {
			o.logger.Debug("scm observer: unsupported SCM origin", "project", proj.ID, "repo", child.Name, "origin", child.RepoOriginURL)
			continue
		}
		childPath := filepath.Join(proj.Path, filepath.FromSlash(child.RelativePath))
		checkouts = append(checkouts, o.resolveScanRepos(ctx, domain.ProjectRecord{Path: childPath}, repo))
	}
	return checkoutSessionRepos(sess, branch, true, checkouts...), nil
}

func repoForTrackedPR(pr domain.PullRequest, repos []ports.SCMRepo) (ports.SCMRepo, bool) {
	if pr.Provider != "" && pr.Host != "" && pr.Repo != "" {
		owner, name, ok := strings.Cut(pr.Repo, "/")
		if !ok || owner == "" || name == "" {
			return ports.SCMRepo{}, false
		}
		return ports.SCMRepo{Provider: pr.Provider, Host: pr.Host, Owner: owner, Name: name, Repo: pr.Repo}, true
	}
	if pr.Repo != "" {
		for _, repo := range repos {
			if matchesTrackedPRRepo(pr, repo) {
				return repo, true
			}
		}
		return ports.SCMRepo{}, false
	}
	if len(repos) == 0 {
		return ports.SCMRepo{}, false
	}
	if len(repos) == 1 {
		return repos[0], true
	}
	for _, repo := range repos {
		if strings.EqualFold(repo.Repo, repos[0].Repo) {
			return repo, true
		}
	}
	return repos[0], len(repos) > 0
}

func matchesTrackedPRRepo(pr domain.PullRequest, repo ports.SCMRepo) bool {
	if pr.Provider != "" && !strings.EqualFold(pr.Provider, repo.Provider) {
		return false
	}
	if pr.Host != "" && !strings.EqualFold(pr.Host, repo.Host) {
		return false
	}
	if pr.Repo != "" && !strings.EqualFold(pr.Repo, repoFullName(repo)) {
		return false
	}
	return true
}

func openTrackedPRs(prs []domain.PullRequest) []domain.PullRequest {
	out := make([]domain.PullRequest, 0, len(prs))
	for _, pr := range prs {
		if pr.Number > 0 && !pr.Merged && !pr.Closed {
			out = append(out, pr)
		}
	}
	return out
}

// trackedPRsForSession keeps terminal PRs discoverable only while an opted-in
// session remains live. If merge-driven teardown fails, the observer has not
// acknowledged the terminal semantic hash, so a later poll can redeliver it.
func trackedPRsForSession(sess domain.SessionRecord, prs []domain.PullRequest) []domain.PullRequest {
	if !sess.TerminateOnPRMerge {
		return openTrackedPRs(prs)
	}
	out := make([]domain.PullRequest, 0, len(prs))
	for _, pr := range prs {
		if pr.Number > 0 {
			out = append(out, pr)
		}
	}
	return out
}

func (o *Observer) logProviderRequest(stage, repository string, startedAt time.Time, err error) {
	completedAt := time.Now()
	duration := completedAt.Sub(startedAt)
	attrs := []any{
		"stage", stage,
		"repository", repository,
		"started_at", startedAt.UTC(),
		"completed_at", completedAt.UTC(),
		"duration_ms", duration.Milliseconds(),
	}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	if duration >= o.tick {
		o.logger.Warn("scm observer: slow provider request completed", attrs...)
		return
	}
	o.logger.Debug("scm observer: provider request completed", attrs...)
}

// readinessFailure is one PR's consecutive readiness-pipeline failure record.
// It lives only in memory: a daemon restart re-derives readiness from the
// provider, so durability would buy nothing.
type readinessFailure struct {
	attempts      int
	lastError     string
	lastFailedAt  time.Time
	nextRetryAt   time.Time
	staleSameHead bool
}

// readinessBackoff returns the retry delay after the nth consecutive failure.
func readinessBackoff(attempts int) time.Duration {
	d := readinessBackoffBase
	for i := 1; i < attempts && d < readinessBackoffMax; i++ {
		d *= 2
	}
	if d > readinessBackoffMax {
		d = readinessBackoffMax
	}
	return d
}

// recordReadinessFailure bumps the PR's failure count and retry backoff. Both
// the guard and the fetch can fail within one poll; a failure already recorded
// for this poll only refreshes the error text so one poll counts as one try.
func (o *Observer) recordReadinessFailure(prURL string, now time.Time, err error) {
	if prURL == "" || err == nil {
		return
	}
	o.readinessMu.Lock()
	defer o.readinessMu.Unlock()
	f := o.readinessFailures[prURL]
	if f == nil {
		f = &readinessFailure{}
		o.readinessFailures[prURL] = f
	}
	if errors.Is(err, errStaleSameHeadSnapshot) {
		f.staleSameHead = true
	}
	if f.lastFailedAt.Equal(now) {
		f.lastError = err.Error()
		return
	}
	f.attempts++
	f.lastError = err.Error()
	f.lastFailedAt = now
	f.nextRetryAt = now.Add(readinessBackoff(f.attempts))
	o.logger.Warn("scm observer: readiness check failing; backing off",
		"pr", prURL, "attempts", f.attempts, "next_retry_at", f.nextRetryAt.UTC(), "err", err)
}

// clearReadinessFailure drops the PR's failure record after a successful
// refresh.
func (o *Observer) clearReadinessFailure(prURL string) {
	if prURL == "" {
		return
	}
	o.readinessMu.Lock()
	had := o.readinessFailures[prURL] != nil
	delete(o.readinessFailures, prURL)
	o.readinessMu.Unlock()
	if had {
		o.logger.Debug("scm observer: readiness check recovered", "pr", prURL)
	}
}

// readinessBackoffActive reports whether the PR is inside its failure backoff
// window. A failure recorded in the same poll does not gate that poll's own
// remaining steps: the guard and the fetch are independent provider calls, so
// the poll that discovered the failure still attempts the full refresh once.
func (o *Observer) readinessBackoffActive(prURL string, now time.Time) bool {
	o.readinessMu.Lock()
	defer o.readinessMu.Unlock()
	f := o.readinessFailures[prURL]
	return f != nil && now.Before(f.nextRetryAt) && !f.lastFailedAt.Equal(now)
}

// staleSnapshotPending keeps review-only fallback from clearing a rejected
// same-head snapshot before a fresh provider snapshot has been obtained.
func (o *Observer) staleSnapshotPending(prURL string) bool {
	o.readinessMu.Lock()
	defer o.readinessMu.Unlock()
	f := o.readinessFailures[prURL]
	return f != nil && f.staleSameHead
}

// ReadinessFailures reports the PRs whose readiness pipeline keeps failing,
// keyed by PR URL. Entries below readinessFailureReportThreshold are withheld:
// one failed try is transient noise the next poll usually heals.
func (o *Observer) ReadinessFailures(prURLs []string) map[string]ports.SCMReadinessFailure {
	o.readinessMu.Lock()
	defer o.readinessMu.Unlock()
	out := map[string]ports.SCMReadinessFailure{}
	for _, url := range prURLs {
		f := o.readinessFailures[url]
		if f == nil || f.attempts < readinessFailureReportThreshold {
			continue
		}
		out[url] = ports.SCMReadinessFailure{
			Attempts:     f.attempts,
			LastError:    f.lastError,
			LastFailedAt: f.lastFailedAt,
			NextRetryAt:  f.nextRetryAt,
		}
	}
	return out
}

// noteReadinessStart records when a PR stops being ready-to-merge so the
// duration of the next "checking" phase is loggable when it resolves.
func (o *Observer) noteReadinessStart(prURL string, now time.Time) {
	if prURL == "" {
		return
	}
	o.readinessMu.Lock()
	defer o.readinessMu.Unlock()
	if _, ok := o.readinessCheckingSince[prURL]; !ok {
		o.readinessCheckingSince[prURL] = now
	}
}

// noteReadinessResolved logs how long the PR took to reach ready-to-merge and
// stops tracking it. Terminal PRs leave both trackers.
func (o *Observer) noteReadinessResolved(prURL string, now time.Time) {
	if prURL == "" {
		return
	}
	o.readinessMu.Lock()
	started, ok := o.readinessCheckingSince[prURL]
	delete(o.readinessCheckingSince, prURL)
	o.readinessMu.Unlock()
	if ok {
		o.logger.Info("scm observer: pr readiness resolved",
			"pr", prURL, "checking_duration_ms", now.Sub(started).Milliseconds())
	}
}

// noteReadinessOutcome updates the checking-duration tracker after a PR's
// observation persisted successfully. Ready means nothing observable is left:
// CI passing and mergeability mergeable — the same facts the merge button
// requires. Terminal PRs leave both trackers.
func (o *Observer) noteReadinessOutcome(prURL string, merged, closed, ready bool, now time.Time) {
	if prURL == "" {
		return
	}
	if merged || closed {
		o.clearReadinessFailure(prURL)
		o.noteReadinessResolved(prURL, now)
		return
	}
	if ready {
		o.noteReadinessResolved(prURL, now)
		return
	}
	o.noteReadinessStart(prURL, now)
}

func repoNames(refs []ports.SCMPRRef) string {
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		seen[repoFullName(ref.Repo)] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func (o *Observer) guardRepos(ctx context.Context, sessionRepos []sessionRepo) map[string]repoGuardState {
	repos := map[string]ports.SCMRepo{}
	for _, sr := range sessionRepos {
		repos[prKey(sr.repo, 0)] = sr.repo
	}
	out := map[string]repoGuardState{}
	for key, repo := range repos {
		prev, had := o.Cache.RepoPRListETag[key]
		started := time.Now()
		res, err := o.provider.RepoPRListGuard(ctx, repo, prev)
		o.logProviderRequest("repo_pr_list_guard", repoFullName(repo), started, err)
		if err != nil {
			o.logger.Error("scm observer: repo PR-list guard failed", "repo", repoFullName(repo), "err", err)
			out[key] = repoGuardState{hadETag: had, err: err}
			continue
		}
		out[key] = repoGuardState{result: res, hadETag: had}
	}
	return out
}

func pendingRepoRefreshes(guards map[string]repoGuardState) map[string]bool {
	out := map[string]bool{}
	for key, g := range guards {
		if g.err == nil && g.result.ETag != "" {
			out[key] = true
		}
	}
	return out
}

// discoverNewPRs lists each repo's open PRs once and attaches any not-yet-tracked
// PR to the session that owns its source branch. A session owns a PR when the
// PR's source branch equals the session branch or descends from it (the
// "branch/..." stacking convention). One session may therefore pick up several
// PRs (its root plus stacked children). Repos whose PR-list guard reports
// NotModified against a known ETag are skipped, since nothing new can have
// appeared since the last poll.
func (o *Observer) discoverNewPRs(ctx context.Context, sessionRepos []sessionRepo, subjects map[string]*subject, guards map[string]repoGuardState, now time.Time, markRepoFailed func(ports.SCMRepo)) (listedPRs, listedRepos map[string]bool) {
	identities := o.resolveIdentities(ctx, sessionRepos)
	byRepo := map[string][]sessionRepo{}
	repos := map[string]ports.SCMRepo{}
	for _, sr := range sessionRepos {
		key := prKey(sr.repo, 0)
		byRepo[key] = append(byRepo[key], sr)
		repos[key] = sr.repo
	}
	// listed tracks which repos had their PR list fetched this poll, and
	// listedPRs tracks which specific PRs were in the updated set. These drive
	// incremental refresh candidate selection so only updated MRs are
	// re-fetched
	listedPRs = map[string]bool{}
	listedRepos = map[string]bool{}
	pullsByRepo := map[string][]ports.SCMPRObservation{}
	for repoKey, repo := range repos {
		if _, ok := identities[identityKey(repo.Provider, repo.Host)]; !ok {
			// Do not acknowledge discoveries we could not attribute. Clear even
			// an older cursor/ETag so recovery retries a full listing after an
			// identity outage longer than the incremental overlap window.
			cacheDelete(o.Cache.RepoPRListETag, &o.Cache.repoOrder, repoKey)
			delete(o.Cache.LastSyncCursor, repoKey)
			if markRepoFailed != nil {
				markRepoFailed(repo)
			}
			continue
		}
		g := guards[repoKey]
		if g.err != nil {
			continue
		}
		if g.result.NotModified && g.hadETag {
			renameKey := strings.ToLower(repo.Host + "/" + repoFullName(repo))
			if r, ok := o.renames[renameKey]; ok {
				r.confirmedAt = now
				o.renames[renameKey] = r
			}
			continue
		}
		// Incremental discovery: request only MRs updated since the last
		// successful cursor minus an overlap window. Zero cursor (first poll)
		// requests a full listing
		repoKey := prKey(repo, 0)
		cursor := o.Cache.LastSyncCursor[repoKey]
		updatedAfter := time.Time{}
		if !cursor.IsZero() {
			updatedAfter = cursor.Add(-incrementalDiscoveryOverlap)
		}
		started := time.Now()
		pulls, err := o.provider.ListPRsByRepo(ctx, repo, updatedAfter)
		o.logProviderRequest("list_open_prs", repoFullName(repo), started, err)
		if err != nil {
			o.logger.Debug("scm observer: open PR list failed", "repo", repoFullName(repo), "err", err)
			if markRepoFailed != nil && !errors.Is(err, ports.ErrSCMNotFound) {
				markRepoFailed(repo)
			}
			continue
		}
		pullsByRepo[repoKey] = pulls
		o.recordRename(ctx, repo, pulls, now)
		// Record the listed PR numbers so selectRefreshCandidates can
		// restrict refresh to only updated MRs rather than every tracked MR.
		// Subjects are identity-keyed, so when a listed PR's provider id
		// matches a tracked subject, mark the subject key too — otherwise a
		// listing served under a renamed repo's old name would never promote
		// the subject to refresh candidate.
		listedRepos[repoKey] = true
		for _, pr := range pulls {
			listedPRs[prKey(repo, pr.Number)] = true
			if pr.ProviderID != "" {
				if idKey := identityPRKey(repo.Provider, repo.Host, pr.ProviderID); subjects[idKey] != nil {
					listedPRs[idKey] = true
				}
			}
		}
	}

	// Provider-wide identity pre-pass: a legacy tracked row may not have a
	// provider_id yet, while the same PR is listed through both its old and new
	// repository names after a transfer. Associate the stable id from any exact
	// legacy repo#number listing before processing discoveries under either
	// name. Otherwise map iteration order can let the canonical-name listing
	// persist an unknown baseline before the old-name detail fetch stamps the id.
	trackedProviderIdentities := map[string]bool{}
	for repoKey, pulls := range pullsByRepo {
		repo := repos[repoKey]
		for _, pr := range pulls {
			if pr.ProviderID == "" {
				continue
			}
			idKey := identityPRKey(repo.Provider, repo.Host, pr.ProviderID)
			if subjects[idKey] != nil || subjects[prKey(repo, pr.Number)] != nil {
				trackedProviderIdentities[idKey] = true
			}
		}
	}

	for repoKey, pulls := range pullsByRepo {
		repo := repos[repoKey]
		for _, pr := range pulls {
			if pr.Number <= 0 || pr.SourceBranch == "" {
				continue
			}
			id := identities[identityKey(repo.Provider, repo.Host)]
			if !id.Authored(pr.Author) {
				continue
			}
			if _, ok := subjects[prKey(repo, pr.Number)]; ok {
				continue
			}
			// Identity dedupe: a PR already tracked under its provider-native
			// identity must never be treated as new, even when this listing
			// was served under a different repo name (pre-transfer remote,
			// mirror). Without this, the baseline write below re-baselines
			// the tracked row and wipes its CI/mergeability facts and
			// semantic hashes — the "Checking merge readiness" flap
			// (issue #4089, mechanism 2).
			if pr.ProviderID != "" {
				idKey := identityPRKey(repo.Provider, repo.Host, pr.ProviderID)
				if trackedProviderIdentities[idKey] || subjects[idKey] != nil {
					continue
				}
			}
			// Head eligibility includes the registered origin and every configured
			// fetch and push URL, limited to the scanned base's provider and host.
			// Reject unconfigured or deleted heads before matching branch ownership.
			headRepo := pr.HeadRepo
			// Same-repo PR: the head is the listed repo, even if it was renamed.
			if pr.BaseRepo != "" && strings.EqualFold(pr.HeadRepo, pr.BaseRepo) {
				headRepo = repoFullName(repo)
			}
			eligible := candidatesForHeadRepo(byRepo[repoKey], headRepo)
			// Session IDs repeat across installations. GitHub reports whole seconds.
			if !pr.CreatedAtProvider.IsZero() {
				eligible = slices.DeleteFunc(eligible, func(sr sessionRepo) bool {
					return pr.CreatedAtProvider.Before(sr.session.CreatedAt.Truncate(time.Second))
				})
			}
			sr, ok := matchSession(eligible, pr.SourceBranch)
			if !ok {
				continue
			}
			known := domain.PullRequest{
				URL:          firstNonEmpty(pr.URL, pr.HTMLURL),
				SessionID:    sr.session.ID,
				Number:       pr.Number,
				Draft:        pr.Draft,
				SourceBranch: pr.SourceBranch,
				TargetBranch: pr.TargetBranch,
				HeadSHA:      pr.HeadSHA,
				Author:       strings.TrimSpace(pr.Author),
				Provider:     repo.Provider,
				Host:         repo.Host,
				Repo:         repoFullName(repo),
				ProviderID:   pr.ProviderID,
				UpdatedAt:    now,
			}
			// Persist the discovered PR as an open baseline row immediately, before
			// the refresh/lifecycle pass runs. A session can own several PRs, and a
			// terminal observation for one of them triggers a completion check that
			// reads every PR of the session from the store. Without this write, an
			// open sibling/child discovered in the same poll would not yet be
			// durable, and the session could terminate while that PR is still open.
			if err := o.store.WriteSCMObservation(ctx, known, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
				o.logger.Error("scm observer: persist discovered PR failed", "session", sr.session.ID, "pr", known.URL, "err", err)
				if markRepoFailed != nil {
					markRepoFailed(repo)
				}
				continue
			}
			subjects[keyForTrackedPR(known, repo)] = &subject{
				session: sr.session,
				repo:    repo,
				branch:  sr.branch,
				known:   known,
				hasPR:   true,
			}
		}
	}
	return listedPRs, listedRepos
}

// resolveIdentities resolves each provider/host once per poll. Unknown or bot
// accounts disable discovery only for that scope; other accounts keep working.
func (o *Observer) resolveIdentities(ctx context.Context, sessionRepos []sessionRepo) map[string]ports.SCMIdentity {
	if o.scopedIdentityResolver == nil {
		return nil
	}
	seen := map[string]bool{}
	identities := map[string]ports.SCMIdentity{}
	for _, sr := range sessionRepos {
		ik := identityKey(sr.repo.Provider, sr.repo.Host)
		if seen[ik] {
			continue
		}
		seen[ik] = true
		id, err := o.scopedIdentityResolver.AuthenticatedIdentityForProvider(ctx, sr.repo.Provider, sr.repo.Host)
		if err != nil {
			o.logger.Debug("scm observer: identity unavailable; automatic discovery disabled for scope", "provider", sr.repo.Provider, "host", sr.repo.Host, "err", err)
			continue
		}
		id.Login = strings.TrimSpace(id.Login)
		if !id.Human || id.Login == "" {
			continue
		}
		identities[ik] = id
	}
	return identities
}

func candidatesForHeadRepo(candidates []sessionRepo, headRepo string) []sessionRepo {
	name := strings.ToLower(strings.TrimSpace(headRepo))
	if name == "" {
		return nil
	}
	var out []sessionRepo
	for _, sr := range candidates {
		if _, configured := sr.headNames[name]; configured {
			out = append(out, sr)
		}
	}
	return out
}

// matchSession prefers exact branches, then the longest owned prefix. Root
// leaves own slash siblings. Legacy workspace branches are bare refs, so they
// also own hyphen siblings, but only under the validated AO session branch.
// Equal specificity across different sessions is ambiguous: leave the PR for
// explicit claiming rather than assigning it according to store iteration order.
func matchSession(candidates []sessionRepo, sourceBranch string) (sessionRepo, bool) {
	var best sessionRepo
	bestLen := -1
	ambiguous := false
	consider := func(sr sessionRepo, length int) {
		if length > bestLen {
			best, bestLen, ambiguous = sr, length, false
		} else if length == bestLen && best.session.ID != sr.session.ID {
			ambiguous = true
		}
	}
	for _, sr := range candidates {
		if sr.branch == "" {
			continue
		}
		// A renamed task keeps owning its temporary branch, which the agent may
		// have built on. It ranks below any session's current branch, so a later
		// task given that name still wins its own PRs.
		for temporary, owned := range []string{sr.branch, sr.session.TemporaryBranch} {
			if owned == "" {
				continue
			}
			rank := func(length int) int { return 2*length + 1 - temporary }
			if owned == sourceBranch {
				consider(sr, rank(len(sourceBranch)+1))
			}
			for _, prefix := range sessionBranchPrefixes(owned) {
				if prefix == sourceBranch || strings.HasPrefix(sourceBranch, prefix+"/") {
					consider(sr, rank(len(prefix)))
				}
			}
			if workspaceHyphenBranch(sr, owned) && strings.HasPrefix(sourceBranch, owned+"-") && len(sourceBranch) > len(owned)+1 {
				consider(sr, rank(len(owned)))
			}
		}
	}
	return best, bestLen >= 0 && !ambiguous
}

func workspaceHyphenBranch(sr sessionRepo, branch string) bool {
	if !sr.workspace || sr.session.ID == "" {
		return false
	}
	base := "ao/" + string(sr.session.ID)
	if branch == base {
		return true
	}
	suffix, ok := strings.CutPrefix(branch, base+"-")
	if !ok {
		return false
	}
	// workspaceProjectBranch appends -2, -3, ... when a ref already exists.
	// Do not treat arbitrary topics, another session ID, or padded numbers as
	// a generated branch and broaden their ownership.
	n, err := strconv.Atoi(suffix)
	return err == nil && n >= 2 && strconv.Itoa(n) == suffix
}

func sessionBranchPrefixes(branch string) []string {
	prefixes := []string{branch}
	if namespace, ok := strings.CutSuffix(branch, "/root"); ok && namespace != "" {
		prefixes = append(prefixes, namespace)
	}
	return prefixes
}

func (o *Observer) selectRefreshCandidates(ctx context.Context, subjects map[string]*subject, guards map[string]repoGuardState, listedPRs map[string]bool, forcedSessions map[domain.SessionID]bool, markRepoFailed func(ports.SCMRepo), now time.Time) refreshSelection {
	selection := refreshSelection{
		subjectsByPR:  map[string]*subject{},
		commitETags:   map[string]pendingCacheString{},
		candidateKeys: map[string]bool{},
	}
	for _, s := range subjects {
		if !s.hasPR || s.known.Number <= 0 {
			continue
		}
		key := keyForTrackedPR(s.known, s.repo)
		selection.subjectsByPR[key] = s
		// A forced session's terminal PRs stay terminal; only open ones can move.
		candidate := missingLocalState(s.known) ||
			(forcedSessions[s.session.ID] && !s.known.Merged && !s.known.Closed)
		repoCursor := o.Cache.LastSyncCursor[prKey(s.repo, 0)]
		hasCursor := !repoCursor.IsZero()
		g, repoGuarded := guards[prKey(s.repo, 0)]
		if repoGuarded && g.err == nil && !g.result.NotModified {
			// Incremental discovery: on polls after the first (hasCursor), only
			// refresh MRs that appeared in the updated set. On the first poll
			// (no cursor), refresh all tracked MRs
			if hasCursor && listedPRs != nil {
				if listedPRs[key] {
					candidate = true
				}
			} else {
				candidate = true
			}
		}
		// A poll forced by a session's local signal must not wait on one serial
		// guard request per other tracked PR; the next regular tick checks them.
		deferChecksGuard := len(forcedSessions) > 0 && !forcedSessions[s.session.ID]
		if s.known.HeadSHA != "" && !deferChecksGuard && !o.readinessBackoffActive(s.known.URL, now) {
			commitKey := commitKey(s.repo, s.known.HeadSHA)
			prev := o.Cache.CommitChecksETag[commitKey]
			started := time.Now()
			guardCtx, cancel := context.WithTimeout(ctx, o.guardTimeout)
			res, err := o.provider.CommitChecksGuard(guardCtx, s.repo, s.known.HeadSHA, prev)
			cancel()
			o.logProviderRequest("commit_checks_guard", repoFullName(s.repo), started, err)
			if err != nil {
				o.logger.Error("scm observer: commit check-runs guard failed", "pr", s.known.URL, "sha", s.known.HeadSHA, "err", err)
				o.recordReadinessFailure(s.known.URL, now, err)
				// Fail-open: a failed guard answer says nothing about whether
				// the PR's checks changed, so promote the PR to a refresh
				// candidate anyway. The detail fetch is what lands CI and
				// mergeability facts; suppressing it here left GitHub-reported
				// CLEAN PRs in "Checking merge readiness" forever when this
				// guard hit a transient network error.
				candidate = true
				if markRepoFailed != nil {
					markRepoFailed(s.repo)
				}
			} else if !res.NotModified && res.ETag != "" && res.ETag != prev {
				// Item 1 — commit-check ETag independent refresh: a changed
				// commit-check ETag promotes this PR to refresh candidate
				// regardless of whether the PR appears in the current
				// repository listing. The previous `listedPRs[key]` gate
				// meant that once a sync cursor existed and the repo-list
				// guard returned 304 (leaving listedPRs empty), CI state
				// changes (pending→passing/failing) were silently dropped.
				// The decoupling ensures CI transitions observed via the
				// commit-check ETag are always persisted. The ETag must
				// actually change (non-empty and different from the cached
				// value) so an empty guard result does not spuriously
				// promote every tracked PR on every poll.
				candidate = true
				selection.commitETags[key] = pendingCacheString{key: commitKey, value: res.ETag}
			}
		}
		if !candidate {
			// Force an unconditional fetch once the snapshot is older than
			// DefaultPRMaxAge. Trade-off: GitHub does not bill 304 responses, so
			// this forgoes the conditional-request savings the ETag path bought.
			// At the current 30s tick / 5m max-age that is ~12 unconditional
			// fetches/hour per tracked open PR, and it scales linearly with the
			// number of tracked PRs. It also fires for every stale PR in the same
			// tick, so watch secondary-rate-limit burstiness as fleets grow.
			//
			// A GitHub PR missing from a listing that ran this poll is left to
			// the terminal-reconciliation pass — do not promote it here or
			// reconciliation will skip it (it checks candidateKeys to avoid
			// double-fetching). Every other PR gets the backstop, including
			// one whose repo listing was skipped on a 304: nothing that only
			// changes a PR's commit statuses or review threads moves either
			// guard, so without this read such a PR would never refresh.
			// A merged or closed PR (still a subject while its session waits
			// to terminate on merge) has nothing left to move.
			terminal := s.known.Merged || s.known.Closed
			if !terminal && !leftToTerminalReconciliation(s, guards, listedPRs) {
				last := o.Cache.LastPRFetchAt[key]
				if last.IsZero() || now.Sub(last) > DefaultPRMaxAge {
					candidate = true
				}
			}
		}
		if candidate {
			selection.refs = append(selection.refs, ports.SCMPRRef{Repo: s.repo, Number: s.known.Number, URL: s.known.URL})
			selection.refKeys = append(selection.refKeys, key)
			selection.candidateKeys[key] = true
		}
	}
	return selection
}

// leftToTerminalReconciliation reports whether the terminal-reconciliation
// pass reads s this poll: a GitHub PR whose repository listing ran (its guard
// was not a 304) and did not include it. GitHub lists every open PR, so such a
// PR may have merged or closed. GitLab lists state=all, so its terminal MRs
// never leave the listing and are never reconciled.
func leftToTerminalReconciliation(s *subject, guards map[string]repoGuardState, listedPRs map[string]bool) bool {
	if listedPRs == nil || s.repo.Provider != "github" {
		return false
	}
	g, repoGuarded := guards[prKey(s.repo, 0)]
	if !repoGuarded || g.err != nil || g.result.NotModified {
		return false
	}
	// listedPRs carries the subject key for identity-matched listings and the
	// name key otherwise; check both so a rename cannot double-fetch.
	return !listedPRs[keyForTrackedPR(s.known, s.repo)] && !listedPRs[prKey(s.repo, s.known.Number)]
}

// reconcileTerminalGitHubPRs (Item 2) runs a terminal-state reconciliation
// pass for tracked open GitHub PRs that are not in the current state=open
// listing. Such PRs may have transitioned to merged/closed, which GitHub's
// state=open listing permanently drops before their terminal state can be
// observed by the normal refresh path. The pass issues a full detail fetch per
// reconciled PR and routes the result through the normal observation/persistence
// machinery.
//
// The pass runs on every poll where the GitHub repo-list guard is NOT a 304
// (i.e. the listing changed). A "still open" detail result is a no-op
// persistence: the observation is returned but the repository is marked
// refresh-incomplete so the repo ETag and sync cursor do not advance (cross-
// cutting durable-state preservation rule). A terminal (merged/closed) result
// is persisted normally so the terminal transition is observed.
//
// The pass is unbounded — no per-poll cap on reconciliation fetches. The worst
// case (one PR updated, 49 others reconciled) is bounded by the tracked-open-
// PR count, which is small in AO's use case (sessions track the PRs they
// spawned).
//
// ASYMMETRY — this pass is GitHub-only by deliberate design:
//   - GitHub uses state=open on ListPRsByRepo and RepoPRListGuard, so terminal
//     PRs disappear from the listing before their detail can be refreshed.
//     The reviewer asked for tracked-PR terminal reconciliation on GitHub
//     (review Item 2), which state=open requires.
//   - GitLab uses state=all on ListPRsByRepo (approved from the first review,
//     unchanged), so merged/closed MRs remain in the listing and are observed
//     by the normal refresh path. No reconciliation pass is needed for GitLab.
//
// The two providers match what the reviewer requested for each; they are not
// aligned to a single listing strategy.
func (o *Observer) reconcileTerminalGitHubPRs(ctx context.Context, subjects map[string]*subject, guards map[string]repoGuardState, listedPRs map[string]bool, selection *refreshSelection, now time.Time, markRepoFailed func(ports.SCMRepo)) map[string]ports.SCMObservation {
	out := map[string]ports.SCMObservation{}
	if listedPRs == nil {
		// First poll (no cursor): listedPRs is nil, meaning the full listing
		// was fetched. Tracked open PRs not in the listing already had their
		// chance to be discovered; no reconciliation needed.
		return out
	}
	// Collect refs to reconcile, deduped by repo so we only reconcile per-repo
	// when the repo-list guard was not a 304.
	type pendingReconcile struct {
		ref ports.SCMPRRef
		s   *subject
	}
	var refs []pendingReconcile
	for _, s := range subjects {
		if !s.hasPR || s.known.Number <= 0 {
			continue
		}
		// Only tracked open PRs (non-terminal state in durable storage) are
		// candidates — terminal PRs are not re-fetched since lifecycle already
		// saw the transition.
		if s.known.Merged || s.known.Closed {
			continue
		}
		if !leftToTerminalReconciliation(s, guards, listedPRs) {
			continue
		}
		key := keyForTrackedPR(s.known, s.repo)
		// Skip refs already selected as refresh candidates by the normal
		// path (e.g. commit-check ETag changed) — they will be fetched
		// anyway and we must not double-count.
		if selection.candidateKeys[key] {
			continue
		}
		refs = append(refs, pendingReconcile{
			ref: ports.SCMPRRef{Repo: s.repo, Number: s.known.Number, URL: s.known.URL},
			s:   s,
		})
	}
	if len(refs) == 0 {
		return out
	}
	// Unbounded: issue detail fetches for every reconciled PR. The worst case
	// is bounded by the tracked-open-PR count, which is small in AO's use case.
	for _, chunk := range chunks(refs, BatchSize) {
		if err := ctx.Err(); err != nil {
			return out
		}
		// Skip cooled-down providers so a rate-limited GitHub does not
		// suppress reconciliation of other providers (defensive — only
		// GitHub PRs are reconciled here, but the guard keeps the invariant).
		// activePending stays aligned with the refs sent to the provider, so
		// batch[i] is attributed to activePending[i]'s subject positionally.
		activePending := make([]pendingReconcile, 0, len(chunk))
		for _, r := range chunk {
			if o.inRateLimitCooldown(now, r.ref.Repo.Provider) {
				markRepoFailed(r.ref.Repo)
				continue
			}
			activePending = append(activePending, r)
		}
		if len(activePending) == 0 {
			continue
		}
		active := make([]ports.SCMPRRef, len(activePending))
		for i, r := range activePending {
			active[i] = r.ref
		}
		started := time.Now()
		batch, err := o.provider.FetchPullRequests(ctx, active)
		o.logProviderRequest("reconcile_terminal_pull_requests", repoNames(active), started, err)
		if err != nil {
			if cooldown, ok := rateLimitCooldown(now, err); ok {
				for _, ref := range active {
					o.setRateLimitCooldown(now, ref.Repo.Provider, cooldown)
				}
				o.logger.Warn("scm observer: reconciliation rate-limited; entering cooldown", "cooldown", cooldown, "err", err)
			} else {
				o.logger.Error("scm observer: reconciliation detail fetch failed", "err", err)
			}
			for _, ref := range active {
				markRepoFailed(ref.Repo)
			}
			continue
		}
		for i, r := range activePending {
			// A missing or Fetched=false result (transient failure carried as
			// per-observation Error metadata) must not persist and must mark
			// the repo refresh-incomplete so the ETag/cursor do not advance
			// without an observation.
			if i >= len(batch) || !batch[i].Fetched {
				if i < len(batch) && batch[i].Error != nil {
					fetchErr := batch[i].Error
					providerKey := firstNonEmpty(batch[i].Provider, r.ref.Repo.Provider)
					if errors.Is(fetchErr, ports.ErrSCMNotFound) {
						// Permanent miss, re-observed every tick — Debug, not
						// Warn, so a broken tracked PR does not flood the log.
						o.logger.Debug("scm observer: reconciled PR not found at provider; marking refresh-incomplete", "provider", providerKey, "pr", r.ref.URL, "err", fetchErr)
					} else if cooldown, ok := rateLimitCooldown(now, fetchErr); ok {
						o.setRateLimitCooldown(now, providerKey, cooldown)
						o.logger.Warn("scm observer: reconciliation rate-limited (per-observation); entering cooldown", "provider", providerKey, "cooldown", cooldown, "err", fetchErr)
					} else {
						o.logger.Warn("scm observer: reconciliation fetch failed (per-observation); marking refresh-incomplete", "provider", providerKey, "err", fetchErr)
					}
				}
				markRepoFailed(r.ref.Repo)
				continue
			}
			obs := batch[i]
			obs.ObservedAt = now
			key := keyForTrackedPR(r.s.known, r.s.repo)
			out[key] = obs
			// Register the reconciled PR in selection.subjectsByPR and
			// candidateKeys so the persistence loop processes it. Marking
			// candidateKeys also ensures prRefreshOK is initialized for this
			// key so the commit-ETag cache does not advance unless the
			// persistence succeeds.
			selection.subjectsByPR[key] = r.s
			selection.candidateKeys[key] = true
			// Pre-mark the repo refresh-incomplete for every reconciled
			// observation. A "still open" result is a no-op persistence that
			// must NOT advance the repo ETag or sync cursor (cross-cutting
			// durable-state preservation rule): the persistence loop treats
			// unchanged hashes as a no-op and never clears this mark. If the
			// result IS a terminal transition (hashes changed), a successful
			// write sets prRefreshOK[key]=true, which un-marks the repo so
			// the ETag/cursor can advance on a real terminal transition only.
			markRepoFailed(r.ref.Repo)
		}
	}
	return out
}

func missingLocalState(pr domain.PullRequest) bool {
	return pr.URL == "" || pr.HeadSHA == "" || pr.MetadataHash == "" || pr.CIHash == ""
}

func (o *Observer) enrichFailureLogs(ctx context.Context, obs *ports.SCMObservation, local domain.PullRequest) {
	if obs.CI.Summary != string(domain.CIFailing) || obs.CI.FailedFingerprint == "" {
		return
	}
	if strings.HasPrefix(local.CIHash, obs.CI.FailedFingerprint+":") {
		checks, err := o.store.ListChecks(ctx, local.URL)
		if err == nil && applyStoredFailedLogTails(obs, checks) {
			return
		}
	}
	tails := make([]string, 0, len(obs.CI.FailedChecks))
	checksByProviderID := make(map[string][]int, len(obs.CI.Checks))
	for i := range obs.CI.Checks {
		key := checkProviderKey(obs.CI.Checks[i])
		checksByProviderID[key] = append(checksByProviderID[key], i)
	}
	for i := range obs.CI.FailedChecks {
		tail := obs.CI.FailedChecks[i].LogTail
		if tail == "" && obs.CI.FailedChecks[i].ProviderID != "" {
			var err error
			repo := ports.SCMRepo{Provider: obs.Provider, Host: obs.Host, Repo: obs.Repo, Owner: ownerOf(obs.Repo), Name: nameOf(obs.Repo)}
			started := time.Now()
			tail, err = o.provider.FetchFailedCheckLogTail(ctx, repo, obs.CI.FailedChecks[i])
			o.logProviderRequest("fetch_failed_check_log", repoFullName(repo), started, err)
			if err != nil {
				tail = "<log fetch failed: " + scrubLine(err.Error()) + ">"
			}
		}
		obs.CI.FailedChecks[i].LogTail = tail
		if tail != "" {
			tails = append(tails, tail)
		}
		for _, j := range checksByProviderID[checkProviderKey(obs.CI.FailedChecks[i])] {
			obs.CI.Checks[j].LogTail = tail
		}
	}
	obs.CI.FailureLogTail = strings.Join(tails, "\n---\n")
}

func checkProviderKey(ch ports.SCMCheckObservation) string {
	return ch.Name + "\x00" + ch.ProviderID
}

func applyStoredFailedLogTails(obs *ports.SCMObservation, checks []domain.PullRequestCheck) bool {
	tailsByName := map[string]string{}
	for _, ch := range checks {
		if obs.CI.HeadSHA != "" && ch.CommitHash != "" && ch.CommitHash != obs.CI.HeadSHA {
			continue
		}
		if ch.LogTail != "" && ch.Status == domain.PRCheckFailed {
			tailsByName[ch.Name] = ch.LogTail
		}
	}
	if len(tailsByName) == 0 {
		return false
	}
	tails := make([]string, 0, len(obs.CI.FailedChecks))
	for i := range obs.CI.FailedChecks {
		tail := tailsByName[obs.CI.FailedChecks[i].Name]
		if tail == "" {
			return false
		}
		obs.CI.FailedChecks[i].LogTail = tail
		tails = append(tails, tail)
	}
	for i := range obs.CI.Checks {
		if tail := tailsByName[obs.CI.Checks[i].Name]; tail != "" {
			obs.CI.Checks[i].LogTail = tail
		}
	}
	obs.CI.FailureLogTail = strings.Join(tails, "\n---\n")
	return true
}

func (o *Observer) refreshReviews(ctx context.Context, subjects map[string]*subject, observations map[string]ports.SCMObservation, subjectsByPR map[string]*subject, reviewModes map[string]ports.ReviewWriteMode, localOnlyObservations, reviewStale map[string]bool, now time.Time) {
	// Phase 1 — decide which open PRs need a review refresh. Fetching is
	// deferred to phase 2 so batch-capable providers can carry the whole set
	// in one round trip instead of one request per PR.
	type pendingReview struct {
		pkey   string
		s      *subject
		obs    ports.SCMObservation
		hasObs bool
	}
	var pending []pendingReview
	for _, s := range subjects {
		if !s.hasPR || s.known.Number <= 0 {
			continue
		}
		if s.known.Merged || s.known.Closed {
			continue
		}
		pkey := keyForTrackedPR(s.known, s.repo)
		obs, hasObs := observations[pkey]
		if !hasObs && o.staleSnapshotPending(s.known.URL) {
			// A review-only observation cannot re-establish failed PR/CI readiness.
			continue
		}
		decision := string(s.known.Review)
		if hasObs && obs.Review.Decision != "" {
			decision = obs.Review.Decision
		}
		updatedAtProvider := obs.PR.UpdatedAtProvider
		if o.inRateLimitCooldown(now, s.repo.Provider) {
			continue
		}
		if !o.needsReviewRefresh(pkey, s.known, decision, hasObs, updatedAtProvider, now) &&
			!o.unresolvedThreadsDue(ctx, pkey, s.known, now) {
			continue
		}
		pending = append(pending, pendingReview{pkey: pkey, s: s, obs: obs, hasObs: hasObs})
	}
	if len(pending) == 0 {
		return
	}
	refs := make([]ports.SCMPRRef, len(pending))
	for i, p := range pending {
		refs[i] = ports.SCMPRRef{Repo: p.s.repo, Number: p.s.known.Number, URL: p.s.known.URL}
	}
	results := o.fetchReviewObservations(ctx, refs)
	for i, p := range pending {
		review := results[i]
		if review.Error != nil {
			o.logger.Error("scm observer: review refresh failed", "pr", p.s.known.URL, "err", review.Error)
			if cooldown, ok := rateLimitCooldown(now, review.Error); ok {
				o.setRateLimitCooldown(now, p.s.repo.Provider, cooldown)
			}
			o.cacheMarkReviewRefreshFailed(p.pkey)
			if p.hasObs {
				obs := p.obs
				obs.Review.Decision = string(p.s.known.Review)
				obs.Review.Threads = nil
				observations[p.pkey] = obs
				subjectsByPR[p.pkey] = p.s
				reviewStale[p.pkey] = true
			}
			continue
		}
		obs := p.obs
		if !p.hasObs {
			checks, err := o.store.ListChecks(ctx, p.s.known.URL)
			if err != nil {
				o.logger.Error("scm observer: list local checks for review-only refresh failed", "pr", p.s.known.URL, "err", err)
			}
			obs = observationFromLocal(p.s.repo, p.s.known, checks)
			localOnlyObservations[p.pkey] = true
		}
		// Precedence guard: don't let FetchReviewThreads downgrade a higher-
		// priority decision that was set by the fast-path. Only overwrite when
		// the fetched decision has equal or higher priority. Threads, summaries,
		// and the partial flag are always adopted regardless of the guard.
		if review.Decision != "" && reviewDecisionPriority(domain.ReviewDecision(review.Decision)) >= reviewDecisionPriority(domain.ReviewDecision(obs.Review.Decision)) {
			obs.Review.Decision = review.Decision
		}
		// The fast aggregate may win the precedence rule even when the full
		// review fetch disagrees. That composite is not a review-watch proof.
		obs.Review.CurrentPRHeadObserved = p.hasObs && !review.Partial && review.Decision != "" && review.Decision == obs.Review.Decision
		obs.Review.Reviews = review.Reviews
		obs.Review.Threads = review.Threads
		obs.Review.Partial = review.Partial
		obs.ObservedAt = now
		observations[p.pkey] = obs
		subjectsByPR[p.pkey] = p.s
		if review.Partial {
			reviewModes[p.pkey] = ports.ReviewWriteMerge
		} else {
			reviewModes[p.pkey] = ports.ReviewWriteReplace
		}
		cacheDelete(o.Cache.ReviewRefreshFailed, &o.Cache.reviewFailedOrder, p.pkey)
	}
}

// fetchReviewObservations fetches review facts for refs, batching through
// providers that implement ReviewThreadsBatcher and falling back to per-ref
// calls otherwise. Results are aligned with refs; a failed ref carries its
// error in SCMReviewObservation.Error.
func (o *Observer) fetchReviewObservations(ctx context.Context, refs []ports.SCMPRRef) []ports.SCMReviewObservation {
	out := make([]ports.SCMReviewObservation, len(refs))
	if batcher, ok := o.provider.(ReviewThreadsBatcher); ok {
		for start := 0; start < len(refs); start += BatchSize {
			end := min(start+BatchSize, len(refs))
			started := time.Now()
			batch, err := batcher.FetchReviewThreadsBatch(ctx, refs[start:end])
			o.logProviderRequest("fetch_review_threads_batch", repoNames(refs[start:end]), started, err)
			if err != nil {
				for i := start; i < end; i++ {
					out[i] = ports.SCMReviewObservation{Error: err}
				}
				continue
			}
			if len(batch) != end-start {
				// Positional alignment is the batch contract; a short answer
				// cannot be attributed to refs, so fail the whole chunk closed.
				for i := start; i < end; i++ {
					if i-start >= len(batch) {
						out[i] = ports.SCMReviewObservation{Error: fmt.Errorf("review batch returned %d of %d results", len(batch), end-start)}
					} else {
						out[i] = batch[i-start]
					}
				}
				continue
			}
			copy(out[start:end], batch)
		}
		return out
	}
	for i, ref := range refs {
		started := time.Now()
		review, err := o.provider.FetchReviewThreads(ctx, ref)
		o.logProviderRequest("fetch_review_threads", repoFullName(ref.Repo), started, err)
		if err != nil {
			out[i] = ports.SCMReviewObservation{Error: err}
			continue
		}
		out[i] = review
	}
	return out
}

// reviewDecisionPriority returns a numeric priority for a review decision.
// Higher values represent more authoritative or blocking decisions. The guard
// in refreshReviews uses this to prevent FetchReviewThreads from downgrading a
// decision that was set by the fast-path (e.g. fetchSingleMR mapping
// detailed_merge_status=requested_changes to ReviewChangesRequest). The guard
// is cross-provider: it also protects GitHub PRs whose CHANGES_REQUESTED status
// was mapped to ReviewChangesRequest in the fast path.
func reviewDecisionPriority(d domain.ReviewDecision) int {
	switch d {
	case domain.ReviewChangesRequest:
		return 3
	case domain.ReviewRequired:
		return 2
	case domain.ReviewApproved:
		return 1
	default:
		return 0
	}
}

func (o *Observer) needsReviewRefresh(key string, local domain.PullRequest, decision string, hasObs bool, updatedAtProvider, now time.Time) bool {
	if o.Cache.ReviewRefreshFailed[key] {
		return true
	}
	if local.ReviewHash == "" {
		return true
	}
	if local.ReviewObservedAt.IsZero() {
		return true
	}
	if decision == string(domain.ReviewChangesRequest) {
		last := o.Cache.LastReviewPollAt[key]
		return last.IsZero() || now.Sub(last) >= o.reviewInterval
	}
	if hasObs && decision != string(local.Review) {
		return true
	}
	if local.ReviewHash != "" && string(local.Review) == string(domain.ReviewChangesRequest) && decision != string(domain.ReviewChangesRequest) {
		return true
	}
	if hasObs && !updatedAtProvider.IsZero() && updatedAtProvider.After(local.ReviewObservedAt) {
		return true
	}
	return false
}

// unresolvedThreadsDue is the fallback for a quiet open PR that still has
// unresolved threads locally. A new process uses the persisted read time;
// within one process even an unchanged successful read advances the cache.
func (o *Observer) unresolvedThreadsDue(ctx context.Context, key string, local domain.PullRequest, now time.Time) bool {
	if local.URL == "" {
		return false
	}
	last := o.Cache.LastReviewPollAt[key]
	if local.ReviewObservedAt.After(last) {
		last = local.ReviewObservedAt
	}
	if !last.IsZero() && now.Sub(last) < DefaultUnresolvedThreadRecheckInterval {
		return false
	}
	threads, err := o.store.ListPRReviewThreads(ctx, local.URL)
	if err != nil {
		o.logger.Warn("scm observer: list stored review threads failed", "pr", local.URL, "err", err)
		return false
	}
	for _, thread := range threads {
		if !thread.Resolved {
			return true
		}
	}
	return false
}

func (o *Observer) prepareForPersistence(obs ports.SCMObservation, local domain.PullRequest, opts persistenceOptions, now time.Time) ports.SCMObservation {
	// After a force-push GitHub recomputes mergeability asynchronously and
	// serves the value cached for the previous head in the meantime. A
	// CONFLICTING verdict observed against a head the local row has never seen
	// may be that stale cache, so demote it to unknown for this tick; the next
	// observation of the same head is a settled provider answer and is
	// trusted as-is. A real conflict therefore surfaces one poll late instead
	// of a phantom one latching until the row freezes.
	if obs.Mergeability.State == string(domain.MergeConflicting) &&
		local.HeadSHA != "" && obs.PR.HeadSHA != "" && obs.PR.HeadSHA != local.HeadSHA {
		obs.Mergeability = ports.SCMMergeabilityObservation{State: string(domain.MergeUnknown)}
	}
	metadataHash := metadataSemanticHash(obs)
	if opts.preserveLocalMetadataHash {
		metadataHash = local.MetadataHash
	}
	ciHash := ciSemanticHash(obs.CI)
	if opts.preserveLocalCIHash {
		ciHash = local.CIHash
	}
	reviewHash := local.ReviewHash
	if !opts.preserveLocalReviewHash && (opts.reviewFetched || local.ReviewHash == "" || obs.Review.Decision != string(local.Review)) {
		reviewHash = reviewSemanticHash(obs.Review)
	}
	obs.Changed = ports.SCMChanged{
		Metadata: metadataHash != local.MetadataHash,
		CI:       ciHash != local.CIHash,
		Review:   reviewHash != local.ReviewHash,
	}
	// A successful fetch that changes completeness (partial <-> full) must
	// persist even when the provider content is unchanged: rows upgraded by the
	// conservative review_partial default start uncertain, and without this a
	// content-hash match would skip the write and keep the exact count hidden
	// forever.
	if opts.reviewFetched && obs.Review.Partial != local.ReviewPartial {
		obs.Changed.Review = true
	}
	obs.PR.State = firstNonEmpty(obs.PR.State, normalizePRState(obs.PR.Draft, obs.PR.Merged, obs.PR.Closed))
	obs.ObservedAt = firstTime(obs.ObservedAt, now)
	return obs
}

func domainFromObservation(sessionID domain.SessionID, sessionRecord domain.SessionRecord, obs ports.SCMObservation, local domain.PullRequest, opts persistenceOptions, now time.Time) (domain.PullRequest, []domain.PullRequestCheck, []domain.PullRequestReview, []domain.PullRequestReviewThread, []domain.PullRequestComment) {
	metadataHash := metadataSemanticHash(obs)
	if opts.preserveLocalMetadataHash {
		metadataHash = local.MetadataHash
	}
	ciHash := ciSemanticHash(obs.CI)
	if opts.preserveLocalCIHash {
		ciHash = local.CIHash
	}
	reviewHash := reviewSemanticHash(obs.Review)
	reviewDecision := domain.ReviewDecision(firstNonEmpty(obs.Review.Decision, string(domain.ReviewNone)))
	if opts.preserveLocalReviewDecision {
		reviewDecision = local.Review
	}
	if opts.preserveLocalReviewHash {
		reviewHash = local.ReviewHash
	} else if !opts.reviewFetched && local.ReviewHash != "" && reviewDecision == local.Review {
		reviewHash = local.ReviewHash
	}
	observedAt := obs.ObservedAt
	if !obs.Changed.Metadata && !obs.Changed.CI && !local.ObservedAt.IsZero() {
		observedAt = local.ObservedAt
	}
	ciObservedAt := local.CIObservedAt
	if obs.Changed.CI || ciObservedAt.IsZero() {
		ciObservedAt = obs.ObservedAt
	}
	ciPendingSince := local.CIPendingSince
	if obs.PR.HeadSHA != "" && local.HeadSHA != "" && obs.PR.HeadSHA != local.HeadSHA {
		ciPendingSince = time.Time{}
	}
	if opts.ciFetched {
		switch domain.CIState(obs.CI.Summary) {
		case domain.CIPending:
			if ciPendingSince.IsZero() {
				ciPendingSince = obs.ObservedAt
			}
		case domain.CIUnknown, "":
		default:
			ciPendingSince = time.Time{}
		}
	}
	// Only a successful review-thread fetch establishes a review observation:
	// a metadata/CI-only pass (or a failed review fetch in preserve mode) must
	// not manufacture one, or a never-fetched review storage would look
	// complete to the summary gate and publish a known-looking zero.
	reviewObservedAt := local.ReviewObservedAt
	if opts.reviewFetched {
		reviewObservedAt = obs.ObservedAt
	}
	// Partial-ness follows the last fetched review observation; when this pass
	// did not fetch reviews, keep the local record so the summary layer can
	// keep treating stored thread rows as a partial view.
	reviewPartial := local.ReviewPartial
	if opts.reviewFetched {
		reviewPartial = obs.Review.Partial
	}
	pr := domain.PullRequest{
		URL:                      firstNonEmpty(obs.PR.URL, obs.PR.HTMLURL),
		URLAlias:                 obs.PR.URLAlias,
		SessionID:                sessionID,
		Number:                   obs.PR.Number,
		Draft:                    obs.PR.Draft,
		Merged:                   obs.PR.Merged,
		Closed:                   obs.PR.Closed,
		CI:                       domain.CIState(firstNonEmpty(obs.CI.Summary, string(domain.CIUnknown))),
		Review:                   reviewDecision,
		Mergeability:             domain.Mergeability(firstNonEmpty(obs.Mergeability.State, string(domain.MergeUnknown))),
		UpdatedAt:                now,
		Provider:                 obs.Provider,
		Host:                     obs.Host,
		Repo:                     obs.Repo,
		ProviderID:               obs.PR.ProviderID,
		SourceBranch:             obs.PR.SourceBranch,
		TargetBranch:             obs.PR.TargetBranch,
		HeadSHA:                  obs.PR.HeadSHA,
		Title:                    obs.PR.Title,
		Additions:                obs.PR.Additions,
		Deletions:                obs.PR.Deletions,
		ChangedFiles:             obs.PR.ChangedFiles,
		Author:                   obs.PR.Author,
		AuthorAvatarURL:          obs.PR.AuthorAvatarURL,
		BaseSHA:                  obs.PR.BaseSHA,
		MergeCommitSHA:           obs.PR.MergeCommitSHA,
		MergedBy:                 obs.PR.MergedBy,
		ProviderState:            obs.PR.ProviderState,
		ProviderMergeable:        obs.PR.ProviderMergeable,
		ProviderMergeStateStatus: obs.PR.ProviderMergeStateStatus,
		HTMLURL:                  obs.PR.HTMLURL,
		CreatedAtProvider:        obs.PR.CreatedAtProvider,
		UpdatedAtProvider:        obs.PR.UpdatedAtProvider,
		MergedAtProvider:         obs.PR.MergedAtProvider,
		ClosedAtProvider:         obs.PR.ClosedAtProvider,
		MetadataHash:             metadataHash,
		CIHash:                   ciHash,
		ReviewHash:               reviewHash,
		ObservedAt:               observedAt,
		CIPendingSince:           ciPendingSince,
		CIObservedAt:             ciObservedAt,
		ReviewObservedAt:         reviewObservedAt,
		ReviewPartial:            reviewPartial,
	}
	checks := make([]domain.PullRequestCheck, 0, len(obs.CI.Checks))
	for _, ch := range obs.CI.Checks {
		checks = append(checks, domain.PullRequestCheck{Name: ch.Name, CommitHash: obs.CI.HeadSHA, Status: domain.PRCheckStatus(ch.Status), Conclusion: ch.Conclusion, URL: ch.URL, Details: ch.ProviderID, LogTail: ch.LogTail, CreatedAt: now})
	}
	reviews := make([]domain.PullRequestReview, 0, len(obs.Review.Reviews))
	for _, review := range obs.Review.Reviews {
		reviews = append(reviews, domain.PullRequestReview{
			ID:               review.ID,
			Author:           review.Author,
			State:            domain.ReviewDecision(firstNonEmpty(review.State, string(domain.ReviewNone))),
			URL:              review.URL,
			Body:             review.Body,
			IsBot:            review.IsBot,
			TargetSHA:        review.TargetSHA,
			SubmittedAt:      firstTime(review.SubmittedAt, now),
			AutoInjectReview: sessionRecord.AutoInjectReview,
		})
	}
	threads := make([]domain.PullRequestReviewThread, 0, len(obs.Review.Threads))
	commentCount := 0
	for _, th := range obs.Review.Threads {
		commentCount += len(th.Comments)
	}
	comments := make([]domain.PullRequestComment, 0, commentCount)
	for _, th := range obs.Review.Threads {
		threads = append(threads, domain.PullRequestReviewThread{ThreadID: th.ID, Path: th.Path, Line: th.Line, Outdated: th.Outdated, Resolved: th.Resolved, IsBot: th.IsBot, SemanticHash: threadSemanticHash(th), UpdatedAt: now})
		for _, c := range th.Comments {
			comments = append(comments, domain.PullRequestComment{ThreadID: th.ID, ReviewID: c.ReviewID, ID: c.ID, Author: c.Author, File: th.Path, Line: th.Line, Body: c.Body, URL: c.URL, Resolved: th.Resolved, IsBot: c.IsBot, CreatedAt: now, AutoInjectReview: sessionRecord.AutoInjectReview})
		}
	}
	return pr, checks, reviews, threads, comments
}

func observationFromLocal(repo ports.SCMRepo, pr domain.PullRequest, checks []domain.PullRequestCheck) ports.SCMObservation {
	return ports.SCMObservation{
		Fetched:      true,
		Provider:     firstNonEmpty(pr.Provider, repo.Provider),
		Host:         firstNonEmpty(pr.Host, repo.Host),
		Repo:         firstNonEmpty(pr.Repo, repoFullName(repo)),
		PR:           ports.SCMPRObservation{URL: pr.URL, Number: pr.Number, State: normalizePRState(pr.Draft, pr.Merged, pr.Closed), Draft: pr.Draft, Merged: pr.Merged, Closed: pr.Closed, SourceBranch: pr.SourceBranch, TargetBranch: pr.TargetBranch, HeadSHA: pr.HeadSHA, Title: pr.Title, Additions: pr.Additions, Deletions: pr.Deletions, ChangedFiles: pr.ChangedFiles, Author: pr.Author, AuthorAvatarURL: pr.AuthorAvatarURL, BaseSHA: pr.BaseSHA, MergeCommitSHA: pr.MergeCommitSHA, ProviderState: pr.ProviderState, ProviderMergeable: pr.ProviderMergeable, ProviderMergeStateStatus: pr.ProviderMergeStateStatus, HTMLURL: pr.HTMLURL, CreatedAtProvider: pr.CreatedAtProvider, UpdatedAtProvider: pr.UpdatedAtProvider, MergedAtProvider: pr.MergedAtProvider, ClosedAtProvider: pr.ClosedAtProvider},
		CI:           ciObservationFromLocal(pr, checks),
		Review:       ports.SCMReviewObservation{Decision: string(pr.Review)},
		Mergeability: mergeabilityObservationFromLocal(pr),
	}
}

func ciObservationFromLocal(pr domain.PullRequest, checks []domain.PullRequestCheck) ports.SCMCIObservation {
	ci := ports.SCMCIObservation{
		Summary:           firstNonEmpty(string(pr.CI), string(domain.CIUnknown)),
		HeadSHA:           pr.HeadSHA,
		FailedFingerprint: failedFingerprintFromCIHash(pr.CIHash),
	}
	tails := []string{}
	for _, ch := range checks {
		if pr.HeadSHA != "" && ch.CommitHash != "" && ch.CommitHash != pr.HeadSHA {
			continue
		}
		if ci.HeadSHA == "" {
			ci.HeadSHA = ch.CommitHash
		}
		check := ports.SCMCheckObservation{
			Name:       ch.Name,
			Status:     string(ch.Status),
			Conclusion: ch.Conclusion,
			URL:        ch.URL,
			LogTail:    ch.LogTail,
			ProviderID: ch.Details,
		}
		ci.Checks = append(ci.Checks, check)
		if ch.Status == domain.PRCheckFailed {
			ci.FailedChecks = append(ci.FailedChecks, check)
			if ch.LogTail != "" {
				tails = append(tails, ch.LogTail)
			}
		}
	}
	ci.FailureLogTail = strings.Join(tails, "\n---\n")
	return ci
}

func failedFingerprintFromCIHash(hash string) string {
	before, _, ok := strings.Cut(hash, ":")
	if !ok {
		return ""
	}
	return before
}

func mergeabilityObservationFromLocal(pr domain.PullRequest) ports.SCMMergeabilityObservation {
	// A merged PR has no mergeability; provider facts frozen in the row are
	// stale by definition (mirrors the github/gitlab derivation guards).
	if pr.Merged {
		return ports.SCMMergeabilityObservation{State: string(domain.MergeUnknown)}
	}
	out := mergeabilityFromProviderFacts(pr.ProviderMergeable, pr.ProviderMergeStateStatus, string(pr.CI), string(pr.Review), pr.Draft)
	// Concrete blockers derived from provider facts (a required review, a
	// draft, failing CI, conflicts) outrank the stored mergeability summary:
	// a metadata-only fetch recorded it without seeing review requirements, so
	// letting it overwrite a derived BLOCKED wiped the blockers and reported a
	// review-gated PR as mergeable -- see issue #272.
	if len(out.Blockers) == 0 && pr.Mergeability != "" {
		out.State = string(pr.Mergeability)
	}
	switch domain.Mergeability(out.State) {
	case domain.MergeMergeable:
		out.Mergeable = true
	case domain.MergeConflicting:
		out.Conflict = true
		if len(out.Blockers) == 0 {
			out.Blockers = append(out.Blockers, "conflicts")
		}
	case domain.MergeBlocked:
		if len(out.Blockers) == 0 {
			out.Blockers = mergeBlockersFromLocal(pr)
		}
	}
	return out
}

func mergeBlockersFromLocal(pr domain.PullRequest) []string {
	blockers := []string{}
	if pr.Draft {
		blockers = append(blockers, "draft")
	}
	if pr.CI == domain.CIFailing {
		blockers = append(blockers, "ci_failing")
	}
	switch pr.Review {
	case domain.ReviewChangesRequest:
		blockers = append(blockers, "changes_requested")
	case domain.ReviewRequired:
		blockers = append(blockers, "review_required")
	}
	if len(blockers) == 0 {
		blockers = append(blockers, "blocked_by_provider")
	}
	return blockers
}

func mergeabilityFromProviderFacts(providerMergeable, providerMergeState, ci, review string, draft bool) ports.SCMMergeabilityObservation {
	state := strings.ToUpper(strings.TrimSpace(providerMergeState))
	mergeable := strings.ToUpper(strings.TrimSpace(providerMergeable))
	out := ports.SCMMergeabilityObservation{State: string(domain.MergeUnknown)}
	addBlocker := func(b string) { out.Blockers = append(out.Blockers, b) }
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
	if state == "UNSTABLE" {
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

func chunks[T any](in []T, n int) [][]T {
	if n <= 0 || len(in) == 0 {
		return nil
	}
	out := make([][]T, 0, (len(in)+n-1)/n)
	for len(in) > 0 {
		end := n
		if len(in) < end {
			end = len(in)
		}
		out = append(out, in[:end])
		in = in[end:]
	}
	return out
}

func metadataSemanticHash(obs ports.SCMObservation) string {
	return stableHash(map[string]any{"provider": obs.Provider, "host": obs.Host, "repo": obs.Repo, "pr": obs.PR, "mergeability": obs.Mergeability})
}

func ciSemanticHash(ci ports.SCMCIObservation) string {
	h := stableHash(map[string]any{"summary": ci.Summary, "head": ci.HeadSHA, "checks": ci.Checks, "failed": ci.FailedChecks, "tail": ci.FailureLogTail})
	if ci.FailedFingerprint != "" {
		return ci.FailedFingerprint + ":" + h
	}
	return h
}

func reviewSemanticHash(review ports.SCMReviewObservation) string {
	type reviewHashPayload struct {
		Decision string
		Reviews  []ports.SCMReviewSummaryObservation
		Threads  []ports.SCMReviewThreadObservation
		Partial  bool `json:",omitempty"`
	}
	return stableHash(reviewHashPayload{Decision: review.Decision, Reviews: review.Reviews, Threads: review.Threads, Partial: review.Partial})
}

func threadSemanticHash(th ports.SCMReviewThreadObservation) string {
	return stableHash(th)
}

func stableHash(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(fmt.Sprintf("%#v", v))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// PR identity has one owner: the provider-native id (provider, host,
// provider_id), which survives repository renames and org transfers. Repo
// name, number, and URL are mutable display coordinates. Subjects and
// discovery dedupe key on identityPRKey when a provider id is known; the
// legacy name-based prKey remains only as a self-retiring fallback for rows
// that predate provider ids (their first successful fetch stamps one).
// Fetched observations are never re-keyed from their content at all — they
// are attributed positionally to the ref that requested them (see the
// Provider.FetchPullRequests contract). Repo-level state — list ETags, sync
// cursors, commit-check guards — deliberately stays name-keyed: listing
// genuinely is a per-name operation.
func identityPRKey(provider, host, providerID string) string {
	return strings.ToLower(strings.TrimSpace(provider)) + ":" +
		strings.ToLower(strings.TrimSpace(host)) + "@" + strings.TrimSpace(providerID)
}

// keyForTrackedPR returns the dispatch key a tracked PR registers under: the
// provider-native identity when the row carries one, else the legacy
// name-based key derived from the resolved repo.
func keyForTrackedPR(pr domain.PullRequest, repo ports.SCMRepo) string {
	if pr.Provider != "" && pr.Host != "" && pr.ProviderID != "" {
		return identityPRKey(pr.Provider, pr.Host, pr.ProviderID)
	}
	return prKey(repo, pr.Number)
}

func prKey(repo ports.SCMRepo, number int) string {
	base := repo.Provider + ":" + repo.Host + ":" + repoFullName(repo)
	if number <= 0 {
		return base
	}
	return base + "#" + fmt.Sprint(number)
}

func commitKey(repo ports.SCMRepo, sha string) string { return prKey(repo, 0) + "@" + sha }

func repoFullName(repo ports.SCMRepo) string {
	if repo.Repo != "" {
		return repo.Repo
	}
	return repo.Owner + "/" + repo.Name
}

type repoRename struct {
	name        string
	confirmedAt time.Time
}

// renameRecheckInterval bounds how long a recorded rename keeps the old name
// out of the scan. The old name is then listed again, which confirms the
// rename or, when the name now belongs to another repository, drops it.
const renameRecheckInterval = 10 * time.Minute

// recordRename stores the provider's current name for repo when its PR
// listing answers under another name, as a renamed or transferred
// repository's old name does. Each rename is written once per process. A
// listing that answers under a name drops any rename recorded from that name.
func (o *Observer) recordRename(ctx context.Context, repo ports.SCMRepo, pulls []ports.SCMPRObservation, now time.Time) {
	if len(pulls) == 0 || pulls[0].BaseRepo == "" {
		return
	}
	r := domain.RepositoryRename{
		Host:    strings.ToLower(repo.Host),
		OldName: strings.ToLower(repoFullName(repo)),
		Name:    strings.ToLower(pulls[0].BaseRepo),
	}
	key := r.Host + "/" + r.OldName
	delete(o.renames, r.Host+"/"+r.Name)
	if r.Name == r.OldName {
		return
	}
	if prev, ok := o.renames[key]; !ok || prev.name != r.Name {
		if err := o.store.RecordRepositoryRename(ctx, r); err != nil {
			o.logger.Warn("scm observer: record repository rename failed", "repo", key, "err", err)
			return
		}
	}
	if o.renames == nil {
		o.renames = map[string]repoRename{}
	}
	o.renames[key] = repoRename{name: r.Name, confirmedAt: now}
}

// skipRenamedRepos drops a session's scan repository whose recorded current
// name is another scan repository of the same session, so a checkout with
// remotes under both a repository's old and new names lists it once. The
// dropped repository's head names move to the kept one. Only renames
// confirmed within renameRecheckInterval apply.
func (o *Observer) skipRenamedRepos(repos []sessionRepo, now time.Time) []sessionRepo {
	if len(o.renames) == 0 {
		return repos
	}
	scanned := map[string]int{}
	for i, sr := range repos {
		scanned[string(sr.session.ID)+"\x00"+strings.ToLower(sr.repo.Host+"/"+repoFullName(sr.repo))] = i
	}
	next := make([]int, len(repos))
	for i, sr := range repos {
		next[i] = -1
		host := strings.ToLower(sr.repo.Host)
		rename, renamed := o.renames[host+"/"+strings.ToLower(repoFullName(sr.repo))]
		renamed = renamed && now.Sub(rename.confirmedAt) < renameRecheckInterval
		if kept, ok := scanned[string(sr.session.ID)+"\x00"+host+"/"+rename.name]; renamed && ok && kept != i {
			next[i] = kept
		}
	}
	for i, sr := range repos {
		kept := i
		for hops := 0; next[kept] >= 0 && hops < len(repos); hops++ {
			kept = next[kept]
		}
		if kept == i || next[kept] >= 0 {
			next[i] = -1
			continue
		}
		for head := range sr.headNames {
			repos[kept].headNames[head] = struct{}{}
		}
	}
	out := repos[:0]
	for i, sr := range repos {
		if next[i] < 0 {
			out = append(out, sr)
		}
	}
	return out
}

func ownerOf(full string) string {
	parts := strings.SplitN(full, "/", 2)
	if len(parts) == 2 {
		return parts[0]
	}
	return ""
}

func nameOf(full string) string {
	parts := strings.SplitN(full, "/", 2)
	if len(parts) == 2 {
		return parts[1]
	}
	return full
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstTime(a, b time.Time) time.Time {
	if !a.IsZero() {
		return a
	}
	return b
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

// resolveGitOriginURL runs `git -C path remote get-url origin` and returns the
// trimmed URL, or "" if the command fails (missing repo, no origin remote, etc).
// The observer uses this to backfill projects that were registered before
// project.Add resolved origin URLs at add time.
func resolveGitOriginURL(path string) string {
	out, err := aoprocess.Command("git", "-C", path, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitRemoteURLs(ctx context.Context, path string) []string {
	out, err := aoprocess.CommandContext(ctx, "git", "-C", path, "remote").Output()
	if err != nil {
		return nil
	}
	var urls []string
	seen := make(map[string]bool)
	for _, name := range strings.Fields(string(out)) {
		for _, options := range [][]string{{"--all"}, {"--push", "--all"}} {
			args := append([]string{"-C", path, "remote", "get-url"}, options...)
			args = append(args, name)
			output, err := aoprocess.CommandContext(ctx, "git", args...).Output()
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(output), "\n") {
				address := strings.TrimSpace(line)
				if address != "" && !seen[address] {
					seen[address] = true
					urls = append(urls, address)
				}
			}
		}
	}
	return urls
}

var gitRemoteURLsFunc = gitRemoteURLs

func scrubLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

// cacheSetString / cacheSetTime / cacheMarkReviewRefreshFailed are thin wrappers around the
// generic observe.CacheSet helper, kept on Observer so callers don't need to
// thread o.Cache.max through every invocation. The single shared
// implementation lives in the observe package.
func (o *Observer) cacheSetString(m map[string]string, order *[]string, key, value string) {
	observe.CacheSet(m, order, o.Cache.max, key, value)
}

func (o *Observer) cacheSetTime(m map[string]time.Time, order *[]string, key string, value time.Time) {
	observe.CacheSet(m, order, o.Cache.max, key, value)
}

func (o *Observer) cacheMarkReviewRefreshFailed(key string) {
	observe.CacheSet(o.Cache.ReviewRefreshFailed, &o.Cache.reviewFailedOrder, o.Cache.max, key, true)
}

func cacheDelete[V any](m map[string]V, order *[]string, key string) {
	observe.CacheDelete(m, order, key)
}

// inRateLimitCooldown reports whether the named provider is currently under a
// rate-limit cooldown. Provider key is the SCMRepo.Provider
// value (e.g. "gitlab", "github").
func (o *Observer) inRateLimitCooldown(now time.Time, providerKey string) bool {
	if o.rateLimitUntil == nil {
		return false
	}
	until, ok := o.rateLimitUntil[providerKey]
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	// Cooldown expired — clear the entry so it doesn't grow unboundedly.
	delete(o.rateLimitUntil, providerKey)
	return false
}

// setRateLimitCooldown records that providerKey should be skipped until now+d.
func (o *Observer) setRateLimitCooldown(now time.Time, providerKey string, d time.Duration) {
	if o.rateLimitUntil == nil {
		o.rateLimitUntil = map[string]time.Time{}
	}
	o.rateLimitUntil[providerKey] = now.Add(d)
}
