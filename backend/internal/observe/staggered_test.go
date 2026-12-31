package observe

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestStaggeredPollOffsetsSeparateObserversWithoutDelayingInitialPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		polls := make(chan struct {
			name string
			at   time.Duration
		}, 8)
		wake := make(chan struct{}, 1)
		newPoll := func(name string) func(context.Context) error {
			return func(context.Context) error {
				polls <- struct {
					name string
					at   time.Duration
				}{name, time.Since(start)}
				return nil
			}
		}
		artifacts := StartStaggeredTriggeredPollLoop(ctx, 30*time.Second, 6*time.Second, wake, newPoll("artifacts"), nil, "artifacts")
		activity := StartStaggeredPollLoop(ctx, 30*time.Second, 11*time.Second, newPoll("activity"), nil, "activity")
		first, second := <-polls, <-polls
		if first.at != 0 || second.at != 0 || first.name == second.name {
			t.Fatalf("initial polls: %+v %+v", first, second)
		}
		time.Sleep(time.Second)
		wake <- struct{}{}
		for _, want := range []struct {
			name string
			at   time.Duration
		}{
			{"artifacts", time.Second},
			{"artifacts", 36 * time.Second},
			{"activity", 41 * time.Second},
			{"artifacts", 66 * time.Second},
			{"activity", 71 * time.Second},
		} {
			if got := <-polls; got != want {
				t.Fatalf("poll = %+v, want %+v", got, want)
			}
		}
		cancel()
		<-artifacts
		<-activity
	})
}
