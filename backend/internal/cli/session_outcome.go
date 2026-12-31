package cli

import (
	"context"
	"net/url"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type sessionReport struct {
	ID            string                     `json:"id"`
	LastError     string                     `json:"lastError"`
	SessionID     string                     `json:"sessionId"`
	ProjectID     string                     `json:"projectId"`
	CreatedAt     time.Time                  `json:"createdAt"`
	State         domain.ReportState         `json:"state"`
	DeliveryState domain.ReportDeliveryState `json:"deliveryState"`
	Outputs       []reportAPIOutput          `json:"outputs"`
}

// Reports are claims, independent of runtime status. Only read the mailbox
// once per project with idle artifact workers. A failed read leaves the
// daemon's session facts intact. A persisted result is not delivery or QA.
func (c *commandContext) readArtifactReports(ctx context.Context, sessions []sessionDTO) map[string]sessionReport {
	reports := make(map[string]sessionReport)
	projects := make(map[string]map[string]*sessionDTO)
	for i := range sessions {
		s := &sessions[i]
		if s.Kind != string(domain.KindWorker) || s.IsTerminated || s.ProjectID == "" ||
			s.OutputType != string(domain.SessionOutputArtifact) || len(s.PRs) != 0 ||
			s.StatusReadiness != "ready" || s.Status != string(domain.StatusIdle) || s.Activity.State != string(domain.ActivityIdle) {
			continue
		}
		if projects[s.ProjectID] == nil {
			projects[s.ProjectID] = make(map[string]*sessionDTO)
		}
		projects[s.ProjectID][s.ID] = s
	}
	for project, workers := range projects {
		var res struct {
			Reports []sessionReport `json:"reports"`
		}
		if err := c.getJSON(ctx, apiPath("reports", url.Values{"projectId": {project}}), &res); err != nil {
			continue
		}
		// ListProject returns creation order. A newer report supersedes a
		// previous claim even if the newer one has not been delivered yet.
		for i := len(res.Reports) - 1; i >= 0; i-- {
			r := res.Reports[i]
			s := workers[r.SessionID]
			if s == nil || r.ProjectID != project {
				continue
			}
			delete(workers, r.SessionID)
			if r.State != domain.ReportDone || r.CreatedAt.IsZero() || r.LastError == domain.ReportSupersededReason ||
				(s.LastUserMessageAt != nil && s.LastUserMessageAt.After(r.CreatedAt)) {
				continue
			}
			for _, out := range r.Outputs {
				if out.Kind == string(domain.ReportOutputArtifact) && out.Reference != "" {
					reports[s.ID] = r
					break
				}
			}
		}
	}
	return reports
}

// Keep the original acknowledged-only outcome projection for legacy callers.
func (c *commandContext) addArtifactOutcomes(ctx context.Context, sessions []sessionDTO) {
	reports := c.readArtifactReports(ctx, sessions)
	for i := range sessions {
		if r, ok := reports[sessions[i].ID]; ok && r.DeliveryState == domain.ReportAcknowledged {
			sessions[i].ReportedOutcome = "completed"
		}
	}
}
