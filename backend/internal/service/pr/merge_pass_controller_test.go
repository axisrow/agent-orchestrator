package pr

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type automaticTestJournal struct {
	mu                      sync.Mutex
	pending                 *mergePassIntentRef
	reservations            int
	reserveErr              error
	commitBeforeError, lose bool
}

func (j *automaticTestJournal) Pending(context.Context, mergePassScope) (mergePassIntentRef, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pending == nil {
		return mergePassIntentRef{}, false, nil
	}
	return *j.pending, true, nil
}

func (j *automaticTestJournal) Reserve(_ context.Context, r mergePassReservation) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.reservations++
	if j.pending != nil || j.lose {
		return false, nil
	}
	if j.reserveErr != nil && !j.commitBeforeError {
		return false, j.reserveErr
	}
	i := r.Intent
	j.pending = &i
	return j.reserveErr == nil, j.reserveErr
}

func (j *automaticTestJournal) settle(intent mergePassIntentRef) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pending == nil || *j.pending != intent {
		return false
	}
	j.pending = nil
	return true
}

type automaticTestContextKey struct{}

type automaticTestFixture struct {
	mode                                    automaticMergeExecutionMode
	journal                                 *automaticTestJournal
	now                                     time.Time
	input                                   mergePassInput
	first, next                             mergePassCandidate
	observes, checks, fences, writes, reads atomic.Int32
	terminal                                atomic.Bool
	mergeError, readError                   error
	editObservation                         func(*automaticMergeSnapshot, int32)
	editCheck                               func(*domain.WorkflowCheckSet, int32)
	editFence                               func(*automaticMergeFenceProof, int32)
}

func newAutomaticTestFixture() *automaticTestFixture {
	in, first, next := mergePassFixture()
	return &automaticTestFixture{mode: automaticMergeExpectedHeadOnly, journal: &automaticTestJournal{}, now: in.Now, input: in, first: first, next: next}
}

func automaticTestSubject(r mergePassRevision) domain.WorkflowCheckSubject {
	n := "9"
	if r.Number == 2 {
		n = "2"
	}
	return domain.WorkflowCheckSubject{Provider: r.Scope.Provider, Host: r.Scope.Host, Repository: "fixture/repo",
		ProviderPRID: "pr-" + n, PRURL: "https://github.com/fixture/repo/pull/" + n,
		Number: r.Number, HeadSHA: r.Head, BaseSHA: r.Base, TargetBranch: r.Scope.TargetBranch}
}

func (f *automaticTestFixture) source(_ context.Context, _ mergePassScope, _ time.Time) (automaticMergeSnapshot, error) {
	n := f.observes.Add(1)
	in := f.input
	in.Candidates = append([]mergePassCandidate(nil), in.Candidates...)
	out := automaticMergeSnapshot{Input: in, Evidence: map[mergePassRevision]mergePassEvidence{}, Bindings: map[mergePassRevision]automaticMergeBinding{}}
	for _, c := range in.Candidates {
		r := c.Revision
		subject := automaticTestSubject(r)
		out.Evidence[r] = mergePassEvidence{ProviderPRID: subject.ProviderPRID, Digest: strings.Repeat("a", 64)}
		out.Bindings[r] = automaticMergeBinding{Subject: subject, PreviewTree: strings.Repeat("f", 40), PreviewVerifiedAt: f.now, Grant: &automaticMergeOwnerGrant{
			Enabled: true, AllowExpectedHeadOnly: true, OwnerID: "fixture-owner", ProjectID: "fixture-project", WorkerID: "fixture-worker", WorkerCreatedAt: f.now.Add(-time.Hour), Revision: "policy-1",
			RepositoryID: r.Scope.RepositoryID, Subject: subject, VerifiedAt: f.now,
		}}
	}
	if f.editObservation != nil {
		f.editObservation(&out, n)
	}
	return out, nil
}

func (f *automaticTestFixture) controller(t *testing.T) automaticMergeController {
	t.Helper()
	return automaticMergeController{
		mode: f.mode, journal: f.journal, observe: f.source, clock: func() time.Time { return f.now },
		check: func(_ context.Context, req MergeRequest) domain.WorkflowCheckSet {
			n := f.checks.Add(1)
			subject := automaticTestSubject(f.first.Revision)
			if req.PRID == "2" {
				subject = automaticTestSubject(f.next.Revision)
			}
			set := domain.WorkflowCheckSet{Subject: subject, CheckedAt: f.now,
				Checks: []domain.WorkflowCheckResult{
					{Kind: checkSCM, State: domain.WorkflowCheckPass},
					{Kind: checkReview, State: domain.WorkflowCheckPass, EvidenceIDs: []string{"review-1", "review-receipt-1"}},
					{Kind: checkQA, State: domain.WorkflowCheckPass, EvidenceIDs: []string{"qa-run-1", "qa-receipt-1"}},
				}}
			if f.editCheck != nil {
				f.editCheck(&set, n)
			}
			return set
		},
		ownerScope: func(_ context.Context, subject domain.WorkflowCheckSubject, grant automaticMergeOwnerGrant) (bool, error) {
			return grant.Subject == subject && grant.WorkerID == "fixture-worker" && grant.ProjectID == "fixture-project" && grant.WorkerCreatedAt.Equal(f.now.Add(-time.Hour)), nil
		},
		fence: func(ctx context.Context, r mergePassRevision, subject domain.WorkflowCheckSubject) (automaticMergeFenceProof, error) {
			n := f.fences.Add(1)
			p := automaticMergeFenceProof{Capability: automaticMergeFenceExactIntegration, Revision: r, Subject: subject, VerifiedAt: f.now,
				BoundContext: context.WithValue(ctx, automaticTestContextKey{}, subject)}
			if f.editFence != nil {
				f.editFence(&p, n)
			}
			return p, nil
		},
		merge: func(ctx context.Context, req MergeRequest, _ automaticMergeSelected) (MergeResult, bool, error) {
			f.writes.Add(1)
			// This is an inert fake provider boundary, not a real merge.
			pending, found, _ := f.journal.Pending(ctx, f.input.Scope)
			subject := automaticTestSubject(pending.Revision)
			if !found || pending.Revision.Head != req.ExpectedHeadSHA || req.PRURL != subject.PRURL || pending.ProviderPRID != subject.ProviderPRID {
				t.Error("merge attempted without exact durable reservation")
			}
			if f.mode == automaticMergeStrictIntegration {
				bound, ok := ctx.Value(automaticTestContextKey{}).(domain.WorkflowCheckSubject)
				if !ok || bound != subject {
					t.Error("strict dispatch did not retain the provider-bound context")
				}
			}
			return MergeResult{}, true, f.mergeError
		},
		reconcile: func(_ context.Context, intent mergePassIntentRef) (bool, error) {
			f.reads.Add(1)
			if f.readError != nil {
				return false, f.readError
			}
			if !f.terminal.Load() {
				return false, nil
			}
			return f.journal.settle(intent), nil
		},
	}
}

func TestAutomaticMergePassOneReservedMutationAndNoSuccessInference(t *testing.T) {
	f := newAutomaticTestFixture()
	// The ordinary test path has no atomic provider integration capability.
	f.input.BaseFenced = false
	c := f.controller(t)
	c.fence = nil
	first, err := c.run(t.Context(), f.input.Scope, "intent-1")
	if err != nil || !first.Attempted || first.Settled || f.writes.Load() != 1 || f.observes.Load() != 2 || f.journal.reservations != 1 {
		t.Fatalf("first: %+v %v writes=%d observes=%d", first, err, f.writes.Load(), f.observes.Load())
	}
	if f.journal.pending == nil || f.journal.pending.Revision.Number != f.first.Revision.Number {
		t.Fatal("wrong durable candidate")
	}
	// A repeated event and restart (new controller with same journal) see
	// open readback and cannot issue another mutation, even when enabled.
	second, err := f.controller(t).run(t.Context(), f.input.Scope, "never-new")
	if err != nil || second.Attempted || second.Settled || f.writes.Load() != 1 || f.observes.Load() != 2 {
		t.Fatalf("duplicate/restart: %+v %v", second, err)
	}
	f.terminal.Store(true)
	terminal, err := f.controller(t).run(t.Context(), f.input.Scope, "never-new")
	if err != nil || terminal.Attempted || !terminal.Settled || f.writes.Load() != 1 || f.observes.Load() != 2 {
		t.Fatalf("terminal settlement tried next candidate: %+v %v", terminal, err)
	}
}

func TestAutomaticMergePassFailsClosedBeforeReservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*automaticTestFixture, *automaticMergeController)
	}{
		{"mode default disabled", func(_ *automaticTestFixture, c *automaticMergeController) { c.mode = automaticMergeDisabled }},
		{"ordinary residual not authorized", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) {
				s.Bindings[f.first.Revision].Grant.AllowExpectedHeadOnly = false
			}
		}},
		{"default off", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) { s.Bindings[f.first.Revision].Grant.Enabled = false }
		}},
		{"missing grant", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) { delete(s.Bindings, f.first.Revision) }
		}},
		{"foreign owner scope", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) {
				s.Bindings[f.first.Revision].Grant.RepositoryID = "elsewhere"
			}
		}},
		{"foreign current worker", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) { s.Bindings[f.first.Revision].Grant.WorkerID = "elsewhere" }
		}},
		{"unknown worker birth", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) {
				s.Bindings[f.first.Revision].Grant.WorkerCreatedAt = time.Time{}
			}
		}},
		{"same worker ID different birth", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) {
				s.Bindings[f.first.Revision].Grant.WorkerCreatedAt = f.now.Add(-2 * time.Hour)
			}
		}},
		{"foreign current project", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) { s.Bindings[f.first.Revision].Grant.ProjectID = "elsewhere" }
		}},
		{"missing owner", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) { s.Bindings[f.first.Revision].Grant.OwnerID = "" }
		}},
		{"stale grant", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editObservation = func(s *automaticMergeSnapshot, _ int32) {
				s.Bindings[f.first.Revision].Grant.VerifiedAt = f.now.Add(-time.Second)
			}
		}},
		{"missing task receipt", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.input.Candidates = []mergePassCandidate{f.first}
			f.input.Candidates[0].Task = nil
		}},
		{"missing base-bound QA proof", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.input.Candidates = []mergePassCandidate{f.first}
			f.input.Candidates[0].QA = nil
		}},
		{"unverified CI", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks[0].State = domain.WorkflowCheckBlocked }
		}},
		{"unverified review", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks[1].EvidenceIDs = nil }
		}},
		{"QA failed", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks[2].State = domain.WorkflowCheckFail }
		}},
		{"missing required QA", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks = s.Checks[:2] }
		}},
		{"duplicate check", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks[2] = s.Checks[1] }
		}},
		{"unknown check kind", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks[2].Kind = "unknown" }
		}},
		{"stale check timestamp", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.CheckedAt = f.now.Add(-time.Second) }
		}},
		{"future check timestamp", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.CheckedAt = f.now.Add(time.Second) }
		}},
		{"foreign exact review target", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Subject.ProviderPRID = "other" }
		}},
		{"base drift", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Subject.BaseSHA = strings.Repeat("d", 40) }
		}},
		{"retarget", func(f *automaticTestFixture, _ *automaticMergeController) {
			f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Subject.TargetBranch = "release" }
		}},
		{"no strict provider capability", func(_ *automaticTestFixture, c *automaticMergeController) {
			c.mode = automaticMergeStrictIntegration
			c.fence = nil
		}},
		{"head-only capability in strict mode", func(f *automaticTestFixture, c *automaticMergeController) {
			c.mode = automaticMergeStrictIntegration
			f.editFence = func(p *automaticMergeFenceProof, _ int32) { p.Capability = automaticMergeFenceUnsupported }
		}},
		{"foreign fence", func(f *automaticTestFixture, c *automaticMergeController) {
			c.mode = automaticMergeStrictIntegration
			f.editFence = func(p *automaticMergeFenceProof, _ int32) { p.Subject.BaseSHA = strings.Repeat("d", 40) }
		}},
		{"missing bound context", func(f *automaticTestFixture, c *automaticMergeController) {
			c.mode = automaticMergeStrictIntegration
			f.editFence = func(p *automaticMergeFenceProof, _ int32) { p.BoundContext = nil }
		}},
		{"cancelled bound context", func(f *automaticTestFixture, c *automaticMergeController) {
			c.mode = automaticMergeStrictIntegration
			f.editFence = func(p *automaticMergeFenceProof, _ int32) {
				ctx, cancel := context.WithCancel(p.BoundContext)
				cancel()
				p.BoundContext = ctx
			}
		}},
		{"missing reconcile", func(_ *automaticTestFixture, c *automaticMergeController) { c.reconcile = nil }},
		{"missing gate evaluator", func(_ *automaticTestFixture, c *automaticMergeController) { c.check = nil }},
		{"missing owner scope reader", func(_ *automaticTestFixture, c *automaticMergeController) { c.ownerScope = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutomaticTestFixture()
			c := f.controller(t)
			tc.edit(f, &c)
			got, err := c.run(t.Context(), f.input.Scope, "blocked")
			if err != nil || got.Attempted || f.journal.reservations != 0 || f.writes.Load() != 0 {
				t.Fatalf("blocked gate admitted mutation: %+v %v reservations=%d", got, err, f.journal.reservations)
			}
		})
	}
}

func TestAutomaticMergePassRevalidatesAfterReservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*automaticTestFixture)
	}{
		{"policy revision changed", func(f *automaticTestFixture) {
			f.editObservation = func(s *automaticMergeSnapshot, n int32) {
				if n == 2 {
					s.Bindings[f.first.Revision].Grant.Revision = "policy-2"
				}
			}
		}},
		{"worker changed", func(f *automaticTestFixture) {
			f.editObservation = func(s *automaticMergeSnapshot, n int32) {
				if n == 2 {
					s.Bindings[f.first.Revision].Grant.WorkerID = "elsewhere"
				}
			}
		}},
		{"worker same ID replacement after reservation", func(f *automaticTestFixture) {
			f.editObservation = func(s *automaticMergeSnapshot, n int32) {
				if n == 2 {
					s.Bindings[f.first.Revision].Grant.WorkerCreatedAt = f.now.Add(-2 * time.Hour)
				}
			}
		}},
		{"revoked", func(f *automaticTestFixture) {
			f.editObservation = func(s *automaticMergeSnapshot, n int32) {
				if n == 2 {
					s.Bindings[f.first.Revision].Grant.Enabled = false
				}
			}
		}},
		{"receipt changed", func(f *automaticTestFixture) {
			f.editCheck = func(s *domain.WorkflowCheckSet, n int32) {
				if n == 2 {
					s.Checks[2].EvidenceIDs[1] = "new-qa-receipt"
				}
			}
		}},
		{"base changed", func(f *automaticTestFixture) {
			f.editCheck = func(s *domain.WorkflowCheckSet, n int32) {
				if n == 2 {
					s.Subject.BaseSHA = strings.Repeat("d", 40)
				}
			}
		}},
		{"target changed", func(f *automaticTestFixture) {
			f.editCheck = func(s *domain.WorkflowCheckSet, n int32) {
				if n == 2 {
					s.Subject.TargetBranch = "other"
				}
			}
		}},
		{"head changed", func(f *automaticTestFixture) {
			f.editCheck = func(s *domain.WorkflowCheckSet, n int32) {
				if n == 2 {
					s.Subject.HeadSHA = strings.Repeat("e", 40)
				}
			}
		}},
		{"preview moved", func(f *automaticTestFixture) {
			f.editObservation = func(s *automaticMergeSnapshot, n int32) {
				if n == 2 {
					b := s.Bindings[f.first.Revision]
					b.PreviewTree = strings.Repeat("d", 40)
					s.Bindings[f.first.Revision] = b
				}
			}
		}},
		{"fence gone", func(f *automaticTestFixture) {
			f.mode = automaticMergeStrictIntegration
			f.editFence = func(p *automaticMergeFenceProof, n int32) {
				if n == 2 {
					p.Capability = automaticMergeFenceUnsupported
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutomaticTestFixture()
			tc.edit(f)
			got, err := f.controller(t).run(t.Context(), f.input.Scope, "reserved")
			if err != nil || got.Attempted || f.journal.reservations != 1 || f.journal.pending == nil || f.writes.Load() != 0 {
				t.Fatalf("drift released/dispatched pending: %+v %v", got, err)
			}
			// Conservative v4 has no pre-effect abandonment state. No later
			// fresh proof or user wake can turn this pending row into a write.
			f.editObservation, f.editCheck, f.editFence = nil, nil, nil
			got, err = f.controller(t).run(t.Context(), f.input.Scope, "not-unblocked")
			if err != nil || got.Attempted || f.writes.Load() != 0 || f.observes.Load() != 2 {
				t.Fatalf("second pass dispatched old intent: %+v %v", got, err)
			}
		})
	}
}

func TestAutomaticMergePassUnknownReservationAndEffectRecovery(t *testing.T) {
	t.Run("unknown reservation commit", func(t *testing.T) {
		f := newAutomaticTestFixture()
		f.journal.reserveErr, f.journal.commitBeforeError = errors.New("unknown reserve"), true
		got, err := f.controller(t).run(t.Context(), f.input.Scope, "unknown")
		if err == nil || got.Attempted || f.journal.pending == nil || f.writes.Load() != 0 {
			t.Fatalf("unknown reservation: %+v %v", got, err)
		}
		got, err = f.controller(t).run(t.Context(), f.input.Scope, "never")
		if err != nil || got.Attempted || f.writes.Load() != 0 || f.observes.Load() != 1 {
			t.Fatalf("retry reservation after unknown: %+v %v", got, err)
		}
	})
	t.Run("ambiguous effect then external terminal fact", func(t *testing.T) {
		f := newAutomaticTestFixture()
		f.mergeError, f.readError = errors.New("unknown effect"), errors.New("provider outage")
		got, err := f.controller(t).run(t.Context(), f.input.Scope, "unknown-effect")
		if err == nil || !got.Attempted || got.Settled || f.journal.pending == nil || f.writes.Load() != 1 {
			t.Fatalf("ambiguous effect: %+v %v", got, err)
		}
		f.readError = nil
		got, err = f.controller(t).run(t.Context(), f.input.Scope, "never")
		if err != nil || got.Attempted || got.Settled || f.writes.Load() != 1 {
			t.Fatalf("open reconciliation replay: %+v %v", got, err)
		}
		f.terminal.Store(true)
		got, err = f.controller(t).run(t.Context(), f.input.Scope, "never")
		if err != nil || got.Attempted || !got.Settled || f.writes.Load() != 1 {
			t.Fatalf("terminal readback: %+v %v", got, err)
		}
	})
}

func TestAutomaticMergePassConcurrentEventsAndCancellation(t *testing.T) {
	f := newAutomaticTestFixture()
	var wg sync.WaitGroup
	for _, id := range []string{"race-a", "race-b"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if got, err := f.controller(t).run(t.Context(), f.input.Scope, id); err != nil {
				t.Errorf("race result %s: %+v %v", id, got, err)
			}
		}(id)
	}
	wg.Wait()
	if f.writes.Load() != 1 || f.journal.pending == nil {
		t.Fatalf("simultaneous events wrote %d", f.writes.Load())
	}
	// Cancellation before durable reserve never grants a write.
	f = newAutomaticTestFixture()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := f.controller(t).run(ctx, f.input.Scope, "cancel")
	if err == nil || got.Attempted || f.journal.reservations != 0 || f.writes.Load() != 0 {
		t.Fatalf("cancelled pass: %+v %v", got, err)
	}
}

func TestAutomaticMergeFinalCheckRejectsLaterReadAndEvidence(t *testing.T) {
	for _, name := range []string{"exact", "retarget", "base", "native identity", "review withdrawn", "partial review", "unknown state", "CI pending", "policy revision", "new QA receipt", "same worker ID different birth"} {
		t.Run(name, func(t *testing.T) {
			f := newAutomaticTestFixture()
			c := f.controller(t)
			_, selected, reason, err := c.selectVerified(t.Context(), f.input.Scope, f.now)
			if err != nil || reason != "" {
				t.Fatalf("initial evidence: %q %v", reason, err)
			}
			subject := selected.subject
			tracked := domain.PullRequest{URL: subject.PRURL, Number: subject.Number, Provider: subject.Provider,
				Host: subject.Host, Repo: subject.Repository, ProviderID: subject.ProviderPRID,
				HeadSHA: subject.HeadSHA, BaseSHA: subject.BaseSHA, TargetBranch: subject.TargetBranch}
			review := ports.SCMReviewObservation{Decision: string(domain.ReviewApproved)}
			fresh := ports.SCMObservation{Fetched: true, Provider: subject.Provider, Host: subject.Host, Repo: subject.Repository,
				PR: ports.SCMPRObservation{URL: subject.PRURL, Number: subject.Number, ProviderID: subject.ProviderPRID,
					HeadSHA: subject.HeadSHA, BaseSHA: subject.BaseSHA, TargetBranch: subject.TargetBranch, State: "open"},
				CI: ports.SCMCIObservation{HeadSHA: subject.HeadSHA, Summary: string(domain.CIPassing)}, Review: review}
			switch name {
			case "retarget":
				fresh.PR.TargetBranch = "release"
			case "base":
				fresh.PR.BaseSHA = strings.Repeat("c", 40)
			case "native identity":
				fresh.PR.ProviderID = "another"
			case "review withdrawn":
				review.Decision = ""
			case "partial review":
				fresh.Review.Partial = true
			case "unknown state":
				fresh.PR.State = ""
			case "CI pending":
				fresh.CI.Summary = "pending"
			case "policy revision":
				f.editObservation = func(s *automaticMergeSnapshot, _ int32) { s.Bindings[f.first.Revision].Grant.Revision = "policy-2" }
			case "new QA receipt":
				f.editCheck = func(s *domain.WorkflowCheckSet, _ int32) { s.Checks[2].EvidenceIDs[1] = "new-qa-receipt" }
			case "same worker ID different birth":
				f.editObservation = func(s *automaticMergeSnapshot, _ int32) {
					s.Bindings[f.first.Revision].Grant.WorkerCreatedAt = f.now.Add(-2 * time.Hour)
				}
			}
			got := c.finalCheck(t.Context(), selected, tracked, fresh, review)
			if name == "exact" && got != nil || name != "exact" && got == nil {
				t.Fatalf("final check %s: %v", name, got)
			}
			if f.writes.Load() != 0 {
				t.Fatal("read-only final gate wrote provider state")
			}
		})
	}
}

func TestAutomaticImplementationRole(t *testing.T) {
	for _, tc := range []struct {
		role domain.TaskRole
		want bool
	}{
		{"", true}, {domain.TaskRoleImplementation, true}, {domain.TaskRoleQA, false}, {"review", false}, {"unknown", false},
	} {
		if got := automaticImplementationRole(tc.role); got != tc.want {
			t.Errorf("role %q: got %v want %v", tc.role, got, tc.want)
		}
	}
}

type automaticBoundContextExpires struct {
	context.Context
	checks int
}

func (c *automaticBoundContextExpires) Err() error {
	c.checks++
	if c.checks > 1 {
		return context.Canceled
	}
	return nil
}

func TestAutomaticMergePassExpiredSecondaryContext(t *testing.T) {
	f := newAutomaticTestFixture()
	c := f.controller(t)
	c.mode = automaticMergeStrictIntegration
	f.editFence = func(p *automaticMergeFenceProof, n int32) {
		if n == 2 {
			p.BoundContext = &automaticBoundContextExpires{Context: p.BoundContext}
		}
	}
	got, err := c.run(t.Context(), f.input.Scope, "expired-bound")
	if err != nil || got.Attempted || got.Reason != "reserved_not_dispatched" || f.journal.reservations != 1 || f.journal.pending == nil || f.writes.Load() != 0 {
		t.Fatalf("expired provider-bound context: %+v %v, reservations=%d writes=%d", got, err, f.journal.reservations, f.writes.Load())
	}
}
