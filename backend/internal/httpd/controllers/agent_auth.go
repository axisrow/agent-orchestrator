package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/agentauth"
)

// AgentAuthService exposes only fixed, daemon-owned authentication plans.
type AgentAuthService interface {
	Plans(context.Context) []agentauth.Plan
	Start(ctx context.Context, agentID string) (agentauth.StartResult, error)
	Logout(ctx context.Context, agentID string) (agentauth.StartResult, error)
}

// AgentAuthController owns the safe native authentication routes.
type AgentAuthController struct {
	Svc    AgentAuthService
	HostID string
}

// Register mounts the agent authentication routes.
func (c *AgentAuthController) Register(r chi.Router) {
	r.Get("/agents/auth-plans", c.list)
	r.Post("/agents/{agent}/auth", c.start)
	r.Post("/agents/{agent}/logout", c.logout)
	r.Get("/agents/{agent}/endpoint", c.endpoint)
	r.Put("/agents/{agent}/endpoint", c.endpoint)
	r.Delete("/agents/{agent}/endpoint", c.endpoint)
	r.Post("/agents/{agent}/endpoint/models", c.endpoint)
}

// AgentEndpointService is optional for clients of the native auth API.
type AgentEndpointService interface {
	Endpoint(context.Context, string) (harnessendpoint.Status, error)
	SetEndpoint(context.Context, string, harnessendpoint.Input) (harnessendpoint.Status, error)
	ClearEndpoint(context.Context, string) (harnessendpoint.Status, error)
	EndpointModels(context.Context, string, harnessendpoint.Input) ([]string, error)
}

func (c *AgentAuthController) endpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	expected := r.Header.Get("X-AO-Expected-Host-ID")
	if requestscope.IsLAN(r.Context()) || c.HostID == "" || (expected != c.HostID && (expected != "" || r.Method != http.MethodGet)) {
		envelope.WriteAPIError(w, r, http.StatusForbidden, "forbidden", "ENDPOINT_HOST_MISMATCH", "Verify the selected host before editing credentials.", nil)
		return
	}
	svc, ok := c.Svc.(AgentEndpointService)
	if !ok {
		apispec.NotImplemented(w, r, r.Method, r.URL.Path)
		return
	}
	id := chi.URLParam(r, "agent")
	ctx := r.Context()
	var in harnessendpoint.Input
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
			envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid endpoint profile.", nil)
			return
		}
	}
	var status harnessendpoint.Status
	var err error
	switch r.Method {
	case http.MethodGet:
		status, err = svc.Endpoint(ctx, id)
	case http.MethodDelete:
		status, err = svc.ClearEndpoint(ctx, id)
	case http.MethodPut:
		status, err = svc.SetEndpoint(ctx, id, in)
	case http.MethodPost:
		var ids []string
		ids, err = svc.EndpointModels(ctx, id, in)
		if err == nil {
			envelope.WriteJSON(w, http.StatusOK, AgentEndpointModelsResponse{HostID: c.HostID, AgentID: id, Models: ids})
			return
		}
	}
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, AgentEndpointResponse{HostID: c.HostID, AgentID: id, Endpoint: status})
}

func (c *AgentAuthController) list(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/agents/auth-plans")
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ListAgentAuthPlansResponse{Plans: c.Svc.Plans(r.Context())})
}

func (c *AgentAuthController) start(w http.ResponseWriter, r *http.Request) {
	c.startFlow(w, r, false)
}

func (c *AgentAuthController) logout(w http.ResponseWriter, r *http.Request) {
	c.startFlow(w, r, true)
}

func (c *AgentAuthController) startFlow(w http.ResponseWriter, r *http.Request, logout bool) {
	if c.Svc == nil {
		path := "/api/v1/agents/{agent}/auth"
		if logout {
			path = "/api/v1/agents/{agent}/logout"
		}
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	start := c.Svc.Start
	if logout {
		start = c.Svc.Logout
	}
	result, err := start(r.Context(), chi.URLParam(r, "agent"))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, StartAgentAuthResponse{
		AgentID:       result.AgentID,
		Action:        result.Action,
		Guidance:      result.Guidance,
		TerminalInput: result.TerminalInput,
		Terminal:      shellTerminalResponse(result.Terminal),
	})
}
