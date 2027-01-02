package lifecycle

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// subscriptionFakeStore satisfies prSubscriptionStore over the fake's sub map.
func (f *fakeStore) ListActivePRSubscriptionsByPR(_ context.Context, prURL string) ([]domain.PRSubscription, error) {
	out := make([]domain.PRSubscription, 0, len(f.subs))
	for _, sub := range f.subs {
		if sub.PRURL == prURL && sub.Status == domain.PRSubscriptionActive {
			out = append(out, sub)
		}
	}
	return out, nil
}

func (f *fakeStore) UpdatePRSubscriptionBaseline(_ context.Context, id string, baseline domain.PRSubscriptionBaseline) error {
	sub, ok := f.subs[id]
	if !ok {
		return fmt.Errorf("unknown subscription %s", id)
	}
	sub.Baseline = baseline
	f.subs[id] = sub
	return nil
}

func (f *fakeStore) ClosePRSubscription(_ context.Context, id string, status domain.PRSubscriptionStatus, firedEvent domain.PRSubscriptionEvent, firedSummary string, at time.Time) (bool, error) {
	sub, ok := f.subs[id]
	if !ok || sub.Status != domain.PRSubscriptionActive {
		return false, nil
	}
	sub.Status = status
	sub.FiredEvent = firedEvent
	sub.FiredSummary = firedSummary
	sub.ClosedAt = at
	f.subs[id] = sub
	return true, nil
}

func idleWatcher(id domain.SessionID) domain.SessionRecord {
	return domain.SessionRecord{
		ID: id, ProjectID: "mer",
		Activity:      domain.Activity{State: domain.ActivityIdle, LastActivityAt: time.Now()},
		FirstSignalAt: time.Now(),
	}
}

func watchSub(session domain.SessionID, headSHA string, events ...domain.PRSubscriptionEvent) domain.PRSubscription {
	return domain.PRSubscription{
		ID:        "sub_test1",
		SessionID: session,
		PRURL:     "https://github.com/mer/repo/pull/12",
		PRNumber:  12,
		Events:    events,
		HeadSHA:   headSHA,
		Status:    domain.PRSubscriptionActive,
	}
}

func watchObservation(prURL, prHead, ci, ciHead string) ports.SCMObservation {
	return ports.SCMObservation{
		Fetched: true,
		PR: ports.SCMPRObservation{
			URL: prURL, Number: 12, Title: "feat: one", State: "open",
			SourceBranch: "feat/one", TargetBranch: "main", HeadSHA: prHead,
		},
		CI: ports.SCMCIObservation{Summary: ci, HeadSHA: ciHead},
	}
}

func seedWatch(t *testing.T, st *fakeStore, sub domain.PRSubscription) {
	t.Helper()
	st.subs[sub.ID] = sub
}

func TestPRSubscriptionPendingCIKeepsWaiting(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "pending", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("pending checks delivered %d wakes, want 0", len(msg.msgs))
	}
	if st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("status = %q, want active", st.subs["sub_test1"].Status)
	}
}

func TestPRSubscriptionGreenFiresOnce(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	prURL := "https://github.com/mer/repo/pull/12"
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIPassed))

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(prURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("green checks delivered %d wakes, want 1", len(msg.msgs))
	}
	if !strings.Contains(msg.msgs[0], "PR watch fired (ci_passed)") || !strings.Contains(msg.msgs[0], prURL) {
		t.Fatalf("green wake wrong: %q", msg.msgs[0])
	}
	sub := st.subs["sub_test1"]
	if sub.Status != domain.PRSubscriptionFired || sub.FiredEvent != domain.PREventCIPassed {
		t.Fatalf("watch = %s/%s, want fired/ci_passed", sub.Status, sub.FiredEvent)
	}
	if sub.ClosedAt.IsZero() {
		t.Fatal("fired watch has no closed_at")
	}

	// A repeated event on the same poll cycle delivers nothing further: the
	// watch closed after its one delivery.
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(prURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("repeated green delivered %d wakes total, want 1", len(msg.msgs))
	}
}

func TestPRSubscriptionGreenSatisfiesCIFinished(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || st.subs["sub_test1"].FiredEvent != domain.PREventCIFinished {
		t.Fatalf("ci_finished watch: msgs=%d event=%q", len(msg.msgs), st.subs["sub_test1"].FiredEvent)
	}
}

func TestPRSubscriptionRedFiresWithCheckNames(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	prURL := "https://github.com/mer/repo/pull/12"
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFailed))
	// The watch wake is asserted in isolation: the independent auto-inject CI
	// nudge stays off so its delivery does not count in the same message list.
	st.prPolicies[prURL] = false

	obs := watchObservation(prURL, "a111111111111111111111111111111111111111", "failing", "a111111111111111111111111111111111111111")
	obs.CI.FailedChecks = []ports.SCMCheckObservation{{Name: "go test", Status: string(domain.PRCheckFailed)}}
	if err := m.ApplySCMObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("red checks delivered %d wakes, want 1", len(msg.msgs))
	}
	if !strings.Contains(msg.msgs[0], "PR watch fired (ci_failed)") || !strings.Contains(msg.msgs[0], "go test") {
		t.Fatalf("red wake wrong: %q", msg.msgs[0])
	}
	if st.subs["sub_test1"].FiredEvent != domain.PREventCIFailed {
		t.Fatalf("event = %q, want ci_failed", st.subs["sub_test1"].FiredEvent)
	}
}

func TestPRSubscriptionUnsubscribedOutcomeKeepsWatch(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	prURL := "https://github.com/mer/repo/pull/12"
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFailed))
	st.prPolicies[prURL] = false

	// A green run concludes nothing for a watch that only asked for failures.
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(prURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("green fired a failure-only watch: msgs=%d status=%s", len(msg.msgs), st.subs["sub_test1"].Status)
	}

	obs := watchObservation(prURL, "a111111111111111111111111111111111111111", "failing", "a111111111111111111111111111111111111111")
	if err := m.ApplySCMObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || st.subs["sub_test1"].FiredEvent != domain.PREventCIFailed {
		t.Fatalf("later red did not fire: msgs=%d event=%q", len(msg.msgs), st.subs["sub_test1"].FiredEvent)
	}
}

func TestPRSubscriptionStaleCheckFactsKeepWaiting(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	// Green checks that describe another commit say nothing about the watched
	// head, and the PR still points at it: wait, never infer success.
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "passing", "b222222222222222222222222222222222222222")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("stale green concluded the watch: msgs=%d status=%s", len(msg.msgs), st.subs["sub_test1"].Status)
	}
}

func TestPRSubscriptionSupersededHeadDeliversNoticeOnce(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	prURL := "https://github.com/mer/repo/pull/12"
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	// The PR moved to b2… and its green checks describe b2…: the watched head
	// can never conclude, so the watch reports superseded instead of inferring
	// the green result onto it.
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(prURL, "b222222222222222222222222222222222222222", "passing", "b222222222222222222222222222222222222222")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || !strings.Contains(msg.msgs[0], "superseded") {
		t.Fatalf("supersede wake wrong: msgs=%d", len(msg.msgs))
	}
	if !strings.Contains(msg.msgs[0], "b222222") || !strings.Contains(msg.msgs[0], "a111111") {
		t.Fatalf("supersede notice missing heads: %q", msg.msgs[0])
	}
	if st.subs["sub_test1"].FiredEvent != domain.PREventSuperseded || st.subs["sub_test1"].Status != domain.PRSubscriptionFired {
		t.Fatalf("watch = %s/%s, want fired/superseded", st.subs["sub_test1"].Status, st.subs["sub_test1"].FiredEvent)
	}

	// No further poll re-delivers the notice: the watch closed.
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(prURL, "b222222222222222222222222222222222222222", "pending", "b222222222222222222222222222222222222222")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("supersede re-delivered: %d wakes total", len(msg.msgs))
	}
}

func TestPRSubscriptionCanceledNeverFires(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	// The user cancels the watch while CI runs.
	sub := st.subs["sub_test1"]
	sub.Status = domain.PRSubscriptionCanceled
	sub.ClosedAt = m.clock()
	st.subs[sub.ID] = sub

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(sub.PRURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("canceled watch delivered %d wakes", len(msg.msgs))
	}
	if st.subs[sub.ID].Status != domain.PRSubscriptionCanceled {
		t.Fatalf("status = %q, want canceled", st.subs[sub.ID].Status)
	}
}

func TestPRSubscriptionFiresAcrossDaemonRestart(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = idleWatcher("w-1")
	prURL := "https://github.com/mer/repo/pull/12"
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	// The daemon restarts: a fresh manager over the same store, empty in-memory
	// dedup and a new messenger. The persisted watch still fires, once.
	msg := &fakeMessenger{}
	m := New(st, msg, WithClock(func() time.Time { return time.Now().UTC() }))

	obs := watchObservation(prURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")
	if err := m.ApplySCMObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if st.subs["sub_test1"].Status != domain.PRSubscriptionFired || st.subs["sub_test1"].FiredEvent != domain.PREventCIFinished {
		t.Fatalf("restarted daemon watch = %s/%s, want fired/ci_finished", st.subs["sub_test1"].Status, st.subs["sub_test1"].FiredEvent)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("restarted daemon delivered %d wakes, want 1", len(msg.msgs))
	}

	// A second manager (another restart) sees only the closed watch: nothing
	// re-fires.
	after := st.subs["sub_test1"]
	m2 := New(st, &fakeMessenger{}, WithClock(func() time.Time { return time.Now().UTC() }))
	if err := m2.ApplySCMObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	closed := st.subs["sub_test1"]
	if closed.Status != after.Status || closed.FiredEvent != after.FiredEvent || !closed.ClosedAt.Equal(after.ClosedAt) {
		t.Fatal("closed watch mutated after restart")
	}
}

func TestPRSubscriptionNoChecksAfterGraceFiresFinished(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	m, st, msg := newManager(WithClock(clock))
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("first no-checks poll concluded immediately: msgs=%d status=%s", len(msg.msgs), st.subs["sub_test1"].Status)
	}
	if st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatal("no-checks baseline was not recorded")
	}

	// Still inside the grace period: nothing.
	now = now.Add(domain.PRSubscriptionNoChecksGrace / 2)
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("grace period delivered %d wakes", len(msg.msgs))
	}

	// Past the grace period the watch concludes: no checks ran.
	now = now.Add(domain.PRSubscriptionNoChecksGrace)
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || st.subs["sub_test1"].FiredEvent != domain.PREventCIFinished {
		t.Fatalf("no-checks conclusion: msgs=%d event=%q", len(msg.msgs), st.subs["sub_test1"].FiredEvent)
	}
	if !strings.Contains(msg.msgs[0], "No CI checks ran") {
		t.Fatalf("no-checks wake wrong: %q", msg.msgs[0])
	}
}

func TestPRSubscriptionInterveningPendingResetsNoChecksGrace(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	m, st, msg := newManager(WithClock(clock))
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatal("no-checks baseline was not recorded")
	}

	// A known-pending observation proves the watched head has checks: the
	// durable timer cannot carry across it.
	now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "pending", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if !st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() || st.subs["sub_test1"].Baseline.NoChecksHead != "" {
		t.Fatal("intervening pending did not reset the no-checks baseline")
	}

	// The grace now measures an uninterrupted no-checks run.
	now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatalf("second no-checks run: msgs=%d baseline=%v", len(msg.msgs), st.subs["sub_test1"].Baseline.NoChecksAt.IsZero())
	}

	// Still inside the fresh grace period: the stale timer would have fired here.
	now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("stale grace timer fired: %d wakes", len(msg.msgs))
	}

	// Past the fresh grace period the watch concludes.
	now = now.Add(domain.PRSubscriptionNoChecksGrace)
	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "none", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || st.subs["sub_test1"].FiredEvent != domain.PREventCIFinished {
		t.Fatalf("fresh no-checks conclusion: msgs=%d event=%q", len(msg.msgs), st.subs["sub_test1"].FiredEvent)
	}
}

// deferredNoChecksFixture seeds a manual-only session whose every delivery is
// refused by the authorization guard, so a subscribed outcome leaves the watch
// active with a deferred wake.
func deferredNoChecksFixture(t *testing.T) (*Manager, *fakeStore, *fakeMessenger, *time.Time, string) {
	t.Helper()
	st := newFakeStore()
	protected := idleWatcher("manual-1")
	protected.Metadata.RuntimeLaunchID = domain.ManualClaudeLaunchPrefix + "1"
	st.sessions["manual-1"] = protected
	head := "a111111111111111111111111111111111111111"
	sub := watchSub("manual-1", head, domain.PREventCIFinished)
	seedWatch(t, st, sub)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	msg := &fakeMessenger{}
	m := New(st, msg, WithClock(func() time.Time { return now }))
	return m, st, msg, &now, sub.PRURL
}

func TestPRSubscriptionDeferredRedResetsNoChecksGrace(t *testing.T) {
	m, st, msg, now, prURL := deferredNoChecksFixture(t)
	head := "a111111111111111111111111111111111111111"
	// The watch wake is asserted in isolation: the independent legacy
	// auto-inject CI nudge stays off so its own delivery path does not
	// interfere with the deferred grace assertions.
	st.prPolicies[prURL] = false

	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatal("no-checks baseline was not recorded")
	}

	// A failing run the guard defers still proves the head has checks: the
	// durable timer cannot carry across it, wake or no wake.
	*now = now.Add(time.Minute)
	obs := watchObservation(prURL, head, "failing", head)
	obs.CI.FailedChecks = []ports.SCMCheckObservation{{Name: "go test", Status: string(domain.PRCheckFailed)}}
	if err := m.ApplySCMObservation(ctx, "manual-1", obs); err != nil {
		t.Fatal(err)
	}
	if !st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() || st.subs["sub_test1"].Baseline.NoChecksHead != "" {
		t.Fatal("deferred red did not reset the no-checks baseline")
	}
	if st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("deferred red closed the watch: %q", st.subs["sub_test1"].Status)
	}

	// The stale timer must not conclude "no checks ran" off the old record.
	*now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatalf("stale timer concluded on the second none: msgs=%d", len(msg.msgs))
	}

	*now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("fresh grace fired early: %d wakes", len(msg.msgs))
	}

	// Past the fresh grace period the watch concludes — and the conclusion is
	// itself deferred behind the authorization guard: no wake to the protected
	// session, the watch stays open for a later poll, "no checks ran" never
	// rides a stale record.
	*now = now.Add(domain.PRSubscriptionNoChecksGrace)
	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("conclusion delivered to the protected session: msgs=%d status=%s", len(msg.msgs), st.subs["sub_test1"].Status)
	}
}

func TestPRSubscriptionDeferredGreenResetsNoChecksGrace(t *testing.T) {
	m, st, msg, now, prURL := deferredNoChecksFixture(t)
	head := "a111111111111111111111111111111111111111"
	// The watch only asked for failures, so a green run is an unsubscribed
	// outcome: the watch stays open either way.
	sub := st.subs["sub_test1"]
	sub.Events = []domain.PRSubscriptionEvent{domain.PREventCIFailed}
	st.subs["sub_test1"] = sub

	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatal("no-checks baseline was not recorded")
	}

	// A deferred green still proves the head has checks.
	*now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "passing", head)); err != nil {
		t.Fatal(err)
	}
	if !st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() || st.subs["sub_test1"].Baseline.NoChecksHead != "" {
		t.Fatal("deferred green did not reset the no-checks baseline")
	}
	if st.subs["sub_test1"].Status != domain.PRSubscriptionActive {
		t.Fatalf("unsubscribed green closed the watch: %q", st.subs["sub_test1"].Status)
	}

	// The stale timer must not conclude "no checks ran" off the old record.
	*now = now.Add(time.Minute)
	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("stale timer concluded on the second none: %d wakes", len(msg.msgs))
	}

	*now = now.Add(domain.PRSubscriptionNoChecksGrace)
	if err := m.ApplySCMObservation(ctx, "manual-1", watchObservation(prURL, head, "none", head)); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs["sub_test1"].Baseline.NoChecksAt.IsZero() {
		t.Fatalf("fresh grace window: msgs=%d baseline=%v", len(msg.msgs), st.subs["sub_test1"].Baseline.NoChecksAt.IsZero())
	}
}

func TestPRSubscriptionSettledPRClosesWatchSilently(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	seedWatch(t, st, watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIFinished))

	obs := watchObservation(st.subs["sub_test1"].PRURL, "a111111111111111111111111111111111111111", "pending", "a111111111111111111111111111111111111111")
	obs.PR.State = "merged"
	obs.PR.Merged = true
	if err := m.ApplySCMObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("merged PR delivered %d wakes", len(msg.msgs))
	}
	if st.subs["sub_test1"].Status != domain.PRSubscriptionCanceled {
		t.Fatalf("watch = %q, want canceled", st.subs["sub_test1"].Status)
	}
}

func TestPRSubscriptionDeliversNote(t *testing.T) {
	m, st, msg := newManager()
	st.sessions["w-1"] = idleWatcher("w-1")
	sub := watchSub("w-1", "a111111111111111111111111111111111111111", domain.PREventCIPassed)
	sub.Note = "wake me when CI is green"
	seedWatch(t, st, sub)

	if err := m.ApplySCMObservation(ctx, "w-1", watchObservation(sub.PRURL, "a111111111111111111111111111111111111111", "passing", "a111111111111111111111111111111111111111")); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || !strings.Contains(msg.msgs[0], "wake me when CI is green") {
		t.Fatalf("note missing from wake: %v", msg.msgs)
	}
}

func TestPRSubscriptionDeniedDeliveryKeepsWatchAndIndependentReactions(t *testing.T) {
	st := newFakeStore()
	// A manual-only Claude session before its authorization gate: every guard
	// write is refused with SuppressedStartupPending/ErrAgentAuthRequired. The
	// refusal is an expected state, not a failure.
	protected := idleWatcher("manual-1")
	protected.Metadata.RuntimeLaunchID = domain.ManualClaudeLaunchPrefix + "1"
	st.sessions["manual-1"] = protected
	st.sessions["w-1"] = idleWatcher("w-1")

	prURL := "https://github.com/mer/repo/pull/12"
	head := "a111111111111111111111111111111111111111"
	// The protected session's watch was created first, so the evaluation loop
	// reaches it before the independent one.
	denied := watchSub("manual-1", head, domain.PREventCIFinished)
	denied.ID = "sub_denied"
	denied.CreatedAt = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	seedWatch(t, st, denied)
	normal := watchSub("w-1", head, domain.PREventCIFinished)
	normal.ID = "sub_normal"
	normal.CreatedAt = time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)
	seedWatch(t, st, normal)

	sink := &fakeNotificationSink{}
	m := New(st, &fakeMessenger{},
		WithClock(func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) }),
		WithNotificationSink(sink))

	obs := watchObservation(prURL, head, "passing", head)
	obs.Mergeability.State = "mergeable"

	// One observation reacting on the protected session: its watch stays
	// deferred behind the guard, the independent watch on the same PR still
	// fires, and the notification reaction still runs.
	if err := m.ApplySCMObservation(ctx, "manual-1", obs); err != nil {
		t.Fatalf("a denied delivery made the observation fatal: %v", err)
	}
	if st.subs["sub_denied"].Status != domain.PRSubscriptionActive {
		t.Fatalf("denied watch status = %q, want still active", st.subs["sub_denied"].Status)
	}
	if st.subs["sub_normal"].Status != domain.PRSubscriptionFired || st.subs["sub_normal"].FiredEvent != domain.PREventCIFinished {
		t.Fatalf("independent watch = %s/%s, want fired/ci_finished", st.subs["sub_normal"].Status, st.subs["sub_normal"].FiredEvent)
	}
	if len(sink.intents) == 0 {
		t.Fatal("the observation's notification reaction was skipped")
	}
}

func TestPRSubscriptionGuardStoreErrorIsObservableButNotStarving(t *testing.T) {
	st := newFakeStore()
	// The guard cannot read this session: a real store error, distinct from
	// the expected authorization refusal.
	st.getSessionErrs["broken-1"] = fmt.Errorf("store read failed")
	st.sessions["broken-1"] = idleWatcher("broken-1")
	st.sessions["w-1"] = idleWatcher("w-1")

	prURL := "https://github.com/mer/repo/pull/12"
	head := "a111111111111111111111111111111111111111"
	broken := watchSub("broken-1", head, domain.PREventCIFinished)
	broken.ID = "sub_broken"
	broken.CreatedAt = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	seedWatch(t, st, broken)
	normal := watchSub("w-1", head, domain.PREventCIFinished)
	normal.ID = "sub_normal"
	normal.CreatedAt = time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)
	seedWatch(t, st, normal)

	m := New(st, &fakeMessenger{}, WithClock(func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) }))

	// The observation reacts on the healthy session, and the PR's watch list
	// reaches both watches. The broken watch's guard read fails: the store
	// error surfaces to the observer (the poll retries it), but the unrelated
	// watch still had its pass.
	err := m.ApplySCMObservation(ctx, "w-1", watchObservation(prURL, head, "passing", head))
	if err == nil || !strings.Contains(err.Error(), "store read failed") {
		t.Fatalf("err = %v, want the guard store error observable", err)
	}
	if st.subs["sub_broken"].Status != domain.PRSubscriptionActive {
		t.Fatalf("broken watch status = %q, want still active", st.subs["sub_broken"].Status)
	}
	if st.subs["sub_normal"].Status != domain.PRSubscriptionFired {
		t.Fatalf("unrelated watch status = %q, want fired despite the store error", st.subs["sub_normal"].Status)
	}
}

// A combined provider fact is already persisted before the watch callback. Use
// the real lifecycle manager/guard/dedup path and its existing fake store.
func reviewWatchFixture(t *testing.T, st *fakeStore, now time.Time) (domain.PRSubscription, ports.SCMObservation) {
	t.Helper()
	head := strings.Repeat("a", 40)
	sub := watchSub("w-1", head, domain.PREventReviewDecided)
	sub.CreatedAt = now.Add(-time.Minute)
	st.sessions["w-1"] = idleWatcher("w-1")
	st.prs["w-1"] = []domain.PullRequest{{URL: sub.PRURL, SessionID: "w-1", HeadSHA: head, Review: domain.ReviewApproved, Number: 12, Provider: "github", Host: "github.com", Repo: "mer/repo", ProviderID: "PR_12"}}
	st.prPolicies[sub.PRURL] = false
	seedWatch(t, st, sub)
	obs := watchObservation(sub.PRURL, head, "pending", head)
	obs.ObservedAt = now
	obs.Provider, obs.Host, obs.Repo = "github", "github.com", "mer/repo"
	obs.PR.ProviderID = "PR_12"
	obs.Review = ports.SCMReviewObservation{
		CurrentPRHeadObserved: true,
		Decision:              string(domain.ReviewApproved),
		Reviews:               []ports.SCMReviewSummaryObservation{{ID: "review-1", Author: "reviewer", State: string(domain.ReviewApproved), TargetSHA: head, SubmittedAt: now.Add(-time.Second)}},
	}
	return sub, obs
}

func TestPRReviewWatchExactOwnedFactDedupsAcrossSubscriptionsAndRestart(t *testing.T) {
	now := time.Now().UTC()
	m, st, msg := newManager(WithClock(func() time.Time { return now }))
	sub, obs := reviewWatchFixture(t, st, now)
	duplicate := sub
	duplicate.ID = "sub_duplicate"
	seedWatch(t, st, duplicate)

	if err := m.ApplySCMObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || !strings.Contains(msg.msgs[0], "review_decided") || !strings.Contains(msg.msgs[0], "not authority to merge") {
		t.Fatalf("wakes = %v, want one informational review wake", msg.msgs)
	}
	for _, id := range []string{sub.ID, duplicate.ID} {
		if st.subs[id].FiredEvent != domain.PREventReviewDecided || st.subs[id].Status != domain.PRSubscriptionFired {
			t.Fatalf("watch %s did not close as fired", id)
		}
	}
	// A repeated registration that survived a failed close/restart still
	// shares the persisted provider-review event signature.
	late := sub
	late.ID = "sub_restarted"
	seedWatch(t, st, late)
	nextMsg := &fakeMessenger{}
	next := New(st, nextMsg, WithClock(func() time.Time { return now }))
	if err := next.ApplyPRReviewWatchObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(nextMsg.msgs) != 0 || st.subs[late.ID].Status != domain.PRSubscriptionFired {
		t.Fatalf("restart replayed or lost accounted event: messages=%d status=%s", len(nextMsg.msgs), st.subs[late.ID].Status)
	}
}

func TestPRReviewWatchRejectsUnknownForeignStaleAndPartialProof(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name         string
		mutate       func(*fakeStore, *domain.PRSubscription, *ports.SCMObservation) domain.SessionID
		wantCanceled bool
	}{
		{"foreign subscription", func(_ *fakeStore, sub *domain.PRSubscription, _ *ports.SCMObservation) domain.SessionID {
			sub.SessionID = "foreign"
			return "w-1"
		}, false},
		{"foreign observed owner", func(_ *fakeStore, _ *domain.PRSubscription, _ *ports.SCMObservation) domain.SessionID {
			return "foreign"
		}, false},
		{"changed persisted owner", func(st *fakeStore, _ *domain.PRSubscription, _ *ports.SCMObservation) domain.SessionID {
			st.prs["w-1"][0].SessionID = "foreign"
			return "w-1"
		}, false},
		{"cached review only", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.CurrentPRHeadObserved = false
			return "w-1"
		}, false},
		{"partial review", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Partial = true
			return "w-1"
		}, false},
		{"failed provider review", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Error = fmt.Errorf("unavailable")
			return "w-1"
		}, false},
		{"zero head", func(st *fakeStore, sub *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.HeadSHA = strings.Repeat("0", 40)
			st.prs["w-1"][0].HeadSHA = o.PR.HeadSHA
			sub.HeadSHA = o.PR.HeadSHA
			o.Review.Reviews[0].TargetSHA = o.PR.HeadSHA
			return "w-1"
		}, false},
		{"conflicting provider", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Provider = "gitlab"
			return "w-1"
		}, false},
		{"conflicting host", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Host = "other.example"
			return "w-1"
		}, false},
		{"conflicting repo", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Repo = "other/repo"
			return "w-1"
		}, false},
		{"conflicting PR id", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.ProviderID = "PR_other"
			return "w-1"
		}, false},
		{"conflicting PR number", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.Number++
			return "w-1"
		}, false},
		{"unknown head", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.HeadSHA = ""
			return "w-1"
		}, false},
		{"old review head", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Reviews[0].TargetSHA = strings.Repeat("b", 40)
			return "w-1"
		}, false},
		{"missing target proof", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Reviews[0].TargetSHA = ""
			return "w-1"
		}, false},
		{"aggregate only", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Reviews = nil
			return "w-1"
		}, false},
		{"old review before watch", func(_ *fakeStore, sub *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Reviews[0].SubmittedAt = sub.CreatedAt
			return "w-1"
		}, false},
		{"future review timestamp", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.Review.Reviews[0].SubmittedAt = o.ObservedAt.Add(time.Second)
			return "w-1"
		}, false},
		{"draft", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.Draft = true
			return "w-1"
		}, false},
		{"new head not persisted", func(_ *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.HeadSHA = strings.Repeat("b", 40)
			return "w-1"
		}, false},
		{"new head supersedes", func(st *fakeStore, _ *domain.PRSubscription, o *ports.SCMObservation) domain.SessionID {
			o.PR.HeadSHA = strings.Repeat("b", 40)
			st.prs["w-1"][0].HeadSHA = o.PR.HeadSHA
			return "w-1"
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, msg := newManager(WithClock(func() time.Time { return now }))
			sub, obs := reviewWatchFixture(t, st, now)
			owner := tc.mutate(st, &sub, &obs)
			seedWatch(t, st, sub)
			if err := m.ApplyPRReviewWatchObservation(ctx, owner, obs); err != nil {
				t.Fatal(err)
			}
			want := domain.PRSubscriptionActive
			if tc.wantCanceled {
				want = domain.PRSubscriptionCanceled
			}
			if len(msg.msgs) != 0 || st.subs[sub.ID].Status != want {
				t.Fatalf("invalid proof yielded %d wakes/status %s, want none/%s", len(msg.msgs), st.subs[sub.ID].Status, want)
			}
		})
	}
}

func TestPRReviewWatchChangesRequestedIsInformationalAndGuardDeferred(t *testing.T) {
	now := time.Now().UTC()
	m, st, msg := newManager(WithClock(func() time.Time { return now }))
	sub, obs := reviewWatchFixture(t, st, now)
	st.prs["w-1"][0].Review = domain.ReviewChangesRequest
	obs.Review.Decision = string(domain.ReviewChangesRequest)
	obs.Review.Reviews[0].State = obs.Review.Decision
	rec := st.sessions["w-1"]
	rec.Metadata.RuntimeLaunchID = domain.ManualClaudeLaunchPrefix + "1"
	st.sessions["w-1"] = rec
	if err := m.ApplyPRReviewWatchObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 || st.subs[sub.ID].Status != domain.PRSubscriptionActive {
		t.Fatal("authorization refusal did not hold the watch")
	}
	st.sessions["w-1"] = idleWatcher("w-1")
	if err := m.ApplyPRReviewWatchObservation(ctx, "w-1", obs); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 || st.subs[sub.ID].FiredEvent != domain.PREventReviewDecided {
		t.Fatal("qualifying unchanged retry lost the review wake")
	}
}
