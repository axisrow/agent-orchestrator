package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

func subscriptionService(st *fakeStore, backgroundCI bool) *Service {
	svc := NewWithDeps(Deps{Store: st})
	svc.SetBackgroundCIEnabled(func(context.Context) bool { return backgroundCI })
	return svc
}

func subscriptionSession(id domain.SessionID) domain.SessionRecord {
	return domain.SessionRecord{
		ID: id, ProjectID: "proj",
		Activity:      domain.Activity{State: domain.ActivityIdle, LastActivityAt: time.Now()},
		FirstSignalAt: time.Now(),
	}
}

func TestCreatePRSubscriptionRefusedWhileBackgroundCIOff(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	st.prs["w-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1}}
	svc := subscriptionService(st, false)

	_, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events: []domain.PRSubscriptionEvent{domain.PREventCIFinished},
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "BACKGROUND_CI_DISABLED" || apiErr.Kind != apierr.KindConflict {
		t.Fatalf("err = %v, want BACKGROUND_CI_DISABLED conflict", err)
	}
	if len(st.subscriptions) != 0 {
		t.Fatalf("disabled gate stored %d subscriptions", len(st.subscriptions))
	}
}

func TestCreatePRSubscriptionResolvesOwnOpenPRAndExactHead(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	head := "a111111111111111111111111111111111111111"
	st.prs["w-1"] = []domain.PullRequest{{
		URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1, HeadSHA: head,
	}}
	svc := subscriptionService(st, true)

	res, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events:  []domain.PRSubscriptionEvent{domain.PREventCIFinished, domain.PREventCIFinished},
		Note:    "wake me",
		HeadSHA: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Subscription.HeadSHA != head {
		t.Fatalf("head = %q, want the watched commit", res.Subscription.HeadSHA)
	}
	if res.Subscription.Status != domain.PRSubscriptionActive {
		t.Fatalf("status = %q, want active", res.Subscription.Status)
	}
	if len(res.Subscription.Events) != 1 || res.Subscription.Events[0] != domain.PREventCIFinished {
		t.Fatalf("events = %v, want normalized to one ci_finished", res.Subscription.Events)
	}
	if res.CurrentHeadSHA != head || res.CurrentCI != "" {
		t.Fatalf("current state = %q/%q, want head %q", res.CurrentCI, res.CurrentReview, head)
	}
}

func TestCreatePRSubscriptionFallsBackToPRHead(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	head := "b222222222222222222222222222222222222222"
	st.prs["w-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1, HeadSHA: head}}
	svc := subscriptionService(st, true)

	res, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events: []domain.PRSubscriptionEvent{domain.PREventCIPassed},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Subscription.HeadSHA != head {
		t.Fatalf("head = %q, want the PR's current head %q", res.Subscription.HeadSHA, head)
	}
}

func TestCreatePRSubscriptionRejectsBadInput(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	st.prs["w-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1, HeadSHA: "b222222222222222222222222222222222222222"}}
	svc := subscriptionService(st, true)

	if _, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{}); err == nil {
		t.Fatal("empty events accepted")
	}
	if _, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events: []domain.PRSubscriptionEvent{"approved"},
	}); err == nil {
		t.Fatal("unknown event accepted")
	}
	if _, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events:  []domain.PRSubscriptionEvent{domain.PREventCIFinished},
		HeadSHA: "abc123",
	}); err == nil {
		t.Fatal("short head SHA accepted")
	}
}

func TestCreatePRSubscriptionRefusesAnUnresolvableHead(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	// A PR row the enricher has not filled in yet: no head to watch. Creating
	// the watch anyway would give it an empty head that never evaluates while
	// silently holding one of the session's 25 slots.
	st.prs["w-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1}}
	svc := subscriptionService(st, true)

	_, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events: []domain.PRSubscriptionEvent{domain.PREventCIFinished},
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "PR_HEAD_UNKNOWN" {
		t.Fatalf("err = %v, want PR_HEAD_UNKNOWN", err)
	}
	if len(st.subscriptions) != 0 {
		t.Fatalf("unresolvable head stored %d subscriptions", len(st.subscriptions))
	}
}

func TestCancelPRSubscriptionIsOwnerScoped(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	st.prs["w-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1, HeadSHA: "a111111111111111111111111111111111111111"}}
	svc := subscriptionService(st, true)

	created, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events: []domain.PRSubscriptionEvent{domain.PREventCIFinished},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.CancelPRSubscription(context.Background(), "w-2", created.Subscription.ID); err == nil {
		t.Fatal("another session canceled a foreign watch")
	}

	canceled, err := svc.CancelPRSubscription(context.Background(), "w-1", created.Subscription.ID)
	if err != nil {
		t.Fatal(err)
	}
	if canceled.Status != domain.PRSubscriptionCanceled || canceled.ClosedAt.IsZero() {
		t.Fatalf("canceled watch = %s closed=%v, want canceled with a time", canceled.Status, !canceled.ClosedAt.IsZero())
	}

	again, err := svc.CancelPRSubscription(context.Background(), "w-1", created.Subscription.ID)
	if err != nil || again.Status != domain.PRSubscriptionCanceled {
		t.Fatalf("second cancel: %v %s", err, again.Status)
	}
}

func TestMarkWatchedPRsSetsWatchingFact(t *testing.T) {
	st := newFakeStore()
	st.sessions["w-1"] = subscriptionSession("w-1")
	head := "a111111111111111111111111111111111111111"
	stale := "b222222222222222222222222222222222222222"
	st.prs["w-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", SessionID: "w-1", Number: 1, HeadSHA: head}}
	svc := subscriptionService(st, true)

	if _, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{
		Events: []domain.PRSubscriptionEvent{domain.PREventCIFinished},
	}); err != nil {
		t.Fatal(err)
	}

	// The wait fact is exact-head: a watch labels only the PR whose current
	// head is the commit the watch was created for. A stale watch (the PR
	// moved on) and an unknown PR head must never read as waiting.
	prs := []domain.PRFacts{
		{URL: "https://github.com/o/r/pull/1", HeadSHA: head, CI: domain.CIPending, Draft: true},
		{URL: "https://github.com/o/r/pull/1", HeadSHA: stale, CI: domain.CIPending},
		{URL: "https://github.com/o/r/pull/1", HeadSHA: "", CI: domain.CIPending},
		{URL: "https://github.com/o/r/pull/2", CI: domain.CIPending},
	}
	watched := svc.watchedPRURLsForSessions(context.Background(), []domain.SessionID{"w-1"})
	markWatchedPRs(prs, watched["w-1"])
	if !prs[0].WatchingCI {
		t.Fatal("current-head watch missing the waiting fact")
	}
	if prs[1].WatchingCI {
		t.Fatal("stale watch labeled the moved-on PR as waiting")
	}
	if prs[2].WatchingCI {
		t.Fatal("unknown PR head labeled as waiting")
	}
	if prs[3].WatchingCI {
		t.Fatal("unwatched PR got the waiting fact")
	}

	// The derivation reads the watched PR's facts directly: with two open PRs
	// the aggregator would let the unwatched one speak for the session.
	status := deriveStatus(subscriptionSession("w-1"), prs[:1], nil, time.Now(), false)
	if status != domain.SessionStatus(contract.StatusWaitingCI) {
		t.Fatalf("status = %q, want waiting_for_ci", status)
	}
}

func TestCreateReviewWatchRequiresOwnedCurrentFullHead(t *testing.T) {
	head := "a111111111111111111111111111111111111111"
	other := "b222222222222222222222222222222222222222"
	url := "https://github.com/o/r/pull/1"
	for _, tc := range []struct {
		name            string
		owner           domain.SessionID
		head, requested string
		events          []domain.PRSubscriptionEvent
		want            bool
	}{
		{"owned exact", "w-1", head, head, []domain.PRSubscriptionEvent{domain.PREventReviewDecided}, true},
		{"foreign", "w-2", head, head, []domain.PRSubscriptionEvent{domain.PREventReviewDecided}, false},
		{"stale", "w-1", head, other, []domain.PRSubscriptionEvent{domain.PREventReviewDecided}, false},
		{"unknown", "w-1", "", head, []domain.PRSubscriptionEvent{domain.PREventReviewDecided}, false},
		{"zero", "w-1", "0000000000000000000000000000000000000000", "0000000000000000000000000000000000000000", []domain.PRSubscriptionEvent{domain.PREventReviewDecided}, false},
		{"mixed", "w-1", head, head, []domain.PRSubscriptionEvent{domain.PREventReviewDecided, domain.PREventCIPassed}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.sessions["w-1"] = subscriptionSession("w-1")
			st.prs[tc.owner] = []domain.PullRequest{{URL: url, SessionID: tc.owner, Number: 1, HeadSHA: tc.head}}
			svc := subscriptionService(st, true)
			_, err := svc.CreatePRSubscription(context.Background(), "w-1", CreatePRSubscriptionInput{PR: url, HeadSHA: tc.requested, Events: tc.events})
			if (err == nil) != tc.want || (len(st.subscriptions) == 1) != tc.want {
				t.Fatalf("watch admitted=%v stored=%d want %v", err == nil, len(st.subscriptions), tc.want)
			}
			if tc.want {
				watched := svc.watchedPRURLsForSessions(context.Background(), []domain.SessionID{"w-1"})
				if len(watched["w-1"]) != 0 {
					t.Fatal("review watch was projected as WaitingCI")
				}
			}
		})
	}
}
