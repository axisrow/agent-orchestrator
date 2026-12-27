// Package reviewbot coordinates independent AO runs for one opt-in repository.
package reviewbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// Store checkpoints scheduling state together with the corresponding standalone runs.
type Store interface {
	LoadReviewBot(context.Context, string) ([]byte, error)
	SaveReviewBot(context.Context, string, []byte, []domain.StandaloneReview) error
	ListStandaloneReviews(context.Context) ([]domain.StandaloneReview, error)
}

// Reviewer evaluates an immutable comparison and previous findings without a worker.
type Reviewer interface {
	Preflight(context.Context) error
	Review(context.Context, *domain.StandaloneReview, string, func(context.Context, domain.StandaloneReview) error) error
}

// Executor verifies and contacts the original implementation session.
type Executor interface {
	// Resolve must require an original, revision-bound implementation receipt.
	Resolve(context.Context, bot.Target) (string, error)
	Deliver(context.Context, bot.Target, string, string, string) error
}

// Config contains the opt-in policy for one installation and repository.
type Config struct {
	Scope            bot.Scope
	Automatic        bool
	Publish          bool
	SkipLabels       []string
	DisabledCommands []string
}

// Service owns admission, scheduling and recovery for one configured scope.
type Service struct {
	cfg      Config
	store    Store
	broker   bot.Broker
	engine   Reviewer
	executor Executor
	now      func() time.Time
	mu       sync.Mutex
	active   string
	cancel   context.CancelFunc
	pollMu   sync.Mutex
}

type control struct {
	Paused      bool
	LastCommand int64
	LastAt      time.Time
}

type metadata struct {
	Submitted                                                                             *submission `json:",omitempty"`
	CanPublish                                                                            bool
	ContextHash                                                                           string
	Lookups, Deferrals                                                                    int
	LookupOnly                                                                            bool
	Target                                                                                bot.Target
	Mode, Model, Coverage, MergeBase, LaunchID, NodeID, ReviewURL, ExecutorID, DeliveryID string
	Due                                                                                   time.Time
	Fingerprints                                                                          []string
	Inline                                                                                []int
	Recheck                                                                               bool
}

type state struct {
	LastDelivery string
	ManualStreak int
	Controls     map[int]control
	Meta         map[string]metadata
	Jobs         []domain.StandaloneReview `json:"-"`
}

var (
	// ErrFull indicates that admission must wait for queue capacity.
	ErrFull = errors.New("review bot: waiting for queue capacity")
	// ErrDisabled reports an absent or invalid repository opt-in.
	ErrDisabled = errors.New("review bot: repository disabled")
	// ErrConflict protects a revision already reserved by another standalone run.
	ErrConflict = errors.New("review bot: revision belongs to an existing independent review")
	// ErrOwner prevents delivery without a verified original executor.
	ErrOwner = errors.New("review bot: no verified original executor")
	// ErrQuota defers review when no eligible subscription has verified capacity.
	ErrQuota = errors.New("review bot: no eligible subscription with verified quota")
	// ErrAuth indicates that the existing native sign-in is missing.
	ErrAuth = errors.New("review bot: sign in to the existing Claude Code coding plan in AO")
	// ErrIsolation blocks execution without the native standalone sandbox.
	ErrIsolation = errors.New("review bot: AO_STANDALONE_REVIEW_SANDBOX=bwrap and working isolation are required")
	// ErrRunner reports that the requested reviewer could not complete the run.
	ErrRunner = errors.New("review bot: native reviewer unavailable")
)

// New validates the policy and binds the scheduler to its storage and gateway.
func New(c Config, s Store, b bot.Broker, e Reviewer, x Executor) (*Service, error) {
	if !c.Scope.Valid() || s == nil || b == nil || e == nil {
		return nil, ErrDisabled
	}
	return &Service{cfg: c, store: s, broker: b, engine: e, executor: x, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *Service) load(ctx context.Context) (state, error) {
	st := state{Controls: map[int]control{}, Meta: map[string]metadata{}}
	raw, err := s.store.LoadReviewBot(ctx, s.cfg.Scope.Key())
	if err != nil {
		return st, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &st); err != nil {
			return st, err
		}
	}
	st.Jobs, err = s.store.ListStandaloneReviews(ctx)
	return st, err
}

func (s *Service) save(ctx context.Context, st state, changed ...domain.StandaloneReview) error {
	for i, j := range changed {
		m := st.Meta[j.Run.ID]
		changed[i].BotMode = m.Mode
		changed[i].BotModel = m.Model
		changed[i].BotCoverage = m.Coverage
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.store.SaveReviewBot(ctx, s.cfg.Scope.Key(), raw, changed)
}

func (s *Service) call(ctx context.Context, q bot.Request) (bot.Response, error) {
	q.Scope = s.cfg.Scope
	return s.broker.Call(ctx, q)
}

func (s *Service) current(ctx context.Context, n int) (bot.Target, error) {
	r, err := s.call(ctx, bot.Request{Op: "target", Target: bot.Target{Number: n}})
	if err != nil {
		return bot.Target{}, err
	}
	if !r.Target.Valid(s.cfg.Scope) || r.Target.Number != n {
		return bot.Target{}, bot.ErrDenied
	}
	for _, label := range r.Target.Labels {
		for _, skip := range s.cfg.SkipLabels {
			if strings.EqualFold(label, skip) {
				r.Target.Labels = append(r.Target.Labels, "skip-review")
			}
		}
	}
	return r.Target, nil
}

func (s *Service) accept(ctx context.Context, e bot.Event, t bot.Target) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load(ctx)
	if err != nil {
		return err
	}
	if e.Delivery != "" && st.LastDelivery == e.Delivery {
		return nil
	}
	if e.Delivery != "" {
		st.LastDelivery = e.Delivery
	}
	if e.CommentID > 0 {
		for _, disabled := range s.cfg.DisabledCommands {
			if e.Command == disabled {
				return s.save(ctx, st)
			}
		}
	}
	if e.Action == "ignore" {
		return s.save(ctx, st)
	}
	n := e.Number
	if n < 1 || !t.Valid(s.cfg.Scope) || n != t.Number {
		return bot.ErrDenied
	}
	c := st.Controls[n]
	if e.CommentID > 0 {
		if e.Created.IsZero() || e.Created.Before(c.LastAt) || e.Created.Equal(c.LastAt) && e.CommentID <= c.LastCommand {
			return s.save(ctx, st)
		}
		c.LastAt = e.Created
		c.LastCommand = e.CommentID
	}
	switch e.Command {
	case bot.Pause:
		c.Paused = true
	case bot.Resume:
		c.Paused = false
	case "", bot.Review, bot.Full, "cancel", "reconcile", "retry delivery":
	default:
		return bot.ErrDenied
	}
	st.Controls[n] = c
	manual := e.Command == bot.Review || e.Command == bot.Full
	url := s.cfg.Scope.URL(n)
	changed := []domain.StandaloneReview{}
	count := 0
	var job domain.StandaloneReview
	var cancelID string
	for _, j := range st.Jobs {
		if j.BotScope == s.cfg.Scope.Key() && j.Phase == "queued" {
			count++
		}
		if j.Run.PRURL != url {
			continue
		}
		same := j.Run.TargetSHA == t.Head && j.BaseSHA == t.Base
		if j.BotScope != s.cfg.Scope.Key() {
			if same && manual {
				return ErrConflict
			}
			if same {
				return s.save(ctx, st)
			}
			continue
		}
		m := st.Meta[j.Run.ID]
		if same && !m.Target.Same(t) {
			// A rename or fork identity change with the same SHA pair cannot mint
			// a second review or silently transfer delivery to another source.
			if j.Phase == "running" || j.Phase == "queued" || j.Phase == "publishing" || j.Phase == "routing" {
				j.Phase = "superseded"
				m.LaunchID = ""
				st.Meta[j.Run.ID] = m
				if err := s.save(ctx, st, j); err != nil {
					return err
				}
				if s.active == j.Run.ID && s.cancel != nil {
					s.cancel()
				}
			}
			if manual {
				return ErrConflict
			}
			return s.save(ctx, st)
		}
		if !same || !t.Eligible() || e.Command == "cancel" || e.Command == bot.Pause && j.Run.TriggerSource == domain.ReviewTriggerAuto {
			if j.Phase == "queued" || j.Phase == "running" || j.Phase == "publishing" || j.Phase == "routing" || j.Phase == "complete" || j.Phase == "shadow" || j.Phase == "blocked" {
				if same && t.Eligible() && (j.Phase == "complete" || j.Phase == "shadow" || j.Phase == "blocked") {
					continue
				}
				if j.Phase == "queued" {
					count--
				}
				j.Phase = "superseded"
				if same && t.Eligible() {
					j.Phase = "cancelled"
				}
				if j.Run.Verdict == domain.VerdictNone {
					j.Run.Status = domain.ReviewRunCancelled
				}
				if s.active == j.Run.ID {
					cancelID = j.Run.ID
				}
				m.LaunchID = ""
				st.Meta[j.Run.ID] = m
				changed = append(changed, j)
			}
			continue
		}
		job = j
	}
	commit := func() error {
		if err := s.save(ctx, st, changed...); err != nil {
			return err
		}
		if cancelID != "" && s.cancel != nil {
			s.cancel()
		}
		return nil
	}
	if !t.Eligible() || e.Command == bot.Pause || e.Command == "cancel" {
		return commit()
	}
	if !manual && e.Command != "reconcile" && e.Command != "retry delivery" && (!s.cfg.Automatic || c.Paused) {
		return commit()
	}
	if job.Run.ID == "" {
		if e.Command == "reconcile" || e.Command == "retry delivery" {
			return bot.ErrStale
		}
		job = domain.StandaloneReview{BotScope: s.cfg.Scope.Key(), BaseSHA: t.Base, Routing: "not required", Run: domain.ReviewRun{
			ID: uuid.NewString(), PRURL: url, TargetSHA: t.Head, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: s.now(), PublishState: domain.ReviewPublishPending, Status: domain.ReviewRunRunning}}
		st.Meta[job.Run.ID] = metadata{Target: t, Mode: "incremental"}
	} else {
		m := st.Meta[job.Run.ID]
		if job.Run.ID == s.active {
			return commit()
		}
		switch {
		case e.Command == "retry delivery":
			if job.Run.Verdict != domain.VerdictChangesRequested || job.Run.PublishState != domain.ReviewPublishPublished || job.Routing != "blocked" {
				return bot.ErrDenied
			}
		case e.Command == "reconcile":
			if job.Run.PublishState != domain.ReviewPublishPublishing && job.Run.PublishState != domain.ReviewPublishUncertain {
				return bot.ErrDenied
			}
		case e.Command == bot.Full && m.Mode == "incremental" && job.Phase == "complete" && job.Run.PublishState == domain.ReviewPublishPublished:
			m.Recheck = true
			st.Meta[job.Run.ID] = m
		case job.Run.PublishState == domain.ReviewPublishPublished || job.Phase == "shadow" && !s.cfg.Publish:
			return commit()
		case job.Phase == "superseded" && job.Run.Verdict == domain.VerdictNone:
			// A draft may become ready again at the same revision.
		case job.Phase == "queued" && !manual:
			return commit()
		case job.Phase != "queued" && !manual && e.Command != bot.Resume:
			return commit()
		case job.Phase == "blocked" && (job.Run.PublishState == domain.ReviewPublishFailed || job.Routing == "uncertain"):
			return commit()
		}
	}
	if job.Phase != "queued" && count >= 20 {
		return ErrFull
	}
	m := st.Meta[job.Run.ID]
	if job.Phase == "" || manual {
		m.CanPublish = s.cfg.Publish
	}
	m.LookupOnly = e.Command == "reconcile"
	if manual || m.LookupOnly {
		m.Lookups = 0
		m.Deferrals = 0
	}
	if m.LookupOnly || job.Run.PublishState == domain.ReviewPublishPublished || job.Run.PublishAttempts == 0 || m.Due.Before(s.now()) {
		m.Due = s.now()
	}
	if manual {
		job.Run.TriggerSource = domain.ReviewTriggerManual
	}
	if e.Command == bot.Full {
		m.Mode = "full"
	}
	if !manual && e.Command == "" {
		m.Due = m.Due.Add(30 * time.Second)
	}
	job.Phase = "queued"
	job.Problem = ""
	if job.Run.Verdict == domain.VerdictNone {
		job.Run.Status = domain.ReviewRunRunning
	}
	st.Meta[job.Run.ID] = m
	changed = append(changed, job)
	return commit()
}

func (s *Service) poll(ctx context.Context) error {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	for range 32 {
		r, err := s.call(ctx, bot.Request{Op: "next"})
		if err != nil {
			return err
		}
		if r.Event == nil {
			break
		}
		e := *r.Event
		var t bot.Target
		if e.Action != "ignore" {
			t, err = s.current(ctx, e.Number)
			if err != nil {
				return err
			}
		}
		if err = s.accept(ctx, e, t); err != nil && !errors.Is(err, ErrConflict) {
			return err
		}
		if _, err = s.call(ctx, bot.Request{Op: "ack", Delivery: e.Delivery}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) scan(ctx context.Context) error {
	if !s.cfg.Automatic {
		return nil
	}
	r, err := s.call(ctx, bot.Request{Op: "scan"})
	if err != nil {
		return err
	}
	for _, n := range r.Numbers {
		t, err := s.current(ctx, n)
		if err != nil {
			return err
		}
		if err := s.accept(ctx, bot.Event{Action: "scan", Number: n}, t); err != nil {
			return err
		}
	}
	return nil
}

// Run polls the gateway and processes eligible jobs until the daemon stops.
func (s *Service) Run(ctx context.Context) {
	go func() {
		nextScan := s.now().Add(10 * time.Minute)
		for ctx.Err() == nil {
			err := s.poll(ctx)
			if err == nil && !s.now().Before(nextScan) {
				err = s.scan(ctx)
				nextScan = s.now().Add(10 * time.Minute)
			}
			delay := 5 * time.Second
			if err != nil {
				delay = time.Minute
				slog.Warn("review bot inbox", "reason", reason(err))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
	for ctx.Err() == nil {
		worked, err := s.runOne(ctx)
		if err != nil {
			slog.Warn("review bot scheduler", "reason", reason(err))
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func reason(err error) string {
	for _, e := range []error{bot.ErrStale, bot.ErrRejected, bot.ErrDenied, bot.ErrRate, bot.ErrIncomplete, bot.ErrEvidence, ErrQuota, ErrAuth, ErrIsolation, ErrRunner, ErrOwner, ErrFull, ErrConflict, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return "review bot: unavailable or unconfirmed"
}

func (s *Service) claim(ctx context.Context) (domain.StandaloneReview, metadata, context.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var empty domain.StandaloneReview
	if s.active != "" {
		return empty, metadata{}, ctx, nil
	}
	st, err := s.load(ctx)
	if err != nil {
		return empty, metadata{}, ctx, err
	}
	var ready []domain.StandaloneReview
	for _, j := range st.Jobs {
		if j.BotScope != s.cfg.Scope.Key() {
			continue
		}
		if !s.cfg.Automatic && j.Run.TriggerSource == domain.ReviewTriggerAuto {
			continue
		}
		m, ok := st.Meta[j.Run.ID]
		if !ok {
			return empty, metadata{}, ctx, fmt.Errorf("missing review bot metadata")
		}
		switch j.Phase {
		case "queued", "running", "publishing", "routing":
			if !s.now().Before(m.Due) {
				ready = append(ready, j)
			}
		}
	}
	if len(ready) == 0 {
		return empty, metadata{}, ctx, nil
	}
	sort.SliceStable(ready, func(i, j int) bool {
		a, b := ready[i].Run, ready[j].Run
		if a.TriggerSource != b.TriggerSource {
			return (a.TriggerSource == domain.ReviewTriggerManual) == (st.ManualStreak < 3)
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	j := ready[0]
	if j.Run.TriggerSource == domain.ReviewTriggerManual {
		st.ManualStreak++
	} else {
		st.ManualStreak = 0
	}
	m := st.Meta[j.Run.ID]
	if !m.Target.Valid(s.cfg.Scope) || !strings.EqualFold(j.Run.PRURL, s.cfg.Scope.URL(m.Target.Number)) || j.Run.TargetSHA != m.Target.Head || j.BaseSHA != m.Target.Base {
		return empty, m, ctx, bot.ErrDenied
	}
	m.LaunchID = uuid.NewString()
	st.Meta[j.Run.ID] = m
	j.Phase = "running"
	j.Problem = ""
	if j.Run.Verdict == domain.VerdictNone {
		j.Run.Status = domain.ReviewRunRunning
	}
	if err := s.save(ctx, st, j); err != nil {
		return empty, m, ctx, err
	}
	s.active = j.Run.ID
	child, cancel := context.WithTimeout(ctx, 15*time.Minute)
	s.cancel = cancel
	return j, m, child, nil
}

// saveAttempt fences every async result by launch ID. An event that
// superseded a running revision has already cleared its launch.
func (s *Service) saveAttempt(ctx context.Context, j domain.StandaloneReview, m metadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load(ctx)
	if err != nil {
		return err
	}
	if s.active != j.Run.ID {
		return bot.ErrStale
	}
	if token := st.Meta[j.Run.ID].LaunchID; token != m.LaunchID {
		// Cancellation invalidates the claim before StopStandalone finishes.
		// Only the active run can own the private handle. Release it after
		// confirmed teardown without restoring any superseded state or verdict.
		if token == "" && j.LaunchID == "" && j.HandleID == "" {
			for _, current := range st.Jobs {
				if current.Run.ID == j.Run.ID && current.BotScope == j.BotScope && current.LaunchID != "" {
					current.LaunchID, current.HandleID = "", ""
					if err := s.save(ctx, st, current); err != nil {
						return err
					}
					break
				}
			}
		}
		return bot.ErrStale
	}
	st.Meta[j.Run.ID] = m
	return s.save(ctx, st, j)
}
