package sshcatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	one = "h_11111111-1111-1111-1111-111111111111"
	two = "h_22222222-2222-2222-2222-222222222222"
)

var local = Target{Host: "127.0.0.1", Port: 17843, User: "fixture"}
var other = Target{Host: "qa.example.invalid", Port: 2222, User: "fixture", Profile: "pilot"}

type verification struct {
	target   Target
	expected string
}

func TestVerifiedRegistrationPersistsAndRefreshPins(t *testing.T) {
	dir := t.TempDir()
	var calls []verification
	verify := func(_ context.Context, target Target, expected string) (Identity, error) {
		calls = append(calls, verification{target, expected})
		return Identity{HostID: one, APIVersion: 1}, nil
	}
	catalog, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.List()) != 0 {
		t.Fatal("new directory was not empty")
	}
	entry, err := catalog.Register(context.Background(), local, "Local QA")
	if err != nil || entry.HostID != one {
		t.Fatalf("register: %v", err)
	}
	if len(calls) != 1 || calls[0] != (verification{local, ""}) {
		t.Fatalf("wrong initial verification: %v", calls)
	}
	path := filepath.Join(dir, fileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":1,"hosts":[{"hostId":"` + one + `","host":"127.0.0.1","port":17843,"user":"fixture","label":"Local QA"}]}`
	if string(data) != want {
		t.Fatalf("unexpected persisted schema: %s", data)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		t.Fatal("catalog not owner-only")
	}
	reopened, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reopened.Get("local qa"); err != nil || got != entry {
		t.Fatalf("get: %v", err)
	}
	if got, err := reopened.Refresh(context.Background(), one); err != nil || got != entry {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := reopened.Register(context.Background(), local, "Local QA"); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || calls[1] != (verification{local, one}) || calls[2] != (verification{local, one}) || len(reopened.List()) != 1 {
		t.Fatalf("not pinned/idempotent: %v", calls)
	}
	listedCopy := reopened.List()
	listedCopy[0].Label = "changed"
	if got, _ := reopened.Get(one); got.Label != "Local QA" {
		t.Fatal("list mutated internal state")
	}
	if err := reopened.Remove(one); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Refresh(context.Background(), one); !errors.Is(err, ErrUnknown) {
		t.Fatal("late refresh recreated removed host")
	}
	empty, err := Open(dir, verify)
	if err != nil || len(empty.List()) != 0 || len(calls) != 3 {
		t.Fatal("removal should persist without remote call")
	}
}

func TestRefusalDoesNotPersistOrFallback(t *testing.T) {
	dir := t.TempDir()
	id := Identity{HostID: one, APIVersion: 1}
	var calls []verification
	var failure error
	catalog, err := Open(dir, func(_ context.Context, target Target, expected string) (Identity, error) {
		calls = append(calls, verification{target, expected})
		return id, failure
	})
	if err != nil {
		t.Fatal(err)
	}
	failure = errors.New("synthetic sensitive stderr")
	if _, err := catalog.Register(context.Background(), local, "QA"); !errors.Is(err, ErrUnverified) || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unexpected verifier error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, fileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed verification wrote state")
	}
	failure = nil
	if _, err := catalog.Register(context.Background(), local, "QA"); err != nil {
		t.Fatal(err)
	}
	id.HostID = two
	if _, err := catalog.Refresh(context.Background(), one); !errors.Is(err, ErrUnverified) {
		t.Fatal("replaced host accepted")
	}
	if _, err := catalog.Register(context.Background(), local, "QA"); !errors.Is(err, ErrUnverified) {
		t.Fatal("replacement changed pin")
	}
	id.HostID = one
	if _, err := catalog.Register(context.Background(), other, "QA"); !errors.Is(err, ErrConflict) {
		t.Fatal("same AO identity at a new address accepted")
	}
	if _, err := catalog.Refresh(context.Background(), "unknown"); !errors.Is(err, ErrUnknown) {
		t.Fatal("unknown identity resolved")
	}
	if len(calls) != 5 || calls[2] != (verification{local, one}) || calls[3] != (verification{local, one}) || calls[4] != (verification{other, ""}) {
		t.Fatalf("unexpected contact/fallback: %v", calls)
	}
	if got := catalog.List(); len(got) != 1 || got[0].HostID != one || got[0].Target != local {
		t.Fatal("failed checks changed catalog")
	}
}

func TestAmbiguousLabelAndCaseAlias(t *testing.T) {
	calls := 0
	catalog, err := Open(t.TempDir(), func(_ context.Context, target Target, _ string) (Identity, error) {
		calls++
		if target == local {
			return Identity{HostID: one, APIVersion: 1}, nil
		}
		return Identity{HostID: two, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = catalog.Register(context.Background(), local, "build"); err != nil {
		t.Fatal(err)
	}
	if _, err = catalog.Register(context.Background(), other, "BUILD"); err != nil {
		t.Fatal(err)
	}
	if _, err = catalog.Refresh(context.Background(), "build"); !errors.Is(err, ErrAmbiguous) {
		t.Fatal("ambiguous label resolved")
	}
	alias := other
	alias.Host = "QA.example.invalid"
	if _, err = catalog.Register(context.Background(), alias, "new"); !errors.Is(err, ErrConflict) {
		t.Fatal("case alias registered")
	}
	if calls != 2 {
		t.Fatal("ambiguous selector or case alias made a request")
	}
	if e, err := catalog.Get(two); err != nil || e.Target != other {
		t.Fatal("exact ID not deterministic")
	}
}

func TestInvalidInputNeverInvokesVerification(t *testing.T) {
	catalog, err := Open(t.TempDir(), func(context.Context, Target, string) (Identity, error) {
		t.Fatal("invalid input reached verifier")
		return Identity{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []Target{{"-oProxyCommand=bad", 22, "fixture", ""}, {"https://a", 22, "fixture", ""}, {"127.1", 22, "fixture", ""}, {"[::1]", 22, "fixture", ""}, {"127.0.0.1", 0, "fixture", ""}, {"127.0.0.1", 65536, "fixture", ""}, {"127.0.0.1", 22, "a@b", ""}, {"a\n.example", 22, "fixture", ""}, {"", 22, "fixture", ""}} {
		if _, err := catalog.Register(context.Background(), target, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid target accepted: %#v", target)
		}
	}
	for _, label := range []string{"bad\nlabel", "\u200bhidden", " padded", strings.Repeat("a", 129)} {
		if _, err := catalog.Register(context.Background(), local, label); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid label accepted")
		}
	}
}

func TestWrongVersionAndCancelledVerification(t *testing.T) {
	var id Identity
	calls := 0
	catalog, err := Open(t.TempDir(), func(context.Context, Target, string) (Identity, error) { calls++; return id, nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Identity{{HostID: one, APIVersion: 2}, {HostID: "fake", APIVersion: 1}, {HostID: strings.ToUpper(one), APIVersion: 1}} {
		id = bad
		if _, err := catalog.Register(context.Background(), local, ""); !errors.Is(err, ErrUnverified) {
			t.Fatal("invalid identity accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := catalog.Register(ctx, local, ""); !errors.Is(err, ErrUnverified) || calls != 3 {
		t.Fatal("cancelled request invoked verifier")
	}
}

func TestInvalidStorageFailsClosed(t *testing.T) {
	entry := `{"hostId":"` + one + `","host":"127.0.0.1","port":17843,"user":"fixture"}`
	for name, data := range map[string]string{
		"truncated": `{"version":1,`, "wrong-version": `{"version":2,"hosts":[]}`, "unknown-key": `{"version":1,"hosts":[{"token":"not-a-real-secret"}]}`, "null": `{"version":1,"hosts":null}`, "trailing": `{"version":1,"hosts":[]} {}`, "duplicate-id": `{"version":1,"hosts":[` + entry + `,` + entry + `]}`, "duplicate-target": `{"version":1,"hosts":[` + entry + `,` + strings.Replace(entry, one, two, 1) + `]}`, "oversize": strings.Repeat("a", maxBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, fileName), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir, func(context.Context, Target, string) (Identity, error) {
				t.Fatal("storage read invoked verifier")
				return Identity{}, nil
			}); !errors.Is(err, ErrStorage) {
				t.Fatal("corrupt storage treated as empty")
			}
		})
	}
}

func TestFailedSaveDoesNotChangeMemory(t *testing.T) {
	dir := t.TempDir()
	catalog, err := Open(dir, func(context.Context, Target, string) (Identity, error) {
		return Identity{HostID: one, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, fileName), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Register(context.Background(), local, ""); !errors.Is(err, ErrStorage) || len(catalog.List()) != 0 {
		t.Fatal("failed write mutated memory")
	}
}

func TestConcurrentRepeatedRegistrationHasOneRecord(t *testing.T) {
	var pinned int
	catalog, err := Open(t.TempDir(), func(_ context.Context, _ Target, expected string) (Identity, error) {
		if expected == one {
			pinned++
		}
		return Identity{HostID: one, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := catalog.Register(context.Background(), local, "QA"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if pinned != 11 || len(catalog.List()) != 1 {
		t.Fatal("concurrent registration created duplicates")
	}
}

func TestDesktopExpectedIdentityRefusesBeforePersistenceAndPreservesCLILabel(t *testing.T) {
	var calls []verification
	id := two
	c, err := Open(t.TempDir(), func(_ context.Context, target Target, expected string) (Identity, error) {
		calls = append(calls, verification{target, expected})
		return Identity{HostID: id, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RegisterExpected(context.Background(), local, nil, one); !errors.Is(err, ErrUnverified) || len(c.List()) != 0 {
		t.Fatal("Desktop observed host A but daemon persisted B")
	}
	id = one
	if _, err := c.Register(context.Background(), local, "CLI label"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RegisterExpected(context.Background(), local, nil, two); !errors.Is(err, ErrConflict) || len(calls) != 2 {
		t.Fatal("conflicting Desktop pin reached transport")
	}
	if e, err := c.RegisterExpected(context.Background(), local, nil, one); err != nil || e.Label != "CLI label" {
		t.Fatal("Desktop refresh lost CLI label")
	}
	if len(calls) != 3 || calls[2] != (verification{local, one}) {
		t.Fatal("missing exact expected pin")
	}
}

func TestSnapshotProjectionRequiresCompleteEvidence(t *testing.T) {
	id := Identity{HostID: one, APIVersion: 1}
	catalog, err := Open(t.TempDir(), func(context.Context, Target, string) (Identity, error) { return id, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Register(context.Background(), local, "QA"); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.ReadSnapshot(context.Background(), one); !errors.Is(err, ErrUnverified) {
		t.Fatal("missing projection counted as empty snapshot")
	}
	id.Projection = &SnapshotProjection{Projects: []ProjectSummary{}, Sessions: []SessionSummary{}}
	result, err := catalog.ReadSnapshot(context.Background(), one)
	if err != nil || result.Projects == nil || result.Sessions == nil {
		t.Fatal("verified empty result rejected")
	}
	id.Projection = &SnapshotProjection{Projects: []ProjectSummary{{ID: "p", Name: "Fixture"}}, Sessions: []SessionSummary{{ID: "s", ProjectID: "p"}}}
	result, err = catalog.ReadSnapshot(context.Background(), one)
	if err != nil {
		t.Fatal(err)
	}
	result.Projects[0].Name = "changed"
	if id.Projection.Projects[0].Name != "Fixture" {
		t.Fatal("returned projection aliased verifier data")
	}
}

func TestRemovedImmutableIDNeverFallsBackToAnotherHostLabel(t *testing.T) {
	ctx := context.Background()
	targetB := Target{Host: "127.0.0.1", Port: 17844, User: "fixture"}
	calls := 0
	c, err := Open(t.TempDir(), func(_ context.Context, target Target, _ string) (Identity, error) {
		calls++
		id := one
		if target == targetB {
			id = two
		}
		return Identity{HostID: id, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Register(ctx, local, "A"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Register(ctx, targetB, one); err != nil {
		t.Fatal(err)
	}
	if err = c.Remove(one); err != nil {
		t.Fatal(err)
	}
	before := calls
	got, err := c.Refresh(ctx, one)
	if !errors.Is(err, ErrUnknown) || calls != before {
		t.Fatalf("stale immutable identity contacted a different host: got=%+v err=%v calls=%d->%d", got, err, before, calls)
	}
	if _, err := c.Get(one); !errors.Is(err, ErrUnknown) {
		t.Fatalf("stale immutable identity resolved another host: %v", err)
	}
	if _, err := c.ReadSnapshot(ctx, one); !errors.Is(err, ErrUnknown) || calls != before {
		t.Fatalf("stale immutable snapshot contacted another host: err=%v calls=%d->%d", err, before, calls)
	}
	if got, err := c.Refresh(ctx, two); err != nil || got.HostID != two || calls != before+1 {
		t.Fatalf("actual immutable identity must still resolve: got=%+v err=%v calls=%d", got, err, calls)
	}
}

func TestFourHostsPersistProfilesAndIsolation(t *testing.T) {
	dir := t.TempDir()
	targets := []Target{local, other, {Host: "windows.example.invalid", Port: 22, User: "fixture", Profile: "windows-pilot"}, {Host: "vps.example.invalid", Port: 2222, User: "fixture", Profile: "pilot"}}
	ids := []string{one, two, "h_33333333-3333-3333-3333-333333333333", "h_44444444-4444-4444-4444-444444444444"}
	unavailable := false
	var calls []verification
	verify := func(_ context.Context, target Target, expected string) (Identity, error) {
		calls = append(calls, verification{target, expected})
		for i, t := range targets {
			if target == t {
				if unavailable && i == 2 {
					return Identity{}, ErrUnverified
				}
				return Identity{HostID: ids[i], APIVersion: 1}, nil
			}
		}
		return Identity{}, ErrUnverified
	}
	c, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	for i, target := range targets {
		if got, err := c.Register(context.Background(), target, ids[i]); err != nil || got.HostID != ids[i] {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	c, err = Open(dir, verify)
	if err != nil || len(c.List()) != 4 {
		t.Fatalf("reopen: %v", err)
	}
	for i, e := range c.List() {
		if e.Target != targets[i] || e.HostID != ids[i] {
			t.Fatal("wrong restored target")
		}
	}
	unavailable = true
	if _, err = c.Refresh(context.Background(), ids[2]); !errors.Is(err, ErrUnverified) || len(c.List()) != 4 {
		t.Fatal("offline removed host or accepted wrong identity")
	}
	if _, err = c.Refresh(context.Background(), ids[3]); err != nil || calls[len(calls)-1] != (verification{targets[3], ids[3]}) {
		t.Fatal("independent host not selected")
	}
	wrong := targets[2]
	wrong.Profile = "pilot"
	previous := len(calls)
	if _, err = c.Register(context.Background(), wrong, "wrong"); !errors.Is(err, ErrConflict) || len(calls) != previous {
		t.Fatal("profile replacement contacted SSH")
	}
	if err = c.Remove(ids[2]); err != nil {
		t.Fatal(err)
	}
	c, err = Open(dir, verify)
	if err != nil || len(c.List()) != 3 {
		t.Fatal("forget not durable")
	}
	if _, err = c.Refresh(context.Background(), ids[2]); !errors.Is(err, ErrUnknown) || len(calls) != previous {
		t.Fatal("forgotten host contacted")
	}
}

func TestStalledHostDoesNotBlockIndependentCatalogOperations(t *testing.T) {
	for _, operation := range []string{"register", "refresh", "snapshot"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			var stall atomic.Bool
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			third := Target{Host: "third.example.invalid", Port: 22, User: "fixture", Profile: "pilot"}
			thirdID := "h_33333333-3333-3333-3333-333333333333"
			c, err := Open(t.TempDir(), func(_ context.Context, target Target, _ string) (Identity, error) {
				id := one
				switch target {
				case local:
					if stall.Load() {
						close(entered)
						<-release
					}
				case other:
					id = two
				case third:
					id = thirdID
				default:
					return Identity{}, ErrUnverified
				}
				return Identity{HostID: id, APIVersion: 1, Projection: &SnapshotProjection{Projects: []ProjectSummary{}, Sessions: []SessionSummary{}}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.Register(ctx, local, "A"); err != nil {
				t.Fatal(err)
			}
			if _, err = c.Register(ctx, other, "B"); err != nil {
				t.Fatal(err)
			}
			stall.Store(true)
			a := make(chan error, 1)
			go func() {
				switch operation {
				case "register":
					_, err := c.Register(ctx, local, "Renamed A")
					a <- err
				case "refresh":
					_, err := c.Refresh(ctx, one)
					a <- err
				case "snapshot":
					_, err := c.ReadSnapshot(ctx, one)
					a <- err
				}
			}()
			<-entered
			b := make(chan error, 1)
			go func() {
				if len(c.List()) != 2 {
					b <- errors.New("list lost registered hosts")
					return
				}
				if _, err := c.Refresh(ctx, two); err != nil {
					b <- err
					return
				}
				if _, err := c.ReadSnapshot(ctx, two); err != nil {
					b <- err
					return
				}
				if _, err := c.Register(ctx, third, "C"); err != nil {
					b <- err
					return
				}
				if err := c.Remove(two); err != nil {
					b <- err
					return
				}
				b <- c.Remove(one)
			}()
			select {
			case err := <-b:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				unblock()
				<-a
				<-b
				t.Fatal("independent list/refresh/snapshot/register/remove blocked behind host A")
			}
			unblock()
			if err := <-a; err == nil {
				t.Fatal("stale A verification survived explicit removal")
			}
			entries := c.List()
			if len(entries) != 1 || entries[0].HostID != thirdID {
				t.Fatalf("stale A resurrected or B/C state lost: %+v", entries)
			}
		})
	}
}

func TestSameEndpointWaitersCancelAndCannotResurrectForgottenHost(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	c, err := Open(t.TempDir(), func(_ context.Context, _ Target, _ string) (Identity, error) {
		if calls.Add(1) == 2 {
			close(entered)
			<-release
		}
		return Identity{HostID: one, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Register(ctx, local, "A"); err != nil {
		t.Fatal(err)
	}
	active := make(chan error, 1)
	go func() { _, err := c.Register(ctx, local, "old active"); active <- err }()
	<-entered
	waitRefs := func(want int) {
		t.Helper()
		deadline := time.After(time.Second)
		for {
			c.mu.Lock()
			gate := c.gates[endpointKey(local)]
			n := 0
			if gate != nil {
				n = gate.refs
			}
			c.mu.Unlock()
			if n == want {
				return
			}
			select {
			case <-deadline:
				t.Fatalf("gate refs=%d want %d", n, want)
			default:
				runtime.Gosched()
			}
		}
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	canceled := make(chan error, 1)
	go func() { _, err := c.Register(canceledCtx, local, "canceled"); canceled <- err }()
	waitRefs(2)
	cancel()
	select {
	case err := <-canceled:
		if !errors.Is(err, ErrUnverified) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("same-target canceled waiter blocked")
	}
	waitRefs(1)
	old := make(chan error, 1)
	go func() { _, err := c.Register(ctx, local, "old queued"); old <- err }()
	waitRefs(2)
	if err = c.Remove(one); err != nil {
		t.Fatal(err)
	}
	next := make(chan error, 1)
	go func() { _, err := c.Register(ctx, local, "explicit new"); next <- err }()
	waitRefs(3)
	unblock()
	if err = <-active; !errors.Is(err, ErrUnverified) {
		t.Fatalf("old active accepted: %v", err)
	}
	if err = <-old; !errors.Is(err, ErrUnverified) {
		t.Fatalf("old waiter accepted: %v", err)
	}
	if err = <-next; err != nil {
		t.Fatalf("explicit post-forget registration failed: %v", err)
	}
	entries := c.List()
	if calls.Load() != 3 || len(entries) != 1 || entries[0].Label != "explicit new" {
		t.Fatalf("duplicate or stale verification: calls=%d rows=%+v", calls.Load(), entries)
	}
}

func TestRemovedIdentityFencesAnotherTargetInFlight(t *testing.T) {
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	c, err := Open(t.TempDir(), func(_ context.Context, target Target, _ string) (Identity, error) {
		if target == other {
			close(entered)
			<-release
		}
		return Identity{HostID: one, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Register(ctx, local, "A"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := c.RegisterExpected(ctx, other, nil, one); result <- err }()
	<-entered
	if err = c.Remove(one); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err = <-result; !errors.Is(err, ErrUnverified) || len(c.List()) != 0 {
		t.Fatal("identity removed during verification reappeared at another target")
	}
}

func TestQueuedAliasRegistrationCannotResurrectForgottenIdentity(t *testing.T) {
	for _, expected := range []string{one, ""} {
		name := "pinned"
		if expected == "" {
			name = "first-registration"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var bCalls atomic.Int32
			verify := func(_ context.Context, target Target, _ string) (Identity, error) {
				if target == other && bCalls.Add(1) == 1 {
					close(entered)
					<-release
					return Identity{}, ErrUnverified
				}
				return Identity{HostID: one, APIVersion: 1}, nil
			}
			c, err := Open(dir, verify)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Register(ctx, local, "A"); err != nil {
				t.Fatal(err)
			}
			first := make(chan error, 1)
			go func() { _, err := c.Register(ctx, other, "stalled"); first <- err }()
			<-entered
			queued := make(chan error, 1)
			go func() { _, err := c.RegisterExpected(ctx, other, nil, expected); queued <- err }()
			deadline := time.After(time.Second)
			for {
				c.mu.Lock()
				refs := c.gates[endpointKey(other)].refs
				c.mu.Unlock()
				if refs == 2 {
					break
				}
				select {
				case <-deadline:
					t.Fatal("alias operation did not queue")
				default:
					runtime.Gosched()
				}
			}
			if err := c.Remove(one); err != nil {
				t.Fatal(err)
			}
			unblock()
			if err := <-first; !errors.Is(err, ErrUnverified) {
				t.Fatalf("first alias verification: %v", err)
			}
			if err := <-queued; !errors.Is(err, ErrUnverified) {
				t.Fatalf("old queued alias resurrected forgotten identity: %v, rows=%+v", err, c.List())
			}
			reopened, err := Open(dir, verify)
			if err != nil || len(reopened.List()) != 0 || len(c.List()) != 0 {
				t.Fatalf("forgotten identity persisted: %v, rows=%+v", err, c.List())
			}
			if expected != "" && bCalls.Load() != 1 {
				t.Fatal("known forgotten identity contacted SSH after removal")
			}
			if _, err := c.Register(ctx, other, "explicit after Forget"); err != nil {
				t.Fatalf("genuine post-Forget registration failed: %v", err)
			}
			reopened, err = Open(dir, verify)
			if err != nil {
				t.Fatal(err)
			}
			rows := reopened.List()
			if len(rows) != 1 || rows[0].HostID != one || rows[0].Target != other || rows[0].Label != "explicit after Forget" {
				t.Fatalf("post-Forget registration lost: %+v", rows)
			}
		})
	}
}

func TestAutoFamilyPinIsDurableAndCannotBeDowngraded(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	family := "unix"
	verify := func(_ context.Context, target Target, _ string) (Identity, error) {
		if target != other {
			t.Fatalf("unexpected target: %+v", target)
		}
		return Identity{HostID: one, APIVersion: 1, OSFamily: family, Projection: &SnapshotProjection{Projects: []ProjectSummary{}, Sessions: []SessionSummary{}}}, nil
	}
	c, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := c.registerExpectedFamily(ctx, other, nil, one, "unix")
	if err != nil || entry.HostID != one {
		t.Fatalf("Auto registration failed: %+v %v", entry, err)
	}
	family = ""
	t.Run("ordinary-refresh", func(t *testing.T) {
		if _, err := c.Refresh(ctx, one); !errors.Is(err, ErrUnverified) {
			t.Fatalf("saved Auto normal refresh accepted missing family: %v", err)
		}
	})
	reopened, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("reopen-refresh", func(t *testing.T) {
		if _, err := reopened.Refresh(ctx, one); !errors.Is(err, ErrUnverified) {
			t.Fatalf("saved Auto reconnect after restart accepted missing family: %v", err)
		}
	})
	if got, err := reopened.Get(one); err != nil || got != entry {
		t.Fatalf("Auto pin lost after restart: %+v %v", got, err)
	}
	for _, observed := range []string{"", "windows"} {
		family = observed
		if _, err := reopened.Refresh(ctx, one); !errors.Is(err, ErrUnverified) {
			t.Fatalf("ordinary refresh accepted %q: %v", observed, err)
		}
		if _, err := reopened.RegisterExpected(ctx, other, nil, one); !errors.Is(err, ErrUnverified) {
			t.Fatalf("manual registration downgraded pin %q: %v", observed, err)
		}
		if _, err := reopened.ReadSnapshot(ctx, one); !errors.Is(err, ErrUnverified) {
			t.Fatalf("read-only snapshot accepted %q: %v", observed, err)
		}
	}
	family = "unix"
	if got, err := reopened.Refresh(ctx, one); err != nil || got != entry {
		t.Fatalf("valid family refresh: %+v %v", got, err)
	}
	if got, err := reopened.RegisterExpected(ctx, other, nil, one); err != nil || got != entry {
		t.Fatalf("manual verified registration changed pin: %+v %v", got, err)
	}
	if _, err := reopened.ReadSnapshot(ctx, one); err != nil {
		t.Fatal(err)
	}
}

func TestAutoFamilyCatalogRejectsInvalidPersistedPin(t *testing.T) {
	for _, entry := range []string{
		`{"hostId":"` + one + `","host":"127.0.0.1","port":17843,"user":"fixture","autoOSFamily":"unix"}`,
		`{"hostId":"` + one + `","host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot","autoOSFamily":"windows"}`,
		`{"hostId":"` + one + `","host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot","autoOSFamily":"unsupported"}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, fileName), []byte(`{"version":1,"hosts":[`+entry+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, func(context.Context, Target, string) (Identity, error) {
			t.Fatal("invalid catalog invoked verifier")
			return Identity{}, ErrUnverified
		}); !errors.Is(err, ErrStorage) {
			t.Fatalf("invalid persisted pin accepted: %v", err)
		}
	}
}

func TestExplicitAutoUpgradeCannotResurrectForgottenManualEntry(t *testing.T) {
	ctx := t.Context()
	enter := make(chan struct{})
	resume := make(chan struct{})
	var calls atomic.Int32
	c, err := Open(t.TempDir(), func(_ context.Context, _ Target, _ string) (Identity, error) {
		if calls.Add(1) == 2 {
			close(enter)
			<-resume
		}
		return Identity{HostID: one, APIVersion: 1, OSFamily: "unix"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := c.Register(ctx, other, "Manual")
	if err != nil || entry.AutoOSFamily != "" {
		t.Fatalf("manual entry: %+v %v", entry, err)
	}
	result := make(chan error, 1)
	go func() { _, err := c.refreshFamily(ctx, one, &other, "unix"); result <- err }()
	select {
	case <-enter:
	case <-time.After(3 * time.Second):
		close(resume)
		t.Fatal("explicit Auto did not start verification")
	}
	removeErr := c.Remove(one)
	close(resume)
	if removeErr != nil {
		t.Fatal(removeErr)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrUnverified) {
			t.Fatalf("forgotten Auto upgrade accepted: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Auto upgrade did not settle")
	}
	if len(c.List()) != 0 {
		t.Fatal("forgotten manual entry resurrected by Auto")
	}
}
