package integration

import (
	"errors"
	"testing"
	"time"

	scmmulti "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/multi"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	scmobserve "github.com/aoagents/agent-orchestrator/backend/internal/observe/scm"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestSCMObserverOlderSameHeadDoesNotRefreshReadiness(t *testing.T) {
	ctx := t.Context()
	const url = "https://github.com/octocat/hello/pull/42"
	const head = "deadbeef"
	f := newSCMFixture(t, "feat/x")
	f.provider.detected["feat/x"] = detectedPR(url, 42, "feat/x", "main", head)
	now := f.now
	multi := scmmulti.New(scmmulti.NamedProvider{Key: "github", Provider: f.provider})
	observer := scmobserve.New(multi, f.store, f.lcm, scmobserve.Config{
		ScopedIdentityResolver: multi,
		Clock:                  func() time.Time { return now },
	})
	poll := func(obs ports.SCMObservation) domain.PullRequest {
		t.Helper()
		f.provider.observations[42] = obs
		f.provider.reviews[42] = obs.Review
		if err := observer.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		pr, ok, err := f.store.GetPR(ctx, url)
		if err != nil || !ok {
			t.Fatalf("GetPR: ok=%v err=%v", ok, err)
		}
		return pr
	}
	red := failingSCMObservation(url, 42, head, "build failed")
	red.PR.UpdatedAtProvider = now
	red.Review.Decision = string(domain.ReviewChangesRequest)
	before := poll(red)
	if before.HeadSHA != head || !before.UpdatedAtProvider.Equal(now) ||
		before.CI != domain.CIFailing || before.Review != domain.ReviewChangesRequest || !before.LastSeenAt.Equal(now) {
		t.Fatalf("initial observation: %+v", before)
	}

	// A later poll returns a provider snapshot predating the failing build.
	now = now.Add(time.Minute)
	green := openSCMObservation(url, 42, head, "feat/x", "main", domain.MergeMergeable)
	green.PR.UpdatedAtProvider = red.PR.UpdatedAtProvider.Add(-time.Minute)
	green.Review.Decision = string(domain.ReviewApproved)
	checkRejected := func(snapshot ports.SCMObservation) {
		t.Helper()
		got := poll(snapshot)
		if got.HeadSHA != head || got.CI != before.CI || got.Review != before.Review || got.Mergeability != before.Mergeability ||
			!got.LastSeenAt.Equal(before.LastSeenAt) || !got.UpdatedAtProvider.Equal(before.UpdatedAtProvider) ||
			!got.CIObservedAt.Equal(before.CIObservedAt) || !got.ReviewObservedAt.Equal(before.ReviewObservedAt) {
			t.Errorf("snapshot at %v changed readiness: CI=%s review=%s merge=%s seen=%v provider=%v",
				snapshot.PR.UpdatedAtProvider, got.CI, got.Review, got.Mergeability, got.LastSeenAt, got.UpdatedAtProvider)
		}
		checks, err := f.store.ListChecks(ctx, url)
		if err != nil || len(checks) != 1 || checks[0].Conclusion != "failure" {
			t.Errorf("checks after stale snapshot: %+v err=%v", checks, err)
		}
	}
	checkRejected(green)

	// An incomplete response must not erase the established provider clock.
	now = now.Add(time.Minute)
	green.PR.UpdatedAtProvider = time.Time{}
	checkRejected(green)
	if failures := observer.ReadinessFailures([]string{url}); failures[url].Attempts != 2 {
		t.Errorf("expected both rejected polls to remain pending: %+v", failures)
	}

	// The slow review refresh is now due, but the full PR/CI refresh is
	// still backing off. Do not treat cached PR facts as fresh or clear the
	// pending readiness failure just because the review endpoint responds.
	now = now.Add(time.Second)
	checkRejected(green)
	if failures := observer.ReadinessFailures([]string{url}); failures[url].Attempts != 2 {
		t.Errorf("review-only fallback cleared readiness: %+v", failures)
	}

	// Identical green facts are legitimate once the provider catches up.
	now = now.Add(time.Minute)
	green.PR.UpdatedAtProvider = now
	recovered := poll(green)
	if recovered.CI != domain.CIPassing || recovered.Review != domain.ReviewApproved || !recovered.LastSeenAt.Equal(now) {
		t.Fatalf("recovery: %+v", recovered)
	}
	if failures := observer.ReadinessFailures([]string{url}); len(failures) != 0 {
		t.Fatalf("recovery left stale readiness failures: %+v", failures)
	}
}

func TestSCMObserverReviewOnlyCannotClearPRFetchFailure(t *testing.T) {
	ctx := t.Context()
	const url = "https://github.com/octocat/hello/pull/42"
	const head = "deadbeef"
	f := newSCMFixture(t, "feat/x")
	f.provider.detected["feat/x"] = detectedPR(url, 42, "feat/x", "main", head)
	now := f.now
	multi := scmmulti.New(scmmulti.NamedProvider{Key: "github", Provider: f.provider})
	observer := scmobserve.New(multi, f.store, f.lcm, scmobserve.Config{
		ScopedIdentityResolver: multi,
		Clock:                  func() time.Time { return now },
	})
	poll := func() domain.PullRequest {
		t.Helper()
		if err := observer.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		pr, ok, err := f.store.GetPR(ctx, url)
		if err != nil || !ok {
			t.Fatalf("GetPR: ok=%v err=%v", ok, err)
		}
		return pr
	}
	red := failingSCMObservation(url, 42, head, "build failed")
	red.PR.UpdatedAtProvider = now
	red.Review.Decision = string(domain.ReviewChangesRequest)
	f.provider.observations[42], f.provider.reviews[42] = red, red.Review
	before := poll()
	if before.CI != domain.CIFailing || before.Review != domain.ReviewChangesRequest || !before.LastSeenAt.Equal(now) {
		t.Fatalf("initial observation: %+v", before)
	}

	// The review endpoint still responds when the PR/CI read fails.
	f.provider.observations[42] = ports.SCMObservation{Error: errors.New("PR endpoint unavailable")}
	for i := range 2 {
		if i == 1 {
			// Exercise both unchanged and newly persisted review-only results.
			review := red.Review
			review.Threads = []ports.SCMReviewThreadObservation{{ID: "t1", Path: "main.go", Line: 1}}
			f.provider.reviews[42] = review
		}
		now = now.Add(scmobserve.DefaultReviewInterval)
		got := poll()
		if i == 1 && !got.ReviewObservedAt.Equal(now) {
			t.Errorf("review update lost during PR outage: %v", got.ReviewObservedAt)
		}
		if !got.LastSeenAt.Equal(before.LastSeenAt) || got.CI != before.CI || got.Review != before.Review {
			t.Errorf("review-only poll refreshed failed snapshot: seen=%v CI=%s review=%s", got.LastSeenAt, got.CI, got.Review)
		}
	}
	if failures := observer.ReadinessFailures([]string{url}); failures[url].Attempts != 2 {
		t.Errorf("lost PR failures: %+v", failures)
	}

	// A successful full fetch can confirm unchanged facts and clear backoff.
	now = now.Add(scmobserve.DefaultReviewInterval)
	f.provider.observations[42] = red
	if got := poll(); !got.LastSeenAt.Equal(now) || len(observer.ReadinessFailures([]string{url})) != 0 {
		t.Fatalf("full refresh did not restore readiness: seen=%v", got.LastSeenAt)
	}
}
