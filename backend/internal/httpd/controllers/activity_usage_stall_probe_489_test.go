package controllers_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
// transcript filesystem is wedged: RecordHook does its session reads, binding
// lookups and discovery inline on the hook POST path, so its stall is the
// POST's stall.
type stalledUsageHookRecorder struct {
	delay time.Duration
	mu    sync.Mutex
	calls []usage.HookSignal
}

func (s *stalledUsageHookRecorder) RecordHook(ctx context.Context, _ domain.SessionID, signal usage.HookSignal) error {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	s.calls = append(s.calls, signal)
	s.mu.Unlock()
	return nil
}

func (s *stalledUsageHookRecorder) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// TestProbe489UsageStallBlocksActivityPOST reproduces the fork issue #489
// signature: the activity projection is queued off-path (#382), but the usage
// collector still runs inline under the same hook request, so a wedged store
// holds every activity POST for as long as the stall lasts while /healthz
// keeps answering, and the hook's 5s tool budget dies mid-POST.
func TestProbe489UsageStallBlocksActivityPOST(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	activity := newBlockingRecorder()
	ingest := controllers.NewActivityIngest(activity, log)
	usageRec := &stalledUsageHookRecorder{delay: 6 * time.Second}
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil,
		httpd.APIDeps{Activity: ingest, UsageHooks: usageRec}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ingest.Run(ctx)

	body := `{"state":"active","event":"post-tool-use","launchId":"launch-1","usage":{"harness":"claude-code","modelId":"claude-fable-5-2"}}`

	healthzMax := make(chan time.Duration, 1)
	go func() {
		var max time.Duration
		for i := 0; i < 60; i++ {
			start := time.Now()
			resp, err := http.Get(srv.URL + "/healthz")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			if d := time.Since(start); d > max {
				max = d
			}
			time.Sleep(100 * time.Millisecond)
		}
		healthzMax <- max
	}()

	start := time.Now()
	hookCtx, hookCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer hookCancel()
	req, err := http.NewRequestWithContext(hookCtx, http.MethodPost,
		srv.URL+"/api/v1/sessions/ao-1/activity", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	hookResp, hookErr := srv.Client().Do(req)
	hookElapsed := time.Since(start)
	if hookResp != nil {
		_, _ = io.Copy(io.Discard, hookResp.Body)
		hookResp.Body.Close()
	}

	observerCtx, observerCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer observerCancel()
	obsReq, err := http.NewRequestWithContext(observerCtx, http.MethodPost,
		srv.URL+"/api/v1/sessions/ao-2/activity", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	obsReq.Header.Set("Content-Type", "application/json")
	obsStart := time.Now()
	obsResp, obsErr := srv.Client().Do(obsReq)
	obsElapsed := time.Since(obsStart)
	if obsErr == nil {
		_, _ = io.Copy(io.Discard, obsResp.Body)
		obsResp.Body.Close()
	}

	t.Logf("hook-budget POST (5s budget): err=%v after %v", hookErr, hookElapsed)
	t.Logf("unbudgeted POST: err=%v after %v status=%d", obsErr, obsElapsed, statusOf(obsResp))
	t.Logf("usage calls completed (facts landing despite the dead client): %d", usageRec.callCount())

	if !errors.Is(hookErr, context.DeadlineExceeded) {
		t.Fatalf("hook-budget POST error = %v, want context deadline exceeded (the production hooks.log signature)", hookErr)
	}
	if obsElapsed < 5*time.Second {
		t.Fatalf("unbudgeted POST answered in %v; the usage stall did not hold the activity POST", obsElapsed)
	}
	if max := <-healthzMax; max > 500*time.Millisecond {
		t.Fatalf("/healthz max latency %v under the same load; the daemon boundary is broadly stalled, probe setup broken", max)
	}

	activity.release()
	deadline := time.Now().Add(10 * time.Second)
	for (usageRec.callCount() < 2 || activity.appliedCount() < 2) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if usageRec.callCount() < 2 {
		t.Fatalf("usage facts lost: %d of 2 hook observations landed after the stall cleared", usageRec.callCount())
	}
	if n := activity.appliedCount(); n < 2 {
		t.Fatalf("activity facts lost: %d signals applied after release", n)
	}
	fmt.Println("probe489: facts preserved after the stall")
}

func statusOf(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}
