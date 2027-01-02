package scmwebhook

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

type scriptedClaims struct {
	claims              []Claim
	reads               int
	completed, released []string
	completeRefused     bool
	onClaim             func()
}

func (s *scriptedClaims) Claim(_ context.Context, _ time.Duration) (Claim, bool, error) {
	s.reads++
	if len(s.claims) == 0 {
		return Claim{}, false, nil
	}
	c := s.claims[0]
	s.claims = s.claims[1:]
	if s.onClaim != nil {
		s.onClaim()
	}
	return c, true, nil
}

func (s *scriptedClaims) Complete(_ context.Context, c Claim) (bool, error) {
	if s.completeRefused {
		return false, nil
	}
	s.completed = append(s.completed, c.Token)
	return true, nil
}

func (s *scriptedClaims) Release(_ context.Context, c Claim) (bool, error) {
	s.released = append(s.released, c.Token)
	return true, nil
}

type refreshFixture struct {
	tracked      []TrackedPullRequest
	refreshes    []int
	reads        int
	trackedError bool
	outcomes     map[int]RefreshEvidence
	failNumber   int
}

func (f *refreshFixture) Tracked(_ context.Context, _ int64) ([]TrackedPullRequest, error) {
	f.reads++
	if f.trackedError {
		return nil, errors.New("synthetic read failure")
	}
	return f.tracked, nil
}

func (f *refreshFixture) Refresh(_ context.Context, _ int64, number int) (RefreshEvidence, error) {
	f.refreshes = append(f.refreshes, number)
	if number == f.failNumber {
		return RefreshEvidence{}, errors.New("synthetic unavailable")
	}
	return f.outcomes[number], nil
}

func claimFixture(id, token string, numbers ...int) Claim {
	return Claim{Receipt: Receipt{RepositoryID: 42, DeliveryID: id, Numbers: numbers}, Token: token, LeaseExpiresAt: time.Now().Add(time.Minute)}
}

func freshFixture(number int) RefreshEvidence {
	return RefreshEvidence{RepositoryID: 42, Number: number, ProviderPRID: "fixture-pr", HeadSHA: shaA, BaseSHA: shaB, Known: true}
}

func readerFixture() *refreshFixture {
	return &refreshFixture{tracked: []TrackedPullRequest{{RepositoryID: 42, Number: 1}, {RepositoryID: 42, Number: 2}, {RepositoryID: 43, Number: 3}}, outcomes: map[int]RefreshEvidence{1: freshFixture(1), 2: freshFixture(2)}}
}

func TestConsumerOnlyExplicitWakeAndAllTargets(t *testing.T) {
	s := &scriptedClaims{claims: []Claim{claimFixture("a", "token-a", 1, 2, 2, 3)}}
	reader := readerFixture()
	c := NewConsumer(s, reader)
	if s.reads != 0 || reader.reads != 0 {
		t.Fatal("constructor started processing")
	}
	got, err := c.Wake(t.Context())
	if err != nil || got != (WakeResult{Claimed: 1, Completed: 1}) || !reflect.DeepEqual(reader.refreshes, []int{1, 2}) || !reflect.DeepEqual(s.completed, []string{"token-a"}) {
		t.Fatalf("pass=%+v err=%v refreshes=%v complete=%v", got, err, reader.refreshes, s.completed)
	}
	// A repeated ingress ID already durably completed is not claimable.
	got, err = c.Recover(t.Context())
	if err != nil || got != (WakeResult{}) || len(reader.refreshes) != 2 {
		t.Fatalf("explicit recovery: %+v %v", got, err)
	}
}

func TestConsumerRetainsUnknownLeaseAndContinuesOtherReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*refreshFixture)
	}{
		{"unknown", func(f *refreshFixture) { f.outcomes[1] = RefreshEvidence{} }},
		{"wrong repository", func(f *refreshFixture) { r := freshFixture(1); r.RepositoryID = 43; f.outcomes[1] = r }},
		{"wrong number", func(f *refreshFixture) { f.outcomes[1] = freshFixture(2) }},
		{"empty provider PR identity", func(f *refreshFixture) { r := freshFixture(1); r.ProviderPRID = " "; f.outcomes[1] = r }},
		{"unknown head", func(f *refreshFixture) { r := freshFixture(1); r.HeadSHA = ""; f.outcomes[1] = r }},
		{"read failure", func(f *refreshFixture) { f.failNumber = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedClaims{claims: []Claim{claimFixture("a", "old", 1), claimFixture("b", "next", 2)}}
			reader := readerFixture()
			tc.change(reader)
			c := NewConsumer(s, reader)
			got, err := c.Wake(t.Context())
			if err != nil || got != (WakeResult{Claimed: 2, Completed: 1, Deferred: 1}) || !reflect.DeepEqual(s.completed, []string{"next"}) || len(s.released) != 0 {
				t.Fatalf("failed refresh incorrectly settled: result=%+v err=%v completed=%v released=%v", got, err, s.completed, s.released)
			}
			// A later explicit reconnect can recover the same delivery after
			// its store lease expires. It uses a fresh claim, not old token.
			s.claims = []Claim{claimFixture("a", "new", 1)}
			reader.outcomes[1] = freshFixture(1)
			reader.failNumber = 0
			got, err = c.Recover(t.Context())
			if err != nil || got != (WakeResult{Claimed: 1, Completed: 1}) || !reflect.DeepEqual(s.completed, []string{"next", "new"}) {
				t.Fatalf("recovery: %+v %v", got, err)
			}
		})
	}
}

func TestConsumerNoFalseCompletion(t *testing.T) {
	t.Run("unknown tracked state", func(t *testing.T) {
		s := &scriptedClaims{claims: []Claim{claimFixture("a", "token", 1)}}
		f := readerFixture()
		f.trackedError = true
		got, err := NewConsumer(s, f).Wake(t.Context())
		if err != nil || got != (WakeResult{Claimed: 1, Deferred: 1}) || len(f.refreshes) != 0 || len(s.completed) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})
	t.Run("stale settlement", func(t *testing.T) {
		s := &scriptedClaims{claims: []Claim{claimFixture("a", "token", 1)}, completeRefused: true}
		got, err := NewConsumer(s, readerFixture()).Wake(t.Context())
		if !errors.Is(err, ErrInboxUnavailable) || got != (WakeResult{Claimed: 1, Deferred: 1}) {
			t.Fatalf("%+v %v", got, err)
		}
	})
	t.Run("expired before handler", func(t *testing.T) {
		claim := claimFixture("a", "token", 1)
		claim.LeaseExpiresAt = time.Now().Add(-time.Second)
		s := &scriptedClaims{claims: []Claim{claim}}
		f := readerFixture()
		got, err := NewConsumer(s, f).Wake(t.Context())
		if !errors.Is(err, ErrInboxUnavailable) || got != (WakeResult{Claimed: 1, Deferred: 1}) || f.reads != 0 || len(s.completed) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})
	t.Run("cancellation before handler releases only claim", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &scriptedClaims{claims: []Claim{claimFixture("a", "token", 1), claimFixture("b", "other", 2)}, onClaim: cancel}
		f := readerFixture()
		got, err := NewConsumer(s, f).Wake(ctx)
		if !errors.Is(err, context.Canceled) || got != (WakeResult{Claimed: 1, Deferred: 1}) || f.reads != 0 || !reflect.DeepEqual(s.released, []string{"token"}) || s.reads != 1 {
			t.Fatalf("%+v %v", got, err)
		}
	})
	t.Run("same failed delivery not retried within one pass", func(t *testing.T) {
		s := &scriptedClaims{claims: []Claim{claimFixture("a", "old", 1), claimFixture("a", "reissued", 1)}}
		f := readerFixture()
		f.failNumber = 1
		got, err := NewConsumer(s, f).Wake(t.Context())
		if err != nil || got != (WakeResult{Claimed: 2, Deferred: 2}) || !reflect.DeepEqual(f.refreshes, []int{1}) || len(s.completed) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})
}

func TestConsumerBoundedContinuationAndNoIdlePoll(t *testing.T) {
	s := &scriptedClaims{claims: []Claim{claimFixture("a", "one", 1), claimFixture("b", "two", 2)}}
	f := readerFixture()
	c := NewConsumer(s, f)
	c.maxClaims = 1
	got, err := c.Wake(t.Context())
	if err != nil || got != (WakeResult{Claimed: 1, Completed: 1, More: true}) || s.reads != 1 {
		t.Fatalf("first: %+v %v", got, err)
	}
	// Nothing performs further work until the caller explicitly continues.
	if len(s.claims) != 1 || len(f.refreshes) != 1 {
		t.Fatal("implicit continuation")
	}
	got, err = c.Wake(t.Context())
	if err != nil || got != (WakeResult{Claimed: 1, Completed: 1, More: true}) || s.reads != 2 {
		t.Fatalf("next: %+v %v", got, err)
	}
	got, err = c.Wake(t.Context())
	if err != nil || got != (WakeResult{}) || s.reads != 3 {
		t.Fatalf("idle: %+v %v", got, err)
	}
}

type serialRefreshFixture struct {
	entered chan int
	release chan struct{}
	active  atomic.Int32
	overlap atomic.Bool
}

func (f *serialRefreshFixture) Tracked(_ context.Context, _ int64) ([]TrackedPullRequest, error) {
	return []TrackedPullRequest{{RepositoryID: 42, Number: 1}, {RepositoryID: 42, Number: 2}}, nil
}

func (f *serialRefreshFixture) Refresh(ctx context.Context, _ int64, number int) (RefreshEvidence, error) {
	if f.active.Add(1) != 1 {
		f.overlap.Store(true)
	}
	defer f.active.Add(-1)
	select {
	case f.entered <- number:
	case <-ctx.Done():
		return RefreshEvidence{}, ctx.Err()
	}
	select {
	case <-f.release:
	case <-ctx.Done():
		return RefreshEvidence{}, ctx.Err()
	}
	return freshFixture(number), nil
}

func TestConsumerConcurrentWakeSerializesWithoutLosingCommittedHint(t *testing.T) {
	s := &scriptedClaims{claims: []Claim{claimFixture("a", "one", 1), claimFixture("b", "two", 2)}}
	f := &serialRefreshFixture{entered: make(chan int), release: make(chan struct{})}
	c := NewConsumer(s, f)
	c.maxClaims = 1
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		value WakeResult
		err   error
	}
	results := make(chan result, 2)
	wake := func() { v, err := c.Wake(ctx); results <- result{v, err} }
	read := func() int {
		select {
		case n := <-f.entered:
			return n
		case <-ctx.Done():
			t.Fatal("no refresh")
			return 0
		}
	}
	release := func() {
		select {
		case f.release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("no handler")
		}
	}
	go wake()
	if n := read(); n != 1 {
		t.Fatalf("first=%d", n)
	}
	go wake()
	release()
	if n := read(); n != 2 {
		t.Fatalf("second=%d", n)
	}
	release()
	for range 2 {
		select {
		case r := <-results:
			if r.err != nil || r.value != (WakeResult{Claimed: 1, Completed: 1, More: true}) {
				t.Fatalf("%+v %v", r.value, r.err)
			}
		case <-ctx.Done():
			t.Fatal("wake did not finish")
		}
	}
	if f.overlap.Load() || !reflect.DeepEqual(s.completed, []string{"one", "two"}) {
		t.Fatalf("overlap=%v completed=%v", f.overlap.Load(), s.completed)
	}
}
