package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

// Real registered CLI and its actual daemon client, against an inert local
// HTTP fixture. No worker, provider, storage or dispatcher is involved.
func TestBatchCLIUsesExistingDaemonAPI(t *testing.T) {
	t.Setenv("AO_PROJECT_ID", "")
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	plan := syntheticPlan(3)
	input, _ := json.Marshal(plan)
	var posts, gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), batchSentinel) {
				t.Error("prompt leaked into telemetry")
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		resp := controllers.BatchIntakeResponse{BatchID: plan.BatchID, Pending: 3}
		for _, item := range plan.Items {
			resp.Items = append(resp.Items, controllers.BatchIntakeItemResponse{
				ID: item.ID, BatchID: plan.BatchID, SpawnClientRequestID: item.SpawnClientRequestID, Status: "pending",
			})
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/batches":
			posts.Add(1)
			var posted controllers.EnqueueBatchRequest
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Error("bad request")
			}
			raw, _ := json.Marshal(posted)
			if !bytes.Equal(raw, input) {
				t.Error("plan facts changed")
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/batches/batch-test":
			gets.Add(1)
		default:
			t.Errorf("unexpected daemon route %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)
	deps := Deps{ProcessAlive: func(int) bool { return true }, Sleep: func(time.Duration) { t.Error("batch CLI slept") }}
	deps.In = bytes.NewReader(input)
	out, stderr, err := executeCLI(t, deps, "batch", "submit")
	if err != nil || stderr != "" || strings.Contains(out, batchSentinel) {
		t.Fatalf("batch submit err=%v stderr=%s", err, stderr)
	}
	var queued batchReceipt
	if err := json.Unmarshal([]byte(out), &queued); err != nil || len(queued.Items) != 3 || queued.Pending != 3 ||
		queued.SessionsLinked != 0 || posts.Load() != 1 || gets.Load() != 0 {
		t.Fatalf("unexpected submission receipt: %+v", queued)
	}
	// The escaped long-s is a Unicode SimpleFold alias of the ASCII field.
	deps.In = strings.NewReader(strings.Replace(string(input), `"spawnClientRequestId":"request-1"`,
		`"spawnClientRequestId":"request-1","\u017fpawnClientRequestId":"other"`, 1))
	if _, _, err := executeCLI(t, deps, "batch", "submit"); err == nil || posts.Load() != 1 || gets.Load() != 0 {
		t.Fatal("Unicode alias accepted or dispatched")
	}
	out, _, err = executeCLI(t, deps, "batch", "status", plan.BatchID)
	var summary batchReceipt
	if err != nil || json.Unmarshal([]byte(out), &summary) != nil || summary.Pending != 3 ||
		len(summary.Items) != 0 || gets.Load() != 1 || posts.Load() != 1 {
		t.Fatalf("unexpected read-only summary: %+v err=%v", summary, err)
	}
}
