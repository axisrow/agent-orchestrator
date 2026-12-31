package observe

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestPollCadenceAnchoredAfterSlowPoll(t *testing.T) {
	for _, c := range []struct {
		name   string
		offset time.Duration
	}{{"legacy", 0}, {"staggered", 6 * time.Second}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				times := make(chan time.Duration, 10)
				n := 0
				done := StartStaggeredPollLoop(ctx, 30*time.Second, c.offset, func(context.Context) error {
					n++
					times <- time.Since(start)
					if n == 2 {
						time.Sleep(45 * time.Second)
					}
					return nil
				}, nil, c.name)
				defer func() { cancel(); <-done }()
				for i, want := range []time.Duration{0, 30*time.Second + c.offset, 75*time.Second + c.offset, 90*time.Second + c.offset} {
					got := <-times
					if got != want {
						t.Fatalf("poll %d at %v, want %v", i+1, got, want)
					}
				}
			})
		})
	}
}
