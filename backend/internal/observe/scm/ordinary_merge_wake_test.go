package scm

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestOrdinaryMergeWakeAfterCommittedPRCursor(t *testing.T) {
	for _, name := range []string{"first cursor", "unchanged seen", "changed PR"} {
		t.Run(name, func(t *testing.T) {
			store := testStoreWithSession()
			local := knownPR(1)
			if name == "first cursor" {
				local.LastSeenAt = time.Time{}
			} else {
				local.LastSeenAt = time.Unix(1, 0).UTC()
			}
			current := testObs(1)
			if name == "changed PR" {
				current.PR.Title = "changed title"
			}
			store.prs["p-1"] = []domain.PullRequest{local}
			provider := &fakeProvider{repoGuards: map[string]ports.SCMGuardResult{prKey(testRepo, 0): {ETag: "v2"}}, openPRs: map[string][]ports.SCMPRObservation{prKey(testRepo, 0): {{ProviderID: "PR_stable_1", URL: "https://github.com/o/r/pull/1", Number: 1, SourceBranch: "feat", HeadRepo: "o/r", TargetBranch: "main", HeadSHA: "sha1"}}}, observations: map[string]ports.SCMObservation{prKey(testRepo, 1): current}}
			now := time.Unix(3, 0).UTC()
			obs := newTestObserver(store, provider, &fakeLifecycle{}, now)
			wakes := 0
			obs.prCommitted = func(id domain.SessionID, url string) {
				wakes++
				if id != "p-1" || url != local.URL || !store.seenAt[url].Equal(now) {
					t.Errorf("wake before committed cursor or wrong scope: %s %s", id, url)
				}
			}
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := 1
			if name == "unchanged seen" {
				want = 0
			}
			if wakes != want {
				t.Fatalf("wakes=%d want %d", wakes, want)
			}
		})
	}
}
