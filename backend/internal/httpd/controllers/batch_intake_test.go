package controllers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

type fakeBatchIntakeService struct {
	batches map[string][]domain.BatchIntakeItem
	batchID string
}

func (f *fakeBatchIntakeService) Enqueue(ctx context.Context, batchID string, items []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error) {
	f.batchID = batchID
	if f.batches == nil {
		f.batches = map[string][]domain.BatchIntakeItem{}
	}
	for _, item := range items {
		row := item
		row.BatchID = batchID
		row.Status = domain.BatchIntakePending
		f.batches[batchID] = append(f.batches[batchID], row)
	}
	return f.batches[batchID], nil
}

func (f *fakeBatchIntakeService) Status(ctx context.Context, batchID string) ([]domain.BatchIntakeItem, error) {
	return f.batches[batchID], nil
}

func batchIntakeRouter(svc controllers.BatchIntakeService) chi.Router {
	router := chi.NewRouter()
	controller := &controllers.BatchIntakeController{Svc: svc}
	controller.Register(router)
	return router
}

// The entry must accept a plan as JSON, answer 202 with durable identities,
// and answer a status read with the derived counts.
func TestBatchIntakeEntryAcceptsPlanAndReportsStatus(t *testing.T) {
	svc := &fakeBatchIntakeService{}
	router := batchIntakeRouter(svc)

	body := `{"batchId":"batch-9","projectId":"proj-1","items":[
		{"id":"batch-9-item-1","spawnClientRequestId":"batch-9:item-1","prompt":"Do task 1"},
		{"id":"batch-9-item-2","spawnClientRequestId":"batch-9:item-2","prompt":"Do task 2",
		 "plan":{"repository":"example/repo","revision":"abc","harness":"claude-code","needs":[{"taskId":"task-1","requires":"pr_merged"}]}}]}`
	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/batches", strings.NewReader(body))
	router.ServeHTTP(res, req)
	if res.Code != http.StatusAccepted {
		t.Fatalf("enqueue status = %d body=%s", res.Code, res.Body.String())
	}
	stored := svc.batches["batch-9"]
	if svc.batchID != "batch-9" || len(stored) != 2 || stored[0].Prompt != "Do task 1" {
		t.Fatalf("stored plan = %#v", stored)
	}
	if stored[1].Plan == nil || stored[1].Plan.Repository != "example/repo" || len(stored[1].Plan.Needs) != 1 || stored[1].Plan.Needs[0].Requires != "pr_merged" {
		t.Fatalf("plan facts = %#v", stored[1].Plan)
	}
	if !strings.Contains(res.Body.String(), `"pending":2`) || !strings.Contains(res.Body.String(), `"batchId":"batch-9"`) {
		t.Fatalf("ack body = %s", res.Body.String())
	}

	res = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/batches/batch-9", nil)
	router.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"status":"pending"`) {
		t.Fatalf("status read = %d body=%s", res.Code, res.Body.String())
	}

	res = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/batches/missing", nil)
	router.ServeHTTP(res, req)
	if res.Code != http.StatusNotFound {
		t.Fatalf("unknown batch status = %d, want 404", res.Code)
	}
}
