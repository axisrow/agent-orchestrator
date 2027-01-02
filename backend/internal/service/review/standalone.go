package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type standaloneStore interface {
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	SaveStandaloneReview(context.Context, domain.StandaloneReview) error
	ListStandaloneReviews(context.Context) ([]domain.StandaloneReview, error)
}

type standaloneRunner interface {
	PreflightStandalone(context.Context, string) error
	RunStandalone(context.Context, string, domain.StandaloneReview, string, func(string) error, <-chan struct{}) (reviewcore.LaunchResult, error)
	StopStandalone(context.Context, string, string, *reviewcore.LaunchResult) error
}

type standaloneQueue struct {
	ctx       context.Context
	runner    standaloneRunner
	store     standaloneStore
	source    ports.SCMReviewSource
	publisher ports.SCMReviewPublisher
	dir       string
	slots     chan struct{}
	mu        sync.Mutex
	active    map[string]*standaloneAttempt
}

// The queue mutex protects submission and teardown. Only the goroutine
// holding the capacity slot publishes a recorded verdict.
type standaloneAttempt struct {
	job       domain.StandaloneReview
	submitted chan struct{}
	save      func(context.Context, domain.StandaloneReview) error
}

// WithStandalone connects the independent queue to the daemon lifetime and capacity.
func WithStandalone(ctx context.Context, store standaloneStore, source ports.SCMReviewSource, dir string, capacity int, publisher ...ports.SCMReviewPublisher) Option {
	return func(s *Service) {
		s.standalone = &standaloneQueue{ctx: ctx, runner: s.engine, store: store, source: source, dir: dir, slots: make(chan struct{}, max(1, capacity)), active: make(map[string]*standaloneAttempt)}
		if len(publisher) == 1 {
			s.standalone.publisher = publisher[0]
		}
		// The daemon holds the data-directory lock. A saved attempt predates
		// this process and cannot submit to it or be reused for a retry.
		jobs, err := store.ListStandaloneReviews(ctx)
		if err != nil {
			slog.Error("list interrupted standalone reviews", "error", err)
			return
		}
		for _, job := range jobs {
			if job.LaunchID == "" {
				continue
			}
			if err := s.stopStandalone(&job, nil); err != nil {
				slog.Error("clean up interrupted standalone reviewer", "run", job.Run.ID, "error", err)
				continue
			}
			if err := store.SaveStandaloneReview(ctx, job); err != nil {
				slog.Error("save interrupted standalone review", "run", job.Run.ID, "error", err)
			}
		}
	}
}

var commitID = regexp.MustCompile(`^[a-f0-9]{40}$`)

func standaloneRef(raw string) (ports.SCMPRRef, error) {
	ref, err := domain.ParseStandaloneReviewURL(raw)
	if err != nil {
		return ports.SCMPRRef{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return reviewRequestRef(domain.PullRequest{URL: ref.URL, Number: ref.Number, Repo: ref.Repository})
}

// The ordinary standalone path can have a stricter SCM route than the shared
// worker/pilot publisher. Existing injected test and legacy wiring use s.publisher.
func (s *Service) standalonePublisher() ports.SCMReviewPublisher {
	if s.standalone != nil && s.standalone.publisher != nil {
		return s.standalone.publisher
	}
	return s.publisher
}

func standaloneSettingsMatch(job domain.StandaloneReview, cfg domain.AgentConfig) bool {
	return job.Model == cfg.Model && job.Effort == cfg.Effort
}

func (q *standaloneQueue) target(ctx context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	pr, err := q.source.ReviewTarget(ctx, ref)
	if err != nil {
		return pr, err
	}
	if !commitID.MatchString(pr.HeadSHA) || !commitID.MatchString(pr.BaseSHA) || pr.Closed || pr.Merged || pr.Number != ref.Number || !strings.EqualFold(pr.URL, ref.URL) {
		return pr, fmt.Errorf("%w: unverified PR identity or revision", ErrInvalid)
	}
	return pr, nil
}

// ListStandalone distinguishes interrupted jobs from in-process work.
func (s *Service) ListStandalone(ctx context.Context) ([]domain.StandaloneReview, error) {
	q := s.standalone
	if q == nil {
		if s.independent != nil && s.independent.store != nil {
			return s.independent.store.ListStandaloneReviews(ctx)
		}
		return nil, fmt.Errorf("%w: standalone review unavailable", ErrInvalid)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	jobs, err := q.store.ListStandaloneReviews(ctx)
	for i, j := range jobs {
		if j.BotScope == "" && q.active[j.Run.ID] == nil && (j.Phase == "running" || j.Phase == "queued" || j.Phase == "publishing") {
			jobs[i].Phase = "interrupted"
			jobs[i].Problem = "Submit the PR URL again to resume or reconcile this run."
		}
	}
	return jobs, err
}

// RequestStandalone reserves one immutable revision before starting any
// expensive work. The daemon owns the data-dir lock, SQLite enforces uniqueness
// across restarts. Re-requesting a saved verdict never invokes the model.
func (s *Service) RequestStandalone(ctx context.Context, raw string) (domain.StandaloneReview, error) {
	return s.RequestStandaloneWithProject(ctx, raw, "")
}

// RequestStandaloneWithProject selects preferences, never a project workspace or an ownership claim.
func (s *Service) RequestStandaloneWithProject(ctx context.Context, raw, projectID string) (domain.StandaloneReview, error) {
	var job domain.StandaloneReview
	ref, err := standaloneRef(raw)
	if err != nil {
		return job, err
	}
	if strings.HasPrefix(ref.URL, "https://github.com/"+bot.PilotRepository+"/pull/") {
		if projectID != "" {
			return job, fmt.Errorf("%w: independent pilot reviews do not accept project settings overrides", ErrInvalid)
		}
		if s.independent != nil {
			return s.BotCommand(ctx, raw, bot.Review)
		}
	}
	q := s.standalone
	if q == nil || s.engine == nil || s.standalonePublisher() == nil {
		return job, fmt.Errorf("%w: standalone reviewer unavailable", ErrInvalid)
	}
	cfg, err := q.standaloneSettings(ctx, ref, projectID)
	if err != nil {
		return job, err
	}
	pr, err := q.target(ctx, ref)
	if err != nil {
		return job, err
	}
	// A saved verdict or a live launch needs no new model credentials.
	// Run the native readiness probe outside the submission lock, then
	// re-read the queue under the lock before reserving this revision.
	snapshot, err := s.ListStandalone(ctx)
	if err != nil {
		return job, err
	}
	for _, old := range snapshot {
		if old.Run.PRURL == ref.URL && old.Run.TargetSHA == pr.HeadSHA && old.BaseSHA == pr.BaseSHA {
			if (old.BotScope != "" && projectID != "") || (old.BotScope == "" && !standaloneSettingsMatch(old, cfg)) {
				return job, fmt.Errorf("%w: this revision already has a review with different settings; inspect the saved job", ErrInvalid)
			}
		}
	}
	if !slices.ContainsFunc(snapshot, func(old domain.StandaloneReview) bool {
		return old.Run.PRURL == ref.URL && old.Run.TargetSHA == pr.HeadSHA && old.BaseSHA == pr.BaseSHA &&
			(old.Run.Verdict != domain.VerdictNone || old.Phase == "running" || old.Phase == "queued")
	}) {
		if err := q.runner.PreflightStandalone(ctx, q.dir); err != nil {
			return job, err
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	jobs, err := q.store.ListStandaloneReviews(ctx)
	if err != nil {
		return job, err
	}
	for _, old := range jobs {
		if old.Run.PRURL == ref.URL && old.Run.TargetSHA == pr.HeadSHA && old.BaseSHA == pr.BaseSHA &&
			((old.BotScope != "" && projectID != "") || (old.BotScope == "" && !standaloneSettingsMatch(old, cfg))) {
			return job, fmt.Errorf("%w: this revision already has a review with different settings; inspect the saved job", ErrInvalid)
		}
	}
	for _, old := range jobs {
		if old.Run.PRURL != ref.URL {
			continue
		}
		if old.BotScope != "" {
			if old.Run.TargetSHA == pr.HeadSHA && old.BaseSHA == pr.BaseSHA {
				if projectID != "" {
					return job, fmt.Errorf("%w: independent pilot reviews do not accept project settings overrides", ErrInvalid)
				}
				return old, nil
			}
			continue
		}
		if old.Run.TargetSHA == pr.HeadSHA && old.BaseSHA == pr.BaseSHA {
			if !standaloneSettingsMatch(old, cfg) {
				return job, fmt.Errorf("%w: this revision already has a review with different settings; inspect the saved job", ErrInvalid)
			}
			job = old
		} else if q.active[old.Run.ID] == nil && old.Phase != "superseded" {
			old.Phase = "superseded"
			if err := q.store.SaveStandaloneReview(ctx, old); err != nil {
				return job, err
			}
		}
	}
	if q.active[job.Run.ID] != nil {
		return job, nil
	}
	if job.Run.PublishState == domain.ReviewPublishPublished {
		job.Phase = "complete"
		return job, q.store.SaveStandaloneReview(ctx, job)
	}
	if job.Run.ID == "" {
		job = domain.StandaloneReview{Model: cfg.Model, Effort: cfg.Effort, BaseSHA: pr.BaseSHA, Routing: "not required", Run: domain.ReviewRun{
			ID: uuid.NewString(), PRURL: ref.URL, TargetSHA: pr.HeadSHA, Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerManual, CreatedAt: time.Now().UTC(), PublishState: domain.ReviewPublishPending}}
	}
	job.Phase = "queued"
	job.Problem = ""
	job.Run.PublishError = ""
	if job.Run.Verdict == domain.VerdictNone {
		job.Run.Status = domain.ReviewRunRunning
	}
	if err := q.store.SaveStandaloneReview(ctx, job); err != nil {
		return job, err
	}
	q.active[job.Run.ID] = &standaloneAttempt{}
	go s.runStandalone(ref, job)
	return job, nil
}

func (s *Service) runStandalone(ref ports.SCMPRRef, job domain.StandaloneReview) {
	q := s.standalone
	defer func() { q.mu.Lock(); delete(q.active, job.Run.ID); q.mu.Unlock() }()
	select {
	case q.slots <- struct{}{}:
		defer func() { <-q.slots }()
	case <-q.ctx.Done():
		return
	}
	ctx, cancel := context.WithTimeout(q.ctx, 15*time.Minute)
	defer cancel()
	err := s.executeStandalone(ctx, ref, &job)
	if err != nil {
		job.Phase = "blocked"
		// Publication failures already carry the actionable error on the run.
		if job.Run.PublishError == "" {
			job.Problem = err.Error()
		}
		if job.Run.Verdict == domain.VerdictNone {
			job.Run.Status = domain.ReviewRunFailed
		}
	}
	if err := q.store.SaveStandaloneReview(q.ctx, job); err != nil {
		slog.Error("save standalone review", "run", job.Run.ID, "error", err)
	}
}

func (q *standaloneQueue) verify(ctx context.Context, ref ports.SCMPRRef, job *domain.StandaloneReview) error {
	pr, err := q.target(ctx, ref)
	if err != nil {
		return err
	}
	if pr.HeadSHA != job.Run.TargetSHA || pr.BaseSHA != job.BaseSHA {
		return fmt.Errorf("head or base changed; request a new review for %s", ref.URL)
	}
	return nil
}

// SubmitStandalone accepts the result only from the current launch. The
// durable verdict precedes both acknowledgement and daemon-side publication.
func (s *Service) SubmitStandalone(ctx context.Context, launchID string, result SubmittedReview) (domain.ReviewRun, error) {
	q := s.standalone
	if q == nil || launchID == "" || result.RunID == "" || result.GithubReviewID != "" {
		return domain.ReviewRun{}, fmt.Errorf("%w: standalone launch and run required", ErrInvalid)
	}
	if err := validateVerdict(result.Verdict, result.Body, result.Findings); err != nil {
		return domain.ReviewRun{}, err
	}
	if strings.TrimSpace(result.Body) == "" || (result.Verdict == domain.VerdictChangesRequested) != (len(result.Findings) > 0) {
		return domain.ReviewRun{}, fmt.Errorf("%w: review requires a summary and findings consistent with the verdict", ErrInvalid)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	attempt := q.active[result.RunID]
	if attempt == nil || attempt.submitted == nil || attempt.job.LaunchID != launchID || q.ctx.Err() != nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: inactive standalone review launch", ErrInvalid)
	}
	job := attempt.job
	run := &job.Run
	if run.Verdict != domain.VerdictNone {
		if result.Verdict == run.Verdict && result.Body == run.Body && slices.Equal(result.Findings, run.Findings) {
			return *run, nil
		}
		return domain.ReviewRun{}, fmt.Errorf("%w: standalone verdict already recorded", ErrInvalid)
	}
	run.Status, run.Verdict, run.Body, run.Findings = domain.ReviewRunComplete, result.Verdict, result.Body, result.Findings
	if run.Verdict == domain.VerdictChangesRequested {
		// A transferable claim or reported PR URL cannot establish the
		// original implementer's identity or authorize resuming a session.
		job.Routing = "blocked: no verified original session and acknowledged delivery route. Verify the original AO or cloud thread and send these findings there manually."
	}
	job.Phase = "publishing"
	if err := attempt.save(ctx, job); err != nil {
		return domain.ReviewRun{}, err
	}
	attempt.job = job
	slog.InfoContext(ctx, "standalone review submit accepted", "run", run.ID)
	close(attempt.submitted)
	return *run, nil
}

func (s *Service) stopStandalone(job *domain.StandaloneReview, launch *reviewcore.LaunchResult) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.standalone.ctx), 10*time.Second)
	defer cancel()
	if launch == nil && job.HandleID != "" {
		launch = &reviewcore.LaunchResult{HandleID: job.HandleID}
	}
	if err := s.standalone.runner.StopStandalone(ctx, s.standalone.dir, job.LaunchID, launch); err != nil {
		return fmt.Errorf("clean up standalone reviewer: %w", err)
	}
	job.LaunchID, job.HandleID = "", ""
	return nil
}

func (s *Service) awaitStandalone(ctx context.Context, job *domain.StandaloneReview, patch string, save func(context.Context, domain.StandaloneReview) error) error {
	q := s.standalone
	job.LaunchID = uuid.NewString()
	if err := save(ctx, *job); err != nil {
		job.LaunchID = ""
		return err
	}
	attempt := &standaloneAttempt{job: *job, submitted: make(chan struct{}), save: save}
	q.mu.Lock()
	q.active[job.Run.ID] = attempt
	q.mu.Unlock()
	// Persist the actual backend handle before waiting. A direct PTY host
	// must not require a separate tmux installation to recover after restart.
	started := func(handle string) error {
		q.mu.Lock()
		defer q.mu.Unlock()
		attempt.job.HandleID = handle
		return save(ctx, attempt.job)
	}
	launch, err := q.runner.RunStandalone(ctx, q.dir, *job, patch, started, attempt.submitted)
	q.mu.Lock()
	attempt.submitted = nil
	*job = attempt.job
	q.mu.Unlock()
	// A successful submission is authoritative even when the process exits
	// or the daemon stops at the same instant.
	if job.Run.Verdict != domain.VerdictNone {
		err = nil
	}
	return errors.Join(err, s.stopStandalone(job, &launch))
}

func (s *Service) executeStandalone(ctx context.Context, ref ports.SCMPRRef, j *domain.StandaloneReview) error {
	q := s.standalone
	run := &j.Run
	if j.LaunchID != "" {
		if err := s.stopStandalone(j, nil); err != nil {
			return err
		}
	}
	if err := q.verify(ctx, ref, j); err != nil {
		return err
	}
	if run.Verdict == domain.VerdictNone {
		j.Phase = "running"
		if err := q.store.SaveStandaloneReview(ctx, *j); err != nil {
			return err
		}
		patch, err := q.source.ReviewPatch(ctx, ref, j.BaseSHA, run.TargetSHA)
		if err != nil {
			return err
		}
		if strings.TrimSpace(patch) == "" {
			return fmt.Errorf("empty review diff")
		}
		if err := s.awaitStandalone(ctx, j, patch, q.store.SaveStandaloneReview); err != nil {
			return err
		}
	}
	if err := q.verify(ctx, ref, j); err != nil {
		return err
	}
	body := standaloneComment(j)
	if run.PublishState == domain.ReviewPublishPublishing || run.PublishState == domain.ReviewPublishUncertain {
		return s.reconcileStandalone(ctx, ref, j, body)
	}
	j.Phase = "publishing"
	run.PublishState = domain.ReviewPublishPublishing
	run.PublishAttempts++
	if err := q.store.SaveStandaloneReview(ctx, *j); err != nil {
		return err
	}
	result, err := s.standalonePublisher().PublishReview(ctx, ports.SCMReviewPublishRequest{
		PR: ref, Body: body, ConversationComment: true,
	})
	if publishOutcomeUnknown(err) || (err == nil && result.CommentID == "") {
		return s.reconcileStandalone(ctx, ref, j, body)
	}
	if err != nil {
		run.PublishState, run.PublishError = domain.ReviewPublishFailed, err.Error()
		return err
	}
	recordStandaloneComment(j, result.CommentID)
	return nil
}

func standaloneComment(job *domain.StandaloneReview) string {
	run := &job.Run
	var b strings.Builder
	fmt.Fprintf(&b, "### AO Review — %s\n\nHead `%s` · Base `%s`\n\n%s", strings.ToUpper(string(run.Verdict)), run.TargetSHA, job.BaseSHA, run.Body)
	if len(run.Findings) > 0 {
		b.WriteString("\n\n**Findings**")
		writeFindings(&b, run.Findings)
	}
	fmt.Fprintf(&b, "\n\n%s", reviewPublishMarker(run))
	return b.String()
}

func recordStandaloneComment(job *domain.StandaloneReview, id string) {
	job.Phase = "complete"
	job.Run.PublishState, job.Run.PublishError = domain.ReviewPublishPublished, ""
	job.GithubCommentID = id
	// Link only to the verified PR, never to a URL from the review body.
	job.GithubCommentURL = job.Run.PRURL + "#issuecomment-" + id
}

func (s *Service) reconcileStandalone(ctx context.Context, ref ports.SCMPRRef, job *domain.StandaloneReview, body string) error {
	job.Run.PublishState = domain.ReviewPublishUncertain
	finder, ok := s.standalonePublisher().(ports.SCMReviewPublicationFinder)
	if !ok {
		return fmt.Errorf("publication lookup unavailable; check the PR before retrying")
	}
	result, found, err := finder.FindPublishedReview(ctx, ref, ports.SCMReviewPublicationLookup{
		BodyMarker: reviewPublishMarker(&job.Run), Body: body, OwnCommentOnly: true,
	})
	if err != nil {
		return err
	}
	if !found || !result.Comment || result.ReviewID == "" {
		return fmt.Errorf("PR comment unconfirmed; inspect the PR and resubmit the URL to check again without reposting")
	}
	recordStandaloneComment(job, result.ReviewID)
	return nil
}
