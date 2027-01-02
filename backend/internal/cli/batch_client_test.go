package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

const batchSentinel = "SYNTHETIC_PROMPT_OR_SECRET_NOT_IN_OUTPUT"

func fakeBatchClient(t *testing.T, handler http.HandlerFunc) batchClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	call := func(ctx context.Context, method, path string, body, out any) error {
		var input io.Reader
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				return err
			}
			input = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL+"/api/v1/"+path, input)
		if err != nil {
			return err
		}
		resp, err := batchNoRedirectClient(server.Client()).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			var body apiError
			_ = json.NewDecoder(resp.Body).Decode(&body)
			return apiResponseError{StatusCode: resp.StatusCode, ErrorBody: body}
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return batchClient{
		post: func(ctx context.Context, path string, body, out any) error {
			return call(ctx, http.MethodPost, path, body, out)
		},
		get: func(ctx context.Context, path string, out any) error {
			return call(ctx, http.MethodGet, path, nil, out)
		},
	}
}

func syntheticPlan(n int) controllers.EnqueueBatchRequest {
	plan := controllers.EnqueueBatchRequest{BatchID: "batch-test", ProjectID: "project-test"}
	for i := 1; i <= n; i++ {
		plan.Items = append(plan.Items, controllers.EnqueueBatchItemRequest{
			ID: fmt.Sprintf("item-%d", i), SpawnClientRequestID: fmt.Sprintf("request-%d", i), Prompt: batchSentinel,
			Plan: &controllers.BatchIntakePlanFactsRequest{Harness: "codex", SpawnIssue: "https://github.com/example/repo/issues/1",
				Repository: "example/repo", Revision: "fixture-revision", AllowedHosts: []string{"fixture-host"}},
		})
	}
	return plan
}

func TestBatchClientSubmitsStablePlanWithoutPolling(t *testing.T) {
	for _, n := range []int{3, 100} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			plan := syntheticPlan(n)
			if n == 3 {
				// The daemon owns optional generated IDs; stable request IDs
				// survive a replay even when these optional IDs were omitted.
				plan.BatchID = ""
				for i := range plan.Items {
					plan.Items[i].ID = ""
				}
			}
			raw, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := readBatchPlan(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			client := fakeBatchClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/batches" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var got controllers.EnqueueBatchRequest
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error("decode request")
				}
				gotRaw, _ := json.Marshal(got)
				if !bytes.Equal(raw, gotRaw) {
					t.Error("plan identity or facts changed")
				}
				batchID := got.BatchID
				if batchID == "" {
					batchID = "batch-generated"
				}
				resp := controllers.BatchIntakeResponse{BatchID: batchID, Pending: int64(n)}
				for i, item := range got.Items {
					id := item.ID
					if id == "" {
						id = fmt.Sprintf("generated-%d", i+1)
					}
					resp.Items = append(resp.Items, controllers.BatchIntakeItemResponse{
						ID: id, BatchID: batchID, SpawnClientRequestID: item.SpawnClientRequestID, Status: "pending",
					})
				}
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(resp)
			})
			first, err := client.submit(ctx, parsed)
			if err != nil {
				t.Fatal(err)
			}
			second, err := client.submit(ctx, parsed)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(first)
			b, _ := json.Marshal(second)
			if !bytes.Equal(a, b) || calls.Load() != 2 || first.Pending != int64(n) || first.SessionsLinked != 0 ||
				len(first.Items) != n || first.BatchID == "" || first.Items[0].ID == "" || strings.Contains(string(a), batchSentinel) {
				t.Fatal("submission did not return stable queued IDs with no inferred start or extra requests")
			}
		})
	}
}

func TestBatchClientStatus1000RowsAndExceptions(t *testing.T) {
	resp := controllers.BatchIntakeResponse{BatchID: "batch-test", Pending: 994, Claimed: 2, Done: 2, Failed: 1}
	for i := 0; i < 1000; i++ {
		row := controllers.BatchIntakeItemResponse{ID: fmt.Sprintf("item-%d", i), BatchID: resp.BatchID,
			SpawnClientRequestID: fmt.Sprintf("request-%d", i), Status: "pending"}
		switch i {
		case 994:
			row.Status = "claimed"
			row.SessionID = "linked"
		case 995:
			row.Status = "claimed" // claim alone isn't a start
		case 996:
			row.Status = "done"
			row.SessionID = "settled"
		case 997:
			row.Status = "done" // malformed completion without session
		case 998:
			row.Status = "failed"
			row.ErrorMessage = batchSentinel
		case 999:
			row.Status = batchSentinel // future/unknown status: never echo
		}
		resp.Items = append(resp.Items, row)
	}
	var calls atomic.Int32
	client := fakeBatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/batches/batch-test" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	summary, err := client.status(context.Background(), resp.BatchID, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(summary)
	if summary.Pending != 994 || summary.Claimed != 2 || summary.Done != 1 || summary.Failed != 1 ||
		summary.Unknown != 2 || summary.SessionsLinked != 2 || len(summary.Items) != 0 || len(summary.Exceptions) != 4 ||
		strings.Contains(string(raw), batchSentinel) {
		t.Fatalf("unexpected summary: %s", raw)
	}
	expanded, err := client.status(context.Background(), resp.BatchID, true)
	if err != nil || len(expanded.Items) != 1000 || calls.Load() != 2 {
		t.Fatalf("expanded status: %v count=%d calls=%d", err, len(expanded.Items), calls.Load())
	}
}

func TestBatchPlanRejectsUnsupportedAndAmbiguousInput(t *testing.T) {
	valid := `{"projectId":"project","items":[{"spawnClientRequestId":"request","prompt":"fixture"}]}`
	for _, tc := range []struct{ name, input string }{
		{"name", strings.Replace(valid, `"prompt":"fixture"`, `"name":"x","prompt":"fixture"`, 1)},
		{"model", strings.Replace(valid, `"prompt":"fixture"`, `"model":"x","prompt":"fixture"`, 1)},
		{"effort", strings.Replace(valid, `"prompt":"fixture"`, `"plan":{"effort":"x"},"prompt":"fixture"`, 1)},
		{"secret field", strings.Replace(valid, `"prompt":"fixture"`, `"`+batchSentinel+`":"x","prompt":"fixture"`, 1)},
		{"duplicate key", strings.Replace(valid, `"projectId":"project"`, `"projectId":"project","PROJECTID":"other"`, 1)},
		{"unicode fold duplicate request key", strings.Replace(valid, `"spawnClientRequestId":"request"`, `"spawnClientRequestId":"request","\u017fpawnClientRequestId":"other"`, 1)},
		{"duplicate item request", strings.Replace(valid, `"prompt":"fixture"}`, `"prompt":"fixture"},{"spawnClientRequestId":"request","prompt":"other"}`, 1)},
		{"missing request", strings.Replace(valid, `"spawnClientRequestId":"request",`, "", 1)},
		{"invalid batch path", strings.Replace(valid, `"projectId"`, `"batchId":"../other","projectId"`, 1)},
		{"trailing", valid + "{}"},
		{"malformed", valid[:len(valid)-1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := readBatchPlan(strings.NewReader(tc.input)); err == nil || strings.Contains(err.Error(), batchSentinel) {
				t.Fatal("invalid input accepted or sensitive field echoed")
			}
		})
	}
	plan, err := readBatchPlan(strings.NewReader(valid))
	if err != nil || plan.BatchID != "" || plan.Items[0].ID != "" {
		t.Fatal("optional daemon-generated IDs lost")
	}
	c := batchClient{
		post: func(context.Context, string, any, any) error { t.Fatal("invalid submit sent"); return nil },
		get:  func(context.Context, string, any) error { t.Fatal("invalid status sent"); return nil },
	}
	if _, err := c.submit(context.Background(), controllers.EnqueueBatchRequest{}); err == nil {
		t.Fatal("programmatic validation bypass")
	}
	if _, err := c.status(context.Background(), "..", false); err == nil {
		t.Fatal("path validation bypass")
	}
}

func TestBatchClientRejectsAmbiguousResponsesWithoutRetry(t *testing.T) {
	plan := syntheticPlan(3)
	for _, tc := range []struct {
		name   string
		mutate func(*controllers.BatchIntakeResponse)
	}{
		{"wrong batch", func(r *controllers.BatchIntakeResponse) { r.BatchID = "other" }},
		{"partial ack", func(r *controllers.BatchIntakeResponse) { r.Items = r.Items[:2] }},
		{"foreign request", func(r *controllers.BatchIntakeResponse) { r.Items[0].SpawnClientRequestID = "other" }},
		{"duplicate id", func(r *controllers.BatchIntakeResponse) { r.Items[1].ID = r.Items[0].ID }},
		{"inconsistent rollup", func(r *controllers.BatchIntakeResponse) { r.Pending = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := fakeBatchClient(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				r := controllers.BatchIntakeResponse{BatchID: plan.BatchID, Pending: 3}
				for _, item := range plan.Items {
					r.Items = append(r.Items, controllers.BatchIntakeItemResponse{
						ID: item.ID, BatchID: plan.BatchID, SpawnClientRequestID: item.SpawnClientRequestID, Status: "pending",
					})
				}
				tc.mutate(&r)
				_ = json.NewEncoder(w).Encode(r)
			})
			if _, err := c.submit(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "outcome unknown") || calls.Load() != 1 {
				t.Fatalf("ambiguous response: err=%v calls=%d", err, calls.Load())
			}
		})
	}
	var calls atomic.Int32
	c := fakeBatchClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, `{"message":%q,"code":%q}`, batchSentinel, batchSentinel)
	})
	if _, err := c.submit(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "outcome unknown") ||
		strings.Contains(err.Error(), batchSentinel) || calls.Load() != 1 {
		t.Fatalf("unknown POST outcome should not retry or disclose diagnostic: %v calls=%d", err, calls.Load())
	}
	if err := batchCallError(errors.New(batchSentinel), false); strings.Contains(err.Error(), batchSentinel) {
		t.Fatal("status transport diagnostic leaked")
	}
}

func TestBatchClientDoesNotFollowRedirects(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var requests atomic.Int32
			c := fakeBatchClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path == "/api/v1/batches" {
					w.Header().Set("Location", "/redirected/"+batchSentinel)
					w.WriteHeader(code)
				} else {
					t.Error("redirect followed")
					w.WriteHeader(http.StatusBadGateway)
				}
			})
			if _, err := c.submit(context.Background(), syntheticPlan(3)); err == nil ||
				!strings.Contains(err.Error(), "outcome unknown") ||
				strings.Contains(err.Error(), batchSentinel) || requests.Load() != 1 {
				t.Fatalf("redirect: err=%v requests=%d", err, requests.Load())
			}
		})
	}
}
