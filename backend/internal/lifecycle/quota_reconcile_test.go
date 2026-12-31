package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type fakeQuotaVerifier struct {
	state ports.QuotaState
	calls int
}

func (v *fakeQuotaVerifier) VerifyQuota(context.Context, domain.SessionRecord) ports.QuotaState {
	v.calls++
	return v.state
}

// fakeSemanticMessenger stands in for the accepted delivery: it records the
// id of every message and can fail the n-th one.
type fakeSemanticMessenger struct {
	sends []string
	fail  map[int]error
}

func (f *fakeSemanticMessenger) SendSemantic(_ context.Context, _ domain.SessionID, _, deliveryID string) error {
	n := len(f.sends) + 1
	f.sends = append(f.sends, deliveryID)
	return f.fail[n]
}

// quotaDeps is everything the reconcile takes from outside the store.
type quotaDeps struct {
	now       time.Time
	verifier  *fakeQuotaVerifier
	resumer   *fakeSemanticMessenger
	head      ports.WorkspaceObservation
	headErr   error
	retired   []domain.SessionID
	retireErr error
}

func quotaManager(d *quotaDeps) (*Manager, *fakeStore) {
	st := newFakeStore()
	m := newQuotaManager(st, d)
	return m, st
}

func newQuotaManager(st sessionStore, d *quotaDeps) *Manager {
	m := New(st, &fakeMessenger{},
		WithQuotaVerifier(d.verifier),
		WithQuotaHeadSource(func(context.Context, domain.SessionRecord) (ports.WorkspaceObservation, error) {
			return d.head, d.headErr
		}),
	)
	m.clock = func() time.Time { return d.now }
	m.SetSemanticResumer(d.resumer)
	m.SetStaleReviewRetirer(func(_ context.Context, id domain.SessionID) error {
		d.retired = append(d.retired, id)
		return d.retireErr
	})
	return m
}

// restartQuotaManager builds a new manager over the same stored facts, as
// after a daemon restart. The store loads a session's failure record from its
// durable hook-fact blob (turnFailureFromFacts), not from the projection that
// wrote it, so the record is put back the same way here.
func restartQuotaManager(t *testing.T, st *fakeStore, d *quotaDeps, ids ...domain.SessionID) *Manager {
	t.Helper()
	for _, id := range ids {
		rec := st.sessions[id]
		rec.Metadata.TurnFailure = storedQuotaFailure(t, st, id)
		st.sessions[id] = rec
	}
	return newQuotaManager(st, d)
}

// quotaStopped seeds a session whose turn a provider refused (429/1308) and
// that now waits for a resend, then drives the real hook entry point so the
// failure record is the one production writes.
func quotaStopped(t *testing.T, m *Manager, st *fakeStore, id domain.SessionID, base, reset time.Time) {
	t.Helper()
	rec := working(id)
	rec.Harness = domain.HarnessClaudeCode
	rec.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: base}
	rec.FirstSignalAt = base
	rec.Metadata.RuntimeLaunchID = "launch-1"
	rec.Metadata.NativeTranscriptPath = "/native/transcript.jsonl"
	st.sessions[id] = rec
	if err := m.ApplyActivitySignal(ctx, id, ports.ActivitySignal{
		Valid: true, State: domain.ActivityWaitingInput, Timestamp: base.Add(time.Second), Event: "stop-failure", LaunchID: "launch-1",
		TurnFailure: &domain.TurnFailure{
			At: base.Add(time.Second), Source: domain.TurnFailureSourceHook, Class: "api_error", Code: 429,
			Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &reset,
		},
	}); err != nil {
		t.Fatal(err)
	}
}

// storedQuotaFailure reads the session's failure record out of the stored
// hook-fact blob: the only place it survives a restart.
func storedQuotaFailure(t *testing.T, st *fakeStore, id domain.SessionID) *domain.TurnFailure {
	t.Helper()
	stored, ok, err := st.GetSession(ctx, id)
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	var facts subagentActivityFacts
	if err := json.Unmarshal([]byte(stored.Metadata.ClaudeActivityFacts), &facts); err != nil {
		t.Fatalf("hook-fact blob: %v", err)
	}
	return facts.TurnFailure
}

func storedDecision(t *testing.T, st *fakeStore, id domain.SessionID) *domain.TurnReconcile {
	t.Helper()
	got := storedQuotaFailure(t, st, id)
	if got == nil || got.Reconcile == nil {
		t.Fatalf("no decision stored for %s: %+v", id, got)
	}
	return got.Reconcile
}

const quotaPR = "https://github.com/o/r/pull/7"

// quotaFixture is one interrupted worker with an open PR at its own head and
// a sibling that proves the gateway is serving again.
func quotaFixture(t *testing.T) (*quotaDeps, *fakeStore, *Manager, time.Time) {
	t.Helper()
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	d := &quotaDeps{
		now:      failedAt.Add(3 * time.Hour),
		verifier: &fakeQuotaVerifier{state: ports.QuotaStateAvailable},
		resumer:  &fakeSemanticMessenger{},
		head:     ports.WorkspaceObservation{HeadSHA: "head-1"},
	}
	m, st := quotaManager(d)
	quotaStopped(t, m, st, "mer-1", base, failedAt.Add(2*time.Hour))
	st.prs["mer-1"] = []domain.PullRequest{{URL: quotaPR, HeadSHA: "head-1", LastSeenAt: d.now.Add(-time.Second)}}
	return d, st, m, failedAt
}

// A rendered screen can explain a parked worker, but it does not authorize
// the existing quota reconciliation to resume it or retire its review.
func TestQuotaReconcileScreenEvidenceIsDisplayOnly(t *testing.T) {
	for _, merged := range []bool{false, true} {
		name := "open PR"
		if merged {
			name = "merged PR"
		}
		t.Run(name, func(t *testing.T) {
			d, st, m, failedAt := quotaFixture(t)
			rec := st.sessions["mer-1"]
			failure := *rec.Metadata.TurnFailure
			failure.Source = domain.TurnFailureSourceScreen
			failure.ResetAt = nil
			rec.Metadata.TurnFailure = &failure
			keepTurnFailureFacts(rec.Harness, &rec.Metadata)
			st.sessions["mer-1"] = rec
			if merged {
				st.prs["mer-1"] = []domain.PullRequest{{URL: quotaPR, Merged: true, HeadSHA: "head-1", MergeCommitSHA: "merge-1", MergedAtProvider: failedAt.Add(time.Minute), LastSeenAt: d.now}}
			}
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if d.verifier.calls != 0 || len(d.resumer.sends) != 0 || len(d.retired) != 0 {
				t.Errorf("screen evidence caused a reconciliation: verification=%d sends=%v retired=%v", d.verifier.calls, d.resumer.sends, d.retired)
			}
			if got := storedQuotaFailure(t, st, "mer-1"); got == nil || got.Source != domain.TurnFailureSourceScreen || got.Reconcile != nil {
				t.Errorf("screen evidence was lost or became a receipt: %+v", got)
			}
		})
	}
}

// Fork issue #678, acceptance 1: a verified quota reset with actionable work
// resumes the same session exactly once, through a delivery the session must
// accept under one stable id. Nothing is sent before the reset, while quota is
// unverified, or while the SCM state is stale; a repeated tick and a rebuilt
// manager (daemon restart) never send again.
func TestQuotaReconcileVerifiedResetResumesSameSessionOnce(t *testing.T) {
	d, st, m, failedAt := quotaFixture(t)
	tick := func(m *Manager, at time.Time) {
		d.now = at
		if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
			t.Fatal(err)
		}
	}
	tick(m, failedAt.Add(time.Hour))
	if len(d.resumer.sends) != 0 || d.verifier.calls != 0 {
		t.Fatalf("before the reset: sends=%d verifier calls=%d, want none", len(d.resumer.sends), d.verifier.calls)
	}
	d.verifier.state = ports.QuotaStateUnknown
	tick(m, failedAt.Add(3*time.Hour))
	if len(d.resumer.sends) != 0 {
		t.Fatalf("unverified quota resumed the turn %d time(s)", len(d.resumer.sends))
	}
	d.verifier.state = ports.QuotaStateAvailable
	st.prs["mer-1"][0].LastSeenAt = failedAt
	tick(m, failedAt.Add(3*time.Hour))
	if len(d.resumer.sends) != 0 {
		t.Fatalf("a stale SCM observation resumed the turn %d time(s)", len(d.resumer.sends))
	}
	st.prs["mer-1"][0].LastSeenAt = d.now.Add(-time.Second)
	tick(m, failedAt.Add(3*time.Hour))
	tick(m, failedAt.Add(4*time.Hour))
	if len(d.resumer.sends) != 1 {
		t.Fatalf("sends = %v, want exactly one", d.resumer.sends)
	}
	want := "quota-resume:mer-1:" + strconv.FormatInt(failedAt.UnixNano(), 10)
	if got := storedDecision(t, st, "mer-1"); d.resumer.sends[0] != want || got.Outcome != domain.TurnReconcileBlocked ||
		got.DeliveryID != want || got.AcceptedAt != nil || got.Attempts != 1 {
		t.Fatalf("resume = %v, receipt %+v, want one unconfirmed delivery of %s", d.resumer.sends, got, want)
	}

	// Daemon restart: a new manager over the same stored facts, with
	// everything a resume needs still true for mer-1.
	restarted := restartQuotaManager(t, st, d, "mer-1")
	tick(restarted, failedAt.Add(5*time.Hour))
	if len(d.resumer.sends) != 1 {
		t.Fatalf("a restart sent the resume again: %v", d.resumer.sends)
	}
	// Control: that manager does resume a turn with no stored decision.
	quotaStopped(t, restarted, st, "mer-2", failedAt.Add(-time.Second), failedAt.Add(2*time.Hour))
	st.prs["mer-2"] = []domain.PullRequest{{URL: quotaPR + "2", HeadSHA: "head-1", LastSeenAt: d.now.Add(-time.Second)}}
	if err := restarted.ReconcileQuotaInterruption(ctx, "mer-2"); err != nil {
		t.Fatal(err)
	}
	if len(d.resumer.sends) != 2 {
		t.Fatalf("restarted manager sent %v, want one more resume of the undecided mer-2", d.resumer.sends)
	}
}

// A crash between the durable record and an accepted delivery loses nothing
// and replays nothing: the same manager sends no more, a manager that starts
// later recovers once under the same delivery id (which the delivery itself
// refuses to repeat), and the attempt bound ends it.
func TestQuotaReconcileCrashBetweenRecordAndSendRecoversOnce(t *testing.T) {
	d, st, m, _ := quotaFixture(t)
	d.resumer.fail = map[int]error{1: ports.ErrSemanticNotSent, 2: ports.ErrSemanticNotSent}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if got := storedDecision(t, st, "mer-1"); got.Outcome != domain.TurnReconcilePending || got.AcceptedAt != nil || got.Attempts != 1 || !got.Retryable {
		t.Fatalf("pre-send receipt = %+v", got)
	}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 1 {
		t.Fatalf("same manager resent: %v %v", err, d.resumer.sends)
	}
	restarted := restartQuotaManager(t, st, d, "mer-1")
	if err := restarted.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 2 || d.resumer.sends[0] != d.resumer.sends[1] {
		t.Fatalf("proved pre-send recovery = %v err=%v", d.resumer.sends, err)
	}
	again := restartQuotaManager(t, st, d, "mer-1")
	if err := again.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 2 {
		t.Fatalf("retry bound exceeded: %v %v", err, d.resumer.sends)
	}
	if got := storedDecision(t, st, "mer-1"); got.Outcome != domain.TurnReconcileBlocked || got.Attempts != 2 || got.Retryable {
		t.Fatalf("decision after the bound = %+v", got)
	}
}

func TestQuotaReconcileUncertainDeliveryNeverReplays(t *testing.T) {
	d, st, m, _ := quotaFixture(t)
	d.resumer.fail = map[int]error{1: errors.New("possibly delivered without ACK")}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	got := storedDecision(t, st, "mer-1")
	if got.Outcome != domain.TurnReconcileBlocked || got.AcceptedAt != nil || got.Retryable {
		t.Fatalf("uncertain receipt = %+v", got)
	}
	if err := restartQuotaManager(t, st, d, "mer-1").ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 1 {
		t.Fatalf("uncertain resume replayed: %v %v", err, d.resumer.sends)
	}
}

// Text the surface would only queue is a terminal delivery outcome: it is
// never written again.
func TestQuotaReconcileQueuedSurfaceIsTerminal(t *testing.T) {
	d, st, m, _ := quotaFixture(t)
	d.resumer.fail = map[int]error{1: ports.ErrPromptHeldQueued}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 1 {
		t.Fatalf("a queued surface was written again: err=%v sends=%v", err, d.resumer.sends)
	}
	if got := storedDecision(t, st, "mer-1"); got.Outcome != domain.TurnReconcileBlocked {
		t.Fatalf("decision = %+v, want blocked", got)
	}
}

// A resumed turn is tied to the exact work: its PR must be at the session's
// head or behind it by the session's own commits. A head someone else moved is
// blocked; a head or workspace that cannot be read only waits.
func TestQuotaReconcileResumeNeedsExactHead(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pr          domain.PullRequest
		head        ports.WorkspaceObservation
		headErr     error
		wantSends   int
		wantOutcome string
	}{
		{"at the session's head", domain.PullRequest{HeadSHA: "head-1"}, ports.WorkspaceObservation{HeadSHA: "head-1"}, nil, 1, ""},
		{"behind the session's unpushed commit", domain.PullRequest{HeadSHA: "head-0"}, ports.WorkspaceObservation{HeadSHA: "head-1", Commits: []ports.WorkspaceCommit{{SHA: "head-1"}, {SHA: "head-0"}}}, nil, 1, ""},
		{"moved by someone else", domain.PullRequest{HeadSHA: "other-9"}, ports.WorkspaceObservation{HeadSHA: "head-1"}, nil, 0, domain.TurnReconcileBlocked},
		{"head not observed", domain.PullRequest{HeadSHA: ""}, ports.WorkspaceObservation{HeadSHA: "head-1"}, nil, 0, ""},
		{"workspace unreadable", domain.PullRequest{HeadSHA: "head-1"}, ports.WorkspaceObservation{}, errors.New("no worktree"), 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, st, m, _ := quotaFixture(t)
			pr := domain.PullRequest{URL: quotaPR, HeadSHA: tc.pr.HeadSHA, LastSeenAt: d.now}
			st.prs["mer-1"] = []domain.PullRequest{pr}
			d.head, d.headErr = tc.head, tc.headErr
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(d.resumer.sends) != tc.wantSends {
				t.Fatalf("sends = %v, want %d", d.resumer.sends, tc.wantSends)
			}
			got := storedQuotaFailure(t, st, "mer-1")
			switch {
			case tc.wantSends == 1:
				if got.Reconcile == nil || got.Reconcile.Outcome != domain.TurnReconcileBlocked {
					t.Fatalf("an exact head did not resume: %+v", got)
				}
			case tc.wantOutcome == "":
				if got == nil || got.Reconcile != nil {
					t.Fatalf("an unproven head produced a decision: %+v", got)
				}
			default:
				if got.Reconcile == nil || got.Reconcile.Outcome != tc.wantOutcome || got.Reconcile.HeadSHA != tc.pr.HeadSHA {
					t.Fatalf("decision = %+v, want %s at %s", got, tc.wantOutcome, tc.pr.HeadSHA)
				}
			}
		})
	}
}

// Fork issue #678, acceptance 2: the interrupted worker's exact PR is
// confirmed merged externally. The outcome is a durable terminal receipt, the
// stale resume and the pending review are retired, nothing reaches a model and
// nothing is removed. Closed-unmerged, unknown, stale and another open PR
// never claim completion; a merge at any head but the session's own leaves
// work behind and is blocked too.
func TestQuotaReconcileExternalMergeRetiresStaleWork(t *testing.T) {
	merged := domain.PullRequest{URL: quotaPR, Merged: true, MergeCommitSHA: "merge-1", HeadSHA: "head-1", MergedAtProvider: time.Now().UTC().Add(30 * time.Minute), LastSeenAt: time.Now().UTC().Add(3 * time.Hour)}
	for _, tc := range []struct {
		name        string
		prs         []domain.PullRequest
		listErr     error
		head        ports.WorkspaceObservation
		wantOutcome string
		wantSends   int
	}{
		{"merged externally", []domain.PullRequest{merged}, nil, ports.WorkspaceObservation{HeadSHA: "head-1"}, domain.TurnReconcileMergedExternally, 0},
		{"closed unmerged", []domain.PullRequest{{URL: quotaPR, Closed: true, HeadSHA: "head-1", LastSeenAt: merged.LastSeenAt}}, nil, ports.WorkspaceObservation{HeadSHA: "head-1"}, domain.TurnReconcilePRClosedUnmerged, 0},
		{"another PR still open", []domain.PullRequest{merged, {URL: quotaPR + "1", HeadSHA: "head-1", LastSeenAt: merged.LastSeenAt}}, nil, ports.WorkspaceObservation{HeadSHA: "head-1"}, domain.TurnReconcileBlocked, 0},
		{"merged at another head: work left behind", []domain.PullRequest{merged}, nil, ports.WorkspaceObservation{HeadSHA: "head-2"}, domain.TurnReconcileBlocked, 0},
		{"workspace unreadable", []domain.PullRequest{merged}, nil, ports.WorkspaceObservation{}, "", 0},
		{"SCM unreadable", nil, context.DeadlineExceeded, ports.WorkspaceObservation{HeadSHA: "head-1"}, "", 0},
		{"SCM observation stale", []domain.PullRequest{{URL: quotaPR, Merged: true, HeadSHA: "head-1", MergeCommitSHA: "merge-1", MergedAtProvider: merged.MergedAtProvider, LastSeenAt: merged.MergedAtProvider.Add(-time.Hour)}}, nil, ports.WorkspaceObservation{HeadSHA: "head-1"}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, st, m, _ := quotaFixture(t)
			st.prs["mer-1"], st.listPRsErr, d.head = tc.prs, tc.listErr, tc.head
			for i := range st.prs["mer-1"] {
				if tc.name != "SCM observation stale" {
					st.prs["mer-1"][i].LastSeenAt = d.now
				}
			}
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(d.resumer.sends) != tc.wantSends || d.verifier.calls != 0 {
				t.Fatalf("sends = %v verifier calls = %d, want no model request for a merged PR", d.resumer.sends, d.verifier.calls)
			}
			got := storedQuotaFailure(t, st, "mer-1")
			if tc.wantOutcome == "" {
				if got == nil || got.Reconcile != nil {
					t.Fatalf("unproven state produced a decision: %+v", got)
				}
				return
			}
			decision := got.Reconcile
			if decision == nil || decision.Outcome != tc.wantOutcome {
				t.Fatalf("decision = %+v, want %s", decision, tc.wantOutcome)
			}
			if tc.wantOutcome != domain.TurnReconcileMergedExternally {
				if slices.Contains(d.retired, "mer-1") {
					t.Fatal("a review was retired without a confirmed merge")
				}
				return
			}
			if decision.PRURL != quotaPR || decision.HeadSHA != "head-1" || decision.MergeCommitSHA != "merge-1" || decision.ReviewRetiredAt == nil {
				t.Fatalf("receipt = %+v, want the exact merge with its review retired", decision)
			}
			if !slices.Equal(d.retired, []domain.SessionID{"mer-1"}) {
				t.Fatalf("reviews retired = %v, want the worker's once", d.retired)
			}
			if stored, _, _ := st.GetSession(ctx, "mer-1"); stored.IsTerminated {
				t.Fatal("an external merge terminated or archived the session; data must stay intact")
			}
			// The retired turn stays retired across a restart.
			restarted := restartQuotaManager(t, st, d, "mer-1")
			if err := restarted.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 0 || len(d.retired) != 1 {
				t.Fatalf("after a restart: err=%v sends=%v retired=%v", err, d.resumer.sends, d.retired)
			}
		})
	}
}

// A merge whose exact head cannot be read is unknown state, not a decision
// and not a failed tick: nothing is recorded, and the next tick that can read
// the workspace decides.
func TestQuotaReconcileUnreadableWorkspaceIsNotADecision(t *testing.T) {
	d, st, m, failedAt := quotaFixture(t)
	st.prs["mer-1"] = []domain.PullRequest{{
		URL: quotaPR, Merged: true, MergeCommitSHA: "merge-1", HeadSHA: "head-1",
		MergedAtProvider: failedAt.Add(time.Hour), LastSeenAt: d.now.Add(-time.Second),
	}}
	d.headErr = errors.New("workspace router: selected workspace does not support observation")
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatalf("an unreadable workspace failed the tick: %v", err)
	}
	if got := storedQuotaFailure(t, st, "mer-1"); got == nil || got.Reconcile != nil || len(d.resumer.sends) != 0 {
		t.Fatalf("an unreadable workspace produced a decision: %+v sends=%v", got, d.resumer.sends)
	}
	d.headErr = nil
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if got := storedDecision(t, st, "mer-1"); got.Outcome != domain.TurnReconcileMergedExternally || len(d.retired) != 1 {
		t.Fatalf("once readable = %+v retired=%v, want the merged receipt with its review retired", got, d.retired)
	}
}

// A review retirement that fails is retried on a later tick and only then
// recorded.
func TestQuotaReconcileReviewRetirementRetriesUntilItHappens(t *testing.T) {
	d, st, m, _ := quotaFixture(t)
	d.retireErr = errors.New("review service unavailable")
	st.prs["mer-1"] = []domain.PullRequest{{URL: quotaPR, Merged: true, MergeCommitSHA: "merge-1", HeadSHA: "head-1", MergedAtProvider: d.now, LastSeenAt: d.now}}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if got := storedDecision(t, st, "mer-1"); got.ReviewRetiredAt != nil || len(d.retired) != 1 {
		t.Fatalf("a failed retirement was recorded: %+v retired=%v", got, d.retired)
	}
	d.retireErr = nil
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.retired) != 2 {
		t.Fatalf("retirement was not retried: err=%v retired=%v", err, d.retired)
	}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.retired) != 2 || storedDecision(t, st, "mer-1").ReviewRetiredAt == nil {
		t.Fatalf("a recorded retirement was repeated: err=%v retired=%v", err, d.retired)
	}
}

// Without a quota verifier or an accepted-delivery channel only the resume
// waits: SCM facts still retire or block the interrupted turn.
func TestQuotaReconcileWithoutVerifierStillReadsSCM(t *testing.T) {
	merged := domain.PullRequest{URL: quotaPR, Merged: true, HeadSHA: "head-1", MergeCommitSHA: "merge-1", MergedAtProvider: time.Now().UTC().Add(30 * time.Minute), LastSeenAt: time.Now().UTC().Add(3 * time.Hour)}
	for _, tc := range []struct {
		name        string
		prs         []domain.PullRequest
		wantOutcome string
	}{
		{"merged externally", []domain.PullRequest{merged}, domain.TurnReconcileMergedExternally},
		{"closed unmerged", []domain.PullRequest{{URL: quotaPR, Closed: true, LastSeenAt: merged.LastSeenAt}}, domain.TurnReconcilePRClosedUnmerged},
		{"still actionable", []domain.PullRequest{{URL: quotaPR, HeadSHA: "head-1", LastSeenAt: merged.LastSeenAt}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, st, m, _ := quotaFixture(t)
			d.verifier = nil
			m.quota = nil
			st.prs["mer-1"] = tc.prs
			for i := range st.prs["mer-1"] {
				st.prs["mer-1"][i].LastSeenAt = d.now
			}
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(d.resumer.sends) != 0 {
				t.Fatalf("without a verifier the turn was resumed %d time(s)", len(d.resumer.sends))
			}
			got := storedQuotaFailure(t, st, "mer-1")
			if tc.wantOutcome == "" {
				if got == nil || got.Reconcile != nil {
					t.Fatalf("still-actionable work got a decision without a verifier: %+v", got)
				}
			} else if got.Reconcile == nil || got.Reconcile.Outcome != tc.wantOutcome {
				t.Fatalf("decision = %+v, want %s", got, tc.wantOutcome)
			}
		})
	}
}

// A turn a human already moved past, or a session they stopped, is not
// resumed: manual cancellation wins.
func TestQuotaReconcilePreservesManualCancellation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*fakeStore, time.Time)
	}{
		{"manual interrupt after the stop", func(st *fakeStore, failedAt time.Time) {
			rec := st.sessions["mer-1"]
			rec.Activity.LastActivityAt = failedAt.Add(time.Minute)
			st.sessions["mer-1"] = rec
		}},
		{"session terminated", func(st *fakeStore, _ time.Time) {
			rec := st.sessions["mer-1"]
			rec.IsTerminated = true
			st.sessions["mer-1"] = rec
		}},
		{"turn no longer paused", func(st *fakeStore, _ time.Time) {
			rec := st.sessions["mer-1"]
			rec.Activity.State = domain.ActivityActive
			st.sessions["mer-1"] = rec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, st, m, failedAt := quotaFixture(t)
			tc.mutate(st, failedAt)
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(d.resumer.sends) != 0 || d.verifier.calls != 0 {
				t.Fatalf("sends=%d verifier calls=%d, want a cancelled turn left alone", len(d.resumer.sends), d.verifier.calls)
			}
		})
	}
}

// A decision that did not land sends nothing: "durable before sent" holds
// when the session changes under the tick.
func TestQuotaReconcileLostWriteRaceSendsNothing(t *testing.T) {
	d, _, _, failedAt := quotaFixture(t)
	st := newFakeStore()
	conflicted := &activityRevisionConflictStore{fakeStore: st}
	m := newQuotaManager(conflicted, d)
	quotaStopped(t, m, st, "mer-1", failedAt.Add(-time.Second), failedAt.Add(2*time.Hour))
	st.prs["mer-1"] = []domain.PullRequest{{URL: quotaPR, HeadSHA: "head-1", LastSeenAt: d.now.Add(-time.Second)}}

	conflicted.conflictNext = true
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 0 {
		t.Fatalf("a decision that lost its write race sent %v (err %v)", d.resumer.sends, err)
	}
	if got := storedQuotaFailure(t, st, "mer-1"); got == nil || got.Reconcile != nil {
		t.Fatalf("a lost write race left a decision: %+v", got)
	}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil || len(d.resumer.sends) != 1 {
		t.Fatalf("sends after the retrying tick = %v (err %v), want exactly one", d.resumer.sends, err)
	}
}
