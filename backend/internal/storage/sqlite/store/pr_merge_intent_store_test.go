package store_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func TestPRMergeIntentOnePendingAndDurableReadback(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	seedProject(t, s, "repo")
	session, err := s.CreateSession(ctx, sampleRecord("repo"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	scope := store.PRMergeIntentScope{Provider: "github", Host: "github.com", RepositoryID: "repo-stable-1", TargetBranch: "main"}
	base := strings.Repeat("a", 40)
	mk := func(n int, head string, scope store.PRMergeIntentScope) (store.PRMergeIntent, domain.PullRequest) {
		p := domain.PullRequest{URL: fmt.Sprintf("https://github.com/fixture/%s/pull/%d", scope.RepositoryID, n), SessionID: session.ID, Number: n,
			Provider: scope.Provider, Host: scope.Host, Repo: "fixture/" + scope.RepositoryID, ProviderID: fmt.Sprintf("pr-stable-%d", n), TargetBranch: scope.TargetBranch,
			HeadSHA: strings.Repeat(head, 40), BaseSHA: base, ObservedAt: now, UpdatedAt: now}
		i := store.PRMergeIntent{ID: fmt.Sprintf("intent-%d", n), Scope: scope, PRProviderID: p.ProviderID, Number: n, Head: p.HeadSHA, Base: p.BaseSHA,
			EvidenceDigest: strings.Repeat("c", 64), ObservedAt: now, ReservedAt: now}
		return i, p
	}
	first, firstPR := mk(1, "b", scope)
	next, nextPR := mk(2, "d", scope)
	otherScope := scope
	otherScope.RepositoryID = "repo-stable-2"
	otherScope.Host = "github.enterprise.invalid"
	other, otherPR := mk(3, "e", otherScope)
	for _, p := range []domain.PullRequest{firstPR, nextPR, otherPR} {
		if err := s.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	type result struct {
		i   store.PRMergeIntent
		ok  bool
		err error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, i := range []store.PRMergeIntent{first, next} {
		wg.Add(1)
		go func(i store.PRMergeIntent) {
			defer wg.Done()
			<-start
			ok, err := s.ReservePRMergeIntent(ctx, i)
			results <- result{i, ok, err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	var pending store.PRMergeIntent
	for r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.ok {
			if pending.ID != "" {
				t.Fatal("two unresolved intents in one scope")
			}
			pending = r.i
		}
	}
	if pending.ID == "" {
		t.Fatal("no intent")
	}
	if got, ok, err := s.PendingPRMergeIntent(ctx, scope); err != nil || !ok || got.ID != pending.ID {
		t.Fatalf("pending: %+v %v %v", got, ok, err)
	}
	if ok, err := s.ReservePRMergeIntent(ctx, pending); ok || err != nil {
		t.Fatalf("same request replay: %v %v", ok, err)
	}
	if ok, err := s.ReservePRMergeIntent(ctx, other); !ok || err != nil {
		t.Fatalf("independent host: %v %v", ok, err)
	}
	alias := next
	if pending.ID == next.ID {
		alias = first
	}
	alias.ID = "alias-intent"
	alias.Scope.RepositoryID = "unverified-alias"
	if ok, err := s.ReservePRMergeIntent(ctx, alias); ok || err != nil {
		t.Fatalf("same host alias duplicated pending: %v %v", ok, err)
	}
	if got, ok, err := s.PendingPRMergeIntent(ctx, alias.Scope); err != nil || !ok || got.ID != pending.ID || got.Scope != scope {
		t.Fatalf("alias did not recover original intent: %+v %v %v", got, ok, err)
	}
	loser := next
	p := firstPR
	if pending.ID == next.ID {
		loser = first
		p = nextPR
	}
	at := now.Add(time.Minute)
	read := store.PRMergeReadback{IntentID: pending.ID, Scope: pending.Scope, PRProviderID: pending.PRProviderID, Number: pending.Number,
		Head: pending.Head, Base: strings.Repeat("f", 40), ObservedAt: at, Authoritative: true}
	// Open readback after an arbitrarily delayed response cannot release.
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, at.Add(time.Hour)); ok || err != nil {
		t.Fatalf("open readback: %v %v", ok, err)
	}
	if ok, err := s.ReservePRMergeIntent(ctx, loser); ok || err != nil {
		t.Fatalf("duplicate scope after timeout: %v %v", ok, err)
	}
	read.Merged = true
	read.MergeCommit = strings.Repeat("1", 40)
	read.ProviderState = "MERGED"
	read.TerminalAt = at.Add(-time.Second)
	// A claimed provider result without durable PR persistence cannot release.
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, at); ok || err != nil {
		t.Fatalf("unpersisted readback: %v %v", ok, err)
	}
	// A manual/external merge of another head is reconciled, never credited AO.
	read.Head = strings.Repeat("2", 40)
	p.HeadSHA = read.Head
	p.Merged = true
	p.MergeCommitSHA = read.MergeCommit
	p.ProviderState = "MERGED"
	p.MergedAtProvider = read.TerminalAt
	p.ObservedAt = at
	p.UpdatedAt = at
	if err := s.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	wrong := read
	wrong.Scope.RepositoryID = "foreign"
	if ok, err := s.ReconcilePRMergeIntent(ctx, wrong, at); ok || err != nil {
		t.Fatalf("foreign readback: %v %v", ok, err)
	}
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, at); ok || err != nil {
		t.Fatalf("terminal flag with stale base settled: %v %v", ok, err)
	}
	// Late OPEN poll carries latest base, but sticky stored merged state/head/commit.
	lateOpen := p
	lateOpen.Merged = false
	lateOpen.ProviderState = "OPEN"
	lateOpen.BaseSHA = read.Base
	lateOpen.ObservedAt = at.Add(time.Nanosecond)
	lateOpen.UpdatedAt = lateOpen.ObservedAt
	if err := s.WriteSCMObservation(ctx, lateOpen, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchPRSeen(ctx, p.URL, at.Add(2*time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, at.Add(2*time.Nanosecond)); ok || err != nil {
		t.Fatalf("sticky late-open row settled: %v %v", ok, err)
	}
	// A new readback at a later observer time may not borrow LastSeenAt.
	p.BaseSHA = read.Base
	p.ObservedAt = at.Add(time.Nanosecond)
	p.UpdatedAt = p.ObservedAt
	if err := s.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	read.ObservedAt = at.Add(2 * time.Nanosecond)
	if err := s.TouchPRSeen(ctx, p.URL, read.ObservedAt); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, read.ObservedAt); ok || err != nil {
		t.Fatalf("LastSeen-only proof settled: %v %v", ok, err)
	}
	p.ObservedAt = read.ObservedAt
	p.UpdatedAt = p.ObservedAt
	if err := s.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, p.ObservedAt); !ok || err != nil {
		t.Fatalf("confirmed full readback: %v %v", ok, err)
	}
	if ok, err := s.ReconcilePRMergeIntent(ctx, read, at); ok || err != nil {
		t.Fatalf("duplicate settlement: %v %v", ok, err)
	}
	if _, ok, err := s.PendingPRMergeIntent(ctx, scope); ok || err != nil {
		t.Fatalf("scope still occupied: %v %v", ok, err)
	}
	// Another candidate must carry the new base and fresh proof. For this
	// fixture the local PR is still old-base, so mismatched reservation denies.
	if ok, err := s.ReservePRMergeIntent(ctx, loser); ok || err != nil {
		t.Fatalf("pre-settlement snapshot reused: %v %v", ok, err)
	}
	loser.ID = "fresh-intent"
	loser.Base = read.Base
	loser.ObservedAt = at.Add(3 * time.Nanosecond)
	loser.ReservedAt = loser.ObservedAt
	if ok, err := s.ReservePRMergeIntent(ctx, loser); ok || err != nil {
		t.Fatalf("stale local base: %v %v", ok, err)
	}
	nextObserved := nextPR
	if loser.Number == firstPR.Number {
		nextObserved = firstPR
	}
	nextObserved.BaseSHA = loser.Base
	nextObserved.ObservedAt = loser.ObservedAt
	nextObserved.UpdatedAt = loser.ObservedAt
	if err := s.WriteSCMObservation(ctx, nextObserved, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ReservePRMergeIntent(ctx, loser); !ok || err != nil {
		t.Fatalf("fresh current-base reservation: %v %v", ok, err)
	}
}
