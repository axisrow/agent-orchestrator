package controllers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
)

// ListQAResponse is the body of GET /api/v1/sessions/{sessionId}/qa.
type ListQAResponse struct {
	Mode string             `json:"mode" description:"QA mode the worker runs under: off, manual or auto."`
	PRs  []qacore.PRQAState `json:"prs"`
	Runs []domain.QARun     `json:"runs"`
}

// TriggerQAInput is the optional body of POST /api/v1/sessions/{sessionId}/qa/trigger.
type TriggerQAInput struct {
	PRURL string `json:"prUrl,omitempty" description:"Pull request to test. Empty when the worker has exactly one."`
}

// TriggerQAResponse is the body of trigger (200/201).
type TriggerQAResponse struct {
	PR  qacore.PRQAState `json:"pr"`
	Run domain.QARun     `json:"run"`
	// Created is true when a new QA pass was started (HTTP 201) and false when
	// the pass already holding the PR head was returned (HTTP 200).
	Created bool `json:"created" description:"True when a new QA pass was started; false when the pass already holding the PR head was returned."`
}

// SubmitQAInput is the body of POST /api/v1/sessions/{sessionId}/qa/submit.
type SubmitQAInput struct {
	RunID     string              `json:"runId" description:"QA run id being completed."`
	PRURL     string              `json:"prUrl" description:"Pull request the pass tests."`
	TargetSHA string              `json:"targetSha" description:"Commit the pass tests. It must still be the PR head."`
	Scenarios []domain.QAScenario `json:"scenarios" description:"Report with one entry per user scenario: action, expected result, actual result, evidence and outcome."`
}

// QARunResponse is the body of submit (200).
type QARunResponse struct {
	Run domain.QARun `json:"run"`
}

// QAController owns the session-scoped /qa routes. A nil Svc returns 501.
type QAController struct {
	Svc qasvc.Manager
}

// Register mounts the QA routes on the supplied router.
func (c *QAController) Register(r chi.Router) {
	r.Get("/sessions/{sessionId}/qa", c.list)
	r.Post("/sessions/{sessionId}/qa/trigger", c.trigger)
	r.Post("/sessions/{sessionId}/qa/submit", c.submit)
}

func (c *QAController) list(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/sessions/{sessionId}/qa")
		return
	}
	res, err := c.Svc.List(r.Context(), sessionID(r))
	if err != nil {
		writeQAError(w, r, err)
		return
	}
	if res.PRs == nil {
		res.PRs = []qacore.PRQAState{}
	}
	if res.Runs == nil {
		res.Runs = []domain.QARun{}
	}
	envelope.WriteJSON(w, http.StatusOK, ListQAResponse{Mode: string(res.Mode), PRs: res.PRs, Runs: res.Runs})
}

func (c *QAController) trigger(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPost, "/api/v1/sessions/{sessionId}/qa/trigger")
		return
	}
	var in TriggerQAInput
	if err := decodeJSON(r, &in); err != nil && !isEmptyBody(err) {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	res, err := c.Svc.Trigger(r.Context(), sessionID(r), strings.TrimSpace(in.PRURL), domain.ReviewTriggerManual)
	if err != nil {
		writeQAError(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	envelope.WriteJSON(w, status, TriggerQAResponse{PR: res.PR, Run: res.Run, Created: res.Created})
}

func (c *QAController) submit(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPost, "/api/v1/sessions/{sessionId}/qa/submit")
		return
	}
	var in SubmitQAInput
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	run, err := c.Svc.Submit(r.Context(), sessionID(r), strings.TrimSpace(in.RunID), strings.TrimSpace(in.PRURL), strings.TrimSpace(in.TargetSHA), in.Scenarios)
	if err != nil {
		writeQAError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, QARunResponse{Run: run})
}

func writeQAError(w http.ResponseWriter, r *http.Request, err error) {
	var gate *qasvc.GateError
	switch {
	case errors.Is(err, qasvc.ErrQAInvalid):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "unprocessable", "QA_INVALID", err.Error(), nil)
	case errors.Is(err, qasvc.ErrQANotFound):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "QA_NOT_FOUND", err.Error(), nil)
	case errors.As(err, &gate):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "QA_GATE_CLOSED", err.Error(), map[string]any{"reason": gate.Reason})
	case errors.Is(err, qasvc.ErrQAStale):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "QA_STALE", err.Error(), nil)
	case errors.Is(err, qasvc.ErrQAConflict):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "QA_CONFLICT", err.Error(), nil)
	case errors.Is(err, qasvc.ErrQAAuthRequired):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "QA_AUTH_REQUIRED", qasvc.ErrQAAuthRequired.Error(), nil)
	case errors.Is(err, qasvc.ErrQAUnavailable):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "QA_UNAVAILABLE", err.Error(), nil)
	default:
		envelope.CaptureError(r, err)
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal", "QA_OPERATION_FAILED", "QA operation failed", map[string]any{"detail": err.Error()})
	}
}
