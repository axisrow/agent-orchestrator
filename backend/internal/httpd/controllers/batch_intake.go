package controllers

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
)

// BatchIntakeService defines the batch intake operations exposed over HTTP.
type BatchIntakeService interface {
	Enqueue(ctx context.Context, batchID string, items []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error)
	Status(ctx context.Context, batchID string) ([]domain.BatchIntakeItem, error)
}

// BatchIntakeController serves the batch intake API routes.
type BatchIntakeController struct{ Svc BatchIntakeService }

// Register mounts the batch intake API routes on r.
func (c *BatchIntakeController) Register(r chi.Router) {
	r.Post("/batches", c.enqueue)
	r.Get("/batches/{batchId}", c.status)
}

func (c *BatchIntakeController) enqueue(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/batches")
		return
	}
	var req EnqueueBatchRequest
	if err := decodeJSONStrict(r, &req); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	items := make([]domain.BatchIntakeItem, 0, len(req.Items))
	for _, in := range req.Items {
		item := domain.BatchIntakeItem{
			ID:                   domain.BatchIntakeItemID(in.ID),
			ProjectID:            domain.ProjectID(req.ProjectID),
			SpawnClientRequestID: in.SpawnClientRequestID,
			Prompt:               in.Prompt,
		}
		if in.Plan != nil {
			plan := batchIntakePlanFromRequest(*in.Plan)
			item.Plan = &plan
		}
		items = append(items, item)
	}
	stored, err := c.Svc.Enqueue(r.Context(), req.BatchID, items)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	if len(stored) == 0 {
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal", "BATCH_ACK_EMPTY", "Batch acceptance returned no durable rows", nil)
		return
	}
	envelope.WriteJSON(w, http.StatusAccepted, batchIntakeResponse(stored[0].BatchID, stored))
}

func (c *BatchIntakeController) status(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/batches/{batchId}")
		return
	}
	batchID := chi.URLParam(r, "batchId")
	items, err := c.Svc.Status(r.Context(), batchID)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	if len(items) == 0 {
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "BATCH_NOT_FOUND", "Batch not found", nil)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, batchIntakeResponse(batchID, items))
}

func batchIntakePlanFromRequest(in BatchIntakePlanFactsRequest) domain.BatchIntakePlanFacts {
	plan := domain.BatchIntakePlanFacts{
		Repository: in.Repository, Revision: in.Revision, Harness: in.Harness,
		Provider: in.Provider, Account: in.Account, AllowedHosts: in.AllowedHosts,
		SpawnIssue: in.SpawnIssue, Worktree: in.Worktree, Heavy: in.Heavy,
		UnknownOutcome: in.UnknownOutcome,
	}
	for _, need := range in.Needs {
		plan.Needs = append(plan.Needs, domain.TaskDependency{TaskID: need.TaskID, Requires: domain.TaskCriterion(need.Requires)})
	}
	return plan
}

func batchIntakeResponse(batchID string, items []domain.BatchIntakeItem) BatchIntakeResponse {
	resp := BatchIntakeResponse{BatchID: batchID, Items: make([]BatchIntakeItemResponse, 0, len(items))}
	for _, item := range items {
		switch item.Status {
		case domain.BatchIntakePending:
			resp.Pending++
		case domain.BatchIntakeClaimed:
			resp.Claimed++
		case domain.BatchIntakeDone:
			resp.Done++
		case domain.BatchIntakeFailed:
			resp.Failed++
		}
	}
	for _, item := range items {
		row := BatchIntakeItemResponse{
			ID:                   string(item.ID),
			BatchID:              item.BatchID,
			SpawnClientRequestID: item.SpawnClientRequestID,
			Status:               string(item.Status),
			AttemptCount:         item.AttemptCount,
			ErrorMessage:         item.ErrorMessage,
			CreatedAt:            item.CreatedAt,
			FinishedAt:           item.FinishedAt,
		}
		if item.SessionID != nil {
			row.SessionID = string(*item.SessionID)
		}
		resp.Items = append(resp.Items, row)
	}
	return resp
}
