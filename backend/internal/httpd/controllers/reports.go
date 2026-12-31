package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
)

// ReportService is the controller-facing report creation contract.
type ReportService interface {
	Create(context.Context, reportsvc.CreateInput) (domain.ReportRecord, error)
}

type reportProjectReader interface {
	ListProject(context.Context, domain.ProjectID) ([]domain.ReportRecord, error)
}

// ReportsController owns the /reports routes.
type ReportsController struct{ Svc ReportService }

// Register mounts report routes on r.
func (c *ReportsController) Register(r chi.Router) {
	r.Post("/reports", c.create)
	r.Get("/reports", c.list)
	r.Get("/reports/deliveries/stuck", c.stuck)
	r.Get("/reports/deliveries/metrics", c.metrics)
}

// reportStuckReader is the stuck-delivery visibility slice of the report
// service (fork issue #211). Asserted like reportProjectReader so the
// controller keeps working against the creation-only surface in tests.
type reportStuckReader interface {
	StuckDeliveries(ctx context.Context) ([]reportsvc.StuckDeliveryGroup, error)
}

// reportMetricsReader is the delivery-metrics slice of the report service
// (fork issue #242), computed read-only from the append-only delivery event
// journal.
type reportMetricsReader interface {
	DeliveryMetrics(ctx context.Context) (reportsvc.DeliveryMetricsReport, error)
}

// metrics serves the delivery outcome distribution behind `ao doctor`'s
// Deliveries section. Informational by contract: shares and ages, never a
// verdict about the daemon's health.
func (c *ReportsController) metrics(w http.ResponseWriter, r *http.Request) {
	reader, ok := c.Svc.(reportMetricsReader)
	if !ok {
		apispec.NotImplemented(w, r, "GET", "/api/v1/reports/deliveries/metrics")
		return
	}
	metrics, err := reader.DeliveryMetrics(r.Context())
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	response := DeliveryMetricsResponse{
		Window:     deliveryWindowMetricsResponse(metrics.Window),
		AllTime:    deliveryWindowMetricsResponse(metrics.AllTime),
		PerProject: make([]DeliveryProjectMetricsResponse, len(metrics.PerProject)),
	}
	for i, project := range metrics.PerProject {
		response.PerProject[i] = DeliveryProjectMetricsResponse{
			ProjectID: project.ProjectID, Reports: project.Reports,
			Acknowledged: project.Acknowledged, Stale: project.Stale, Superseded: project.Superseded,
			DeliveryRatePct: project.DeliveryRatePct,
		}
	}
	envelope.WriteJSON(w, http.StatusOK, response)
}

func deliveryWindowMetricsResponse(m reportsvc.DeliveryMetrics) DeliveryWindowMetricsResponse {
	return DeliveryWindowMetricsResponse{
		Reports: m.Reports, Acknowledged: m.Acknowledged, Stale: m.Stale,
		Superseded: m.Superseded, Open: m.Open,
		DeliveryRatePct: m.DeliveryRatePct, StaleSharePct: m.StaleSharePct,
		SupersededSharePct:       m.SupersededSharePct,
		MedianDeliveryAgeSeconds: m.MedianDeliveryAgeSeconds, P95DeliveryAgeSeconds: m.P95DeliveryAgeSeconds,
		StaleByCause: m.StaleByCause,
	}
}

// stuck serves the read-only stuck-delivery groups behind `ao doctor`'s
// Deliveries section. Informational by contract: an empty group list is the
// healthy answer, never an error.
func (c *ReportsController) stuck(w http.ResponseWriter, r *http.Request) {
	reader, ok := c.Svc.(reportStuckReader)
	if !ok {
		apispec.NotImplemented(w, r, "GET", "/api/v1/reports/deliveries/stuck")
		return
	}
	groups, err := reader.StuckDeliveries(r.Context())
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	response := ListStuckDeliveriesResponse{Groups: make([]StuckDeliveryGroupResponse, len(groups))}
	for i, group := range groups {
		response.Groups[i] = StuckDeliveryGroupResponse{
			ProjectID: string(group.ProjectID), SessionID: string(group.SessionID),
			Recipient: group.Recipient, CauseClass: group.CauseClass, Cause: group.Cause,
			Attempts: group.Attempts, AgeSeconds: group.Age.Seconds(),
			OldestDeliveryAt: group.OldestDeliveryAt, Deliveries: group.Deliveries,
			Zombie: group.Zombie, Terminal: group.Terminal,
		}
	}
	envelope.WriteJSON(w, http.StatusOK, response)
}

func (c *ReportsController) list(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/reports")
		return
	}
	reader, ok := c.Svc.(reportProjectReader)
	if !ok {
		apispec.NotImplemented(w, r, "GET", "/api/v1/reports")
		return
	}
	projectID := domain.ProjectID(r.URL.Query().Get("projectId"))
	if projectID == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "validation", "REPORT_PROJECT_REQUIRED", "Project id is required", nil)
		return
	}
	records, err := reader.ListProject(r.Context(), projectID)
	if err != nil {
		envelope.WriteErrorWithCode(w, r, err, "REPORT_LIST_FAILED", "Unable to list reports")
		return
	}
	now := time.Now()
	response := ListReportsResponse{Reports: make([]ReportResponse, len(records))}
	for i, record := range records {
		outputs := make([]ReportOutputResponse, len(record.Outputs))
		for j, output := range record.Outputs {
			outputs[j] = ReportOutputResponse{Kind: string(output.Kind), Reference: output.Reference, Label: output.Label}
		}
		availableAt := record.AvailableAt
		response.Reports[i] = ReportResponse{
			RecipientSessionID: string(record.RecipientSessionID),
			ID:                 record.ID, SessionID: string(record.SessionID), ProjectID: string(record.ProjectID),
			State: string(record.State), Note: record.Note, Message: record.Message,
			Outputs: outputs, CreatedAt: record.CreatedAt, RepeatCount: record.RepeatCount,
			DeliveryState: string(record.DeliveryState), DeliveryAttempts: record.DeliveryAttempts,
			AvailableAt: &availableAt, LastError: record.LastError,
		}
		if record.State == domain.ReportWaiting {
			response.Reports[i].WaitCondition = record.WaitCondition
			response.Reports[i].WaitUntil = &record.WaitUntil
			response.Reports[i].WaitExpired = !now.Before(record.WaitUntil)
		}
	}
	envelope.WriteJSON(w, http.StatusOK, response)
}

func (c *ReportsController) create(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/reports")
		return
	}
	var req CreateReportRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	outputs := make([]domain.ReportOutput, len(req.Outputs))
	for i, output := range req.Outputs {
		outputs[i] = domain.ReportOutput{Kind: domain.ReportOutputKind(output.Kind), Reference: output.Reference, Label: output.Label}
	}
	rec, err := c.Svc.Create(r.Context(), reportsvc.CreateInput{
		SessionID: domain.SessionID(req.SessionID), State: domain.ReportState(req.State),
		WaitFor: req.WaitFor, WaitCondition: req.WaitCondition, RequestID: req.RequestID, Note: req.Note, Message: req.Message, Outputs: outputs,
	})
	if err != nil {
		envelope.WriteErrorWithCode(w, r, err, "REPORT_CREATE_FAILED", "Unable to create report")
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, CreateReportResponse{ID: rec.ID})
}
