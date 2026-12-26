package review

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type standaloneStore interface {
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	SaveStandaloneReview(context.Context, domain.StandaloneReview) error
	ListStandaloneReviews(context.Context) ([]domain.StandaloneReview, error)
}

type standaloneQueue struct {
	ctx      context.Context
	store    standaloneStore
	source   ports.SCMReviewSource
	reviewer ports.SnapshotReviewer
	dir      string
	slots    chan struct{}
	mu       sync.Mutex
	active   map[string]bool
}

// WithStandalone connects the independent queue to the daemon lifetime and capacity.
func WithStandalone(ctx context.Context, store standaloneStore, source ports.SCMReviewSource, reviewer ports.SnapshotReviewer, dir string, capacity int) Option {
	return func(s *Service) {
		s.standalone = &standaloneQueue{ctx: ctx, store: store, source: source, reviewer: reviewer, dir: dir, slots: make(chan struct{}, max(1, capacity)), active: make(map[string]bool)}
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

func (q *standaloneQueue) target(ctx context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	pr, err := q.source.ReviewTarget(ctx, ref)
	if err != nil {
		return pr, fmt.Errorf("%w: %w", ErrInvalid, err)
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
		return nil, fmt.Errorf("%w: standalone review unavailable", ErrInvalid)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	jobs, err := q.store.ListStandaloneReviews(ctx)
	for i, j := range jobs {
		if !q.active[j.Run.ID] && (j.Phase == "running" || j.Phase == "queued" || j.Phase == "publishing") {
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

// RequestStandaloneWithProject optionally selects reviewer preferences from
// an existing project. It never uses the project's checkout or session.
func (s *Service) RequestStandaloneWithProject(ctx context.Context, raw, projectID string) (domain.StandaloneReview, error) {
	var job domain.StandaloneReview
	ref, err := standaloneRef(raw)
	if err != nil {
		return job, err
	}
	q := s.standalone
	if q == nil || q.reviewer == nil || s.publisher == nil {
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
	q.mu.Lock()
	defer q.mu.Unlock()
	jobs, err := q.store.ListStandaloneReviews(ctx)
	if err != nil {
		return job, err
	}
	for _, old := range jobs {
		if old.Run.PRURL != ref.URL {
			continue
		}
		if old.Run.TargetSHA == pr.HeadSHA && old.BaseSHA == pr.BaseSHA {
			if old.Model != cfg.Model || old.Effort != cfg.Effort {
				return job, fmt.Errorf("%w: this revision already has a review with different settings; inspect the saved job", ErrInvalid)
			}
			job = old
		} else if !q.active[old.Run.ID] && old.Phase != "superseded" {
			old.Phase = "superseded"
			if err := q.store.SaveStandaloneReview(ctx, old); err != nil {
				return job, err
			}
		}
	}
	if q.active[job.Run.ID] {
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
	if job.Run.Verdict == domain.VerdictNone {
		job.Run.Status = domain.ReviewRunRunning
	}
	if err := q.store.SaveStandaloneReview(ctx, job); err != nil {
		return job, err
	}
	q.active[job.Run.ID] = true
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
		job.Problem = err.Error()
		job.Phase = "blocked"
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

func (s *Service) executeStandalone(ctx context.Context, ref ports.SCMPRRef, j *domain.StandaloneReview) error {
	q := s.standalone
	run := &j.Run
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
		out, err := s.engine.ReviewSnapshot(ctx, q.reviewer, q.dir, *j, patch)
		if err != nil {
			return err
		}
		var result struct {
			Verdict  domain.ReviewVerdict
			Body     string
			Findings []domain.ReviewFinding
		}
		if err := json.Unmarshal(out, &result); err != nil {
			return fmt.Errorf("invalid reviewer response: %w", err)
		}
		if err := validateVerdict(result.Verdict, result.Body, result.Findings); err != nil {
			return err
		}
		if strings.TrimSpace(result.Body) == "" || (result.Verdict == domain.VerdictChangesRequested) != (len(result.Findings) > 0) {
			return fmt.Errorf("review requires a summary and findings consistent with the verdict")
		}
		run.Status, run.Verdict, run.Body, run.Findings = domain.ReviewRunComplete, result.Verdict, result.Body, result.Findings
		if run.Verdict == domain.VerdictChangesRequested {
			// Claims and reported URLs are transferable. Neither proves original
			// authorship or authority to resume a worker or cloud conversation.
			j.Routing = "blocked: no verified original session and acknowledged delivery route. Verify the original AO or cloud thread and send these findings there manually."
		}
		j.Phase = "publishing"
		if err := q.store.SaveStandaloneReview(ctx, *j); err != nil {
			return err
		}
	}
	if err := q.verify(ctx, ref, j); err != nil {
		return err
	}
	j.Phase = "complete"
	if run.PublishState == domain.ReviewPublishPublishing || run.PublishState == domain.ReviewPublishUncertain {
		return s.reconcileStandalone(ctx, ref, run)
	}
	j.Phase = "publishing"
	run.PublishState = domain.ReviewPublishPublishing
	run.PublishAttempts++
	if err := q.store.SaveStandaloneReview(ctx, *j); err != nil {
		return err
	}
	unknown := publishVerdict(ctx, s.publisher, ref, run, func(_ context.Context, r *domain.ReviewRun, state domain.ReviewRunPublishState, id string, provider domain.GithubReviewState, reason string) {
		r.PublishState, r.GithubReviewID, r.GithubReviewState, r.PublishError = state, id, provider, reason
	})
	j.Phase = "complete"
	if unknown {
		return s.reconcileStandalone(ctx, ref, run)
	}
	return nil
}

func (s *Service) reconcileStandalone(ctx context.Context, ref ports.SCMPRRef, run *domain.ReviewRun) error {
	run.PublishState = domain.ReviewPublishUncertain
	finder, ok := s.publisher.(ports.SCMReviewPublicationFinder)
	if !ok {
		return fmt.Errorf("publication lookup unavailable; check the PR before retrying")
	}
	result, found, err := finder.FindPublishedReview(ctx, ref, ports.SCMReviewPublicationLookup{BodyMarker: reviewPublishMarker(run)})
	if err != nil {
		return err
	}
	if !found || result.Comment {
		return fmt.Errorf("publication unconfirmed; inspect the PR and resubmit the URL to reconcile without reposting")
	}
	run.PublishState = domain.ReviewPublishPublished
	run.GithubReviewID = result.ReviewID
	run.PublishError = ""
	if state := domain.GithubReviewState(result.State); state.Valid() {
		run.GithubReviewState = state
	}
	return nil
}
