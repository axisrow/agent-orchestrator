package controllers_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
)

// stalledUsageHookRecorder emulates the usage Collector while the store or the
// transcript filesystem is wedged: RecordHook runs inline on the hook POST
// path, so its stall is the POST's stall. It records one observation per
// session id, in one place, so the test can assert exact-once delivery.
type stalledUsageHookRecorder struct {
	delay time.Duration
	mu    sync.Mutex
	seen  map[domain.SessionID]int
}

func newStalledUsageHookRecorder(delay time.Duration) *stalledUsageHookRecorder {
	return &stalledUsageHookRecorder{delay: delay, seen: make(map[domain.SessionID]int)}
}

func (s *stalledUsageHookRecorder) RecordHook(ctx context.Context, id domain.SessionID, _ usage.HookSignal) error {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	s.seen[id]++
	s.mu.Unlock()
	return nil
}

func (s *stalledUsageHookRecorder) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

func (s *stalledUsageHookRecorder) duplicated() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.seen {
		if c > 1 {
			n++
		}
	}
	return n
}

// TestActivityUsageStallAnswersHooksWithinBudget is the regression for fork
// issue #489. The activity projection is queued off-path (#382), but the usage
// collector must not hold the hook POST for the length of a store stall
// either: every hook-budget client gets its answer in well under the 5s tool
// deadline, /healthz stays fast under the same stall, the detached
// observations still land exactly once, and a client that hangs up mid-flight
// does not lose its fact.
func TestActivityUsageStallAnswersHooksWithinBudget(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	activity := newBlockingRecorder()
	ingest := controllers.NewActivityIngest(activity, log)
	usageRec := newStalledUsageHookRecorder(6 * time.Second)
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil,
		httpd.APIDeps{Activity: ingest, UsageHooks: usageRec}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ingest.Run(ctx)

	const hooks = 24
	body := `{"state":"active","event":"post-tool-use","launchId":"launch-1","usage":{"harness":"claude-code","modelId":"claude-fable-5-2"}}`

	healthzMax := make(chan time.Duration, 1)
	go func() {
		var maxSeen time.Duration
		for i := 0; i < 60; i++ {
			start := time.Now()
			resp, err := http.Get(srv.URL + "/healthz")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			if d := time.Since(start); d > maxSeen {
				maxSeen = d
			}
			time.Sleep(100 * time.Millisecond)
		}
		healthzMax <- maxSeen
	}()

	latencies := make(chan time.Duration, hooks+1)
	failed := make(chan error, hooks+1)
	var wg sync.WaitGroup
	for i := 0; i < hooks; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			hookCtx, hookCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer hookCancel()
			req, err := http.NewRequestWithContext(hookCtx, http.MethodPost,
				srv.URL+"/api/v1/sessions/ao-"+strconv.Itoa(n)+"/activity", strings.NewReader(body))
			if err != nil {
				failed <- err
				return
			}
			req.Header.Set("Content-Type", "application/json")
			start := time.Now()
			resp, err := srv.Client().Do(req)
			if err != nil {
				failed <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			latencies <- time.Since(start)
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		reqCtx, reqCancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
			srv.URL+"/api/v1/sessions/ao-cancelled/activity", strings.NewReader(body))
		if err != nil {
			reqCancel()
			failed <- err
			return
		}
		req.Header.Set("Content-Type", "application/json")
		start := time.Now()
		resp, err := srv.Client().Do(req)
		time.AfterFunc(50*time.Millisecond, reqCancel)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		_ = err
		latencies <- time.Since(start)
	}()
	wg.Wait()
	close(latencies)
	close(failed)
	for err := range failed {
		t.Fatalf("hook POST failed: %v", err)
	}
	for d := range latencies {
		if d > 500*time.Millisecond {
			t.Fatalf("hook POST answered in %v; a wedged usage collector still holds the activity POST past the issue's p99 budget", d)
		}
	}
	if maxSeen := <-healthzMax; maxSeen > 500*time.Millisecond {
		t.Fatalf("/healthz max latency %v under the same load; the daemon boundary is broadly stalled, test setup broken", maxSeen)
	}

	deadline := time.Now().Add(15 * time.Second)
	for usageRec.count() < hooks+1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if usageRec.count() < hooks+1 {
		t.Fatalf("usage facts lost: %d of %d observations landed after the stall", usageRec.count(), hooks+1)
	}
	if d := usageRec.duplicated(); d > 0 {
		t.Fatalf("usage facts duplicated for %d sessions", d)
	}

	activity.release()
	for activity.appliedCount() < hooks+1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := activity.appliedCount(); n < hooks+1 {
		t.Fatalf("activity facts lost: %d signals applied after release", n)
	}
}
