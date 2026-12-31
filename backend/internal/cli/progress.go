package cli

import (
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func newProgressCommand(c *commandContext) *cobra.Command {
	var project string

	cmd := &cobra.Command{
		Use:   "progress <session> [plan <offset=criterion>... | confirm <criterion> <result> | wait <criterion> <test> <RFC3339> | fail <criterion> <reason>]",
		Short: "Record verified checkpoints or read headless worker progress as JSON",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			id := args[0]
			if len(args) > 1 {
				e, err := progressEvent(args[1:], c.deps.Now())
				if err != nil {
					return usageError{err}
				}
				req := reportAPIRequest{SessionID: id, State: string(domain.ReportCheckpoint), Note: e.Note()}
				if err := domain.ValidateReportContent(domain.ReportCheckpoint, req.Note, "", nil); err != nil {
					return usageError{err}
				}
				var res reportAPIResponse
				if err := c.postJSON(ctx, "reports", req, &res); err != nil {
					return err
				}
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if project == "" {
				session, err := c.fetchScopedSession(ctx, id, "")
				if err != nil {
					return err
				}
				project = session.ProjectID
			}
			params := url.Values{"projectId": {project}}
			var response struct {
				Reports []struct {
					SessionID string             `json:"sessionId"`
					State     domain.ReportState `json:"state"`
					Note      string             `json:"note"`
					CreatedAt time.Time          `json:"createdAt"`
				} `json:"reports"`
			}
			if err := c.getJSON(ctx, apiPath("reports", params), &response); err != nil {
				return err
			}
			var rows []domain.ReportRecord
			for _, r := range response.Reports {
				if r.SessionID == id {
					rows = append(rows, domain.ReportRecord{State: r.State, Note: r.Note, CreatedAt: r.CreatedAt})
				}
			}
			var mem struct {
				Sessions []progressSample `json:"sessions"`
			}
			err := c.getJSON(ctx, apiPath("usage/sessions/memory", params), &mem)
			now := c.deps.Now()
			p, _ := domain.ReplayProgress(rows).At(now)
			if err == nil {
				for _, sample := range mem.Sessions {
					if sample.SessionID == id {
						sample.attach(&p, now)
					}
				}
			}
			return writeJSON(cmd.OutOrStdout(), p)
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Project ID for reading reports without a session lookup")
	cmd.Flags().Bool("json", false, "Output JSON (default)")
	return cmd
}

func progressEvent(args []string, now time.Time) (domain.ProgressEvent, error) {
	var e domain.ProgressEvent
	switch {
	case args[0] == "plan" && len(args) > 1:
		for _, arg := range args[1:] {
			offset, name, ok := strings.Cut(arg, "=")
			d, err := time.ParseDuration(offset)
			if !ok || err != nil || d%time.Second != 0 {
				return e, domain.ErrProgress
			}
			e.Plan = append(e.Plan, domain.ProgressStage{Criterion: name, BySeconds: int64(d / time.Second)})
		}
		var p domain.WorkerProgress
		return e, p.Apply(e, now)
	case args[0] == "confirm" && len(args) == 3:
		e.Stage, e.Result = args[1], args[2]
	case args[0] == "fail" && len(args) == 3:
		e.Stage, e.Failure = args[1], args[2]
	case args[0] == "wait" && len(args) == 4:
		at, err := time.Parse(time.RFC3339, args[3])
		if err != nil {
			return e, err
		}
		e.Stage, e.WaitingFor, e.CheckAt = args[1], args[2], &at
	default:
		return e, errors.New("invalid progress event, see ao progress --help")
	}
	return e, nil
}

type progressSample struct {
	SessionID string    `json:"sessionId"`
	SampledAt time.Time `json:"sampledAt"`
	Processes []struct {
		PID  int     `json:"pid"`
		PPID int     `json:"ppid"`
		CPU  float64 `json:"cpuPercent"`
	} `json:"processes"`
}

// The sessions endpoint also returns zero on its first sample. Only a
// positive delta proves measurement, and multiple roots preclude a split.
func (s progressSample) attach(p *domain.WorkerProgress, now time.Time) {
	if age := now.Sub(s.SampledAt); age < 0 || age > 30*time.Second {
		return
	}
	ids := map[int]bool{}
	for _, proc := range s.Processes {
		ids[proc.PID] = true
	}
	var root, children float64
	roots := 0
	for _, proc := range s.Processes {
		if ids[proc.PPID] {
			children += proc.CPU
		} else {
			roots++
			root = proc.CPU
		}
	}
	if roots == 1 && root+children > 0 {
		p.WorkerCPU, p.ChildrenCPU = &root, &children
	}
}
