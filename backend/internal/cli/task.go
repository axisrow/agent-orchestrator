package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// The open host executes one assigned worker. The central allocator owns
// assignment IDs and host placement; this command creates no second queue.
// Keep upstream's machine-readable task shape and separately show the fact
// that independent acceptance has not been established by the host.
type taskResult struct {
	Status     string         `json:"status"`
	TaskID     string         `json:"taskId"`
	SessionIDs []string       `json:"sessionIds"`
	Reason     string         `json:"reason"`
	Fix        string         `json:"fix"`
	SuperAO    taskAcceptance `json:"superao"`
}
type taskAcceptance struct {
	AssignmentID  string              `json:"assignmentId,omitempty"`
	VerifiedReady bool                `json:"verifiedReady"`
	Result        *taskReportedResult `json:"result,omitempty"`
}

// Independently queryable persisted evidence, not proof of artifact content
// or acceptance. The stable report ID and output positions identify the
// outputs in GET /reports; only a hash of the opaque reference is exported.
type taskReportedResult struct {
	ReportID         string                     `json:"reportId"`
	ReportedAt       time.Time                  `json:"reportedAt"`
	State            string                     `json:"state"`
	DeliveryState    domain.ReportDeliveryState `json:"deliveryState"`
	RecipientMissing bool                       `json:"recipientMissing"`
	ArtifactOutputs  []taskArtifactOutput       `json:"artifactOutputs"`
}
type taskArtifactOutput struct {
	OutputIndex     int    `json:"outputIndex"`
	ReferenceSHA256 string `json:"referenceSha256"`
}

func taskResultFromReport(r sessionReport) *taskReportedResult {
	if !validTerminalSession(r.ID) {
		return nil
	}
	switch r.DeliveryState {
	case domain.ReportPending, domain.ReportClaimed, domain.ReportAcknowledged, domain.ReportStale:
	default:
		return nil
	}
	out := &taskReportedResult{ReportID: r.ID, ReportedAt: r.CreatedAt, State: "reported_done", DeliveryState: r.DeliveryState, RecipientMissing: r.DeliveryState == domain.ReportPending && r.LastError == "project has no active orchestrator"}
	for i, a := range r.Outputs {
		if a.Kind == string(domain.ReportOutputArtifact) && strings.TrimSpace(a.Reference) != "" {
			out.ArtifactOutputs = append(out.ArtifactOutputs, taskArtifactOutput{OutputIndex: i, ReferenceSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(a.Reference)))})
		}
	}
	if len(out.ArtifactOutputs) == 0 {
		return nil
	}
	return out
}

type taskCommandError struct {
	code int
	msg  string
}

func (e taskCommandError) Error() string { return e.msg }

type taskDelegateRequest struct {
	ClientRequestID string `json:"clientRequestId"`
	ProjectID       string `json:"projectId"`
	Brief           string `json:"brief"`
	Agent           string `json:"agent,omitempty"`
}

func newTaskCommand(c *commandContext) *cobra.Command {
	root := &cobra.Command{Use: "task", Short: "Execute and observe an assigned worker task", Long: "Execute a single assignment on this local host; the central allocator selects the host and issues the stable request ID. This is the worker-only upstream-compatible subset, not a local replacement for the allocator. Status done is limited to an acknowledged artifact completion report. JSON superao.result exposes a persisted artifact report independently of legacy delivery; code/PR results and independent acceptance are not established by this command."}
	var project, agent, requestID, base string
	var worker, wait, asJSON bool
	var timeout time.Duration
	start := &cobra.Command{Use: "start <brief>", Args: usageArgs(cobra.ExactArgs(1)), Short: "Start a worker using a stable assignment request ID", RunE: func(cmd *cobra.Command, args []string) error {
		brief := strings.TrimSpace(args[0])
		if !worker || strings.TrimSpace(project) == "" || brief == "" || requestID == "" || len(requestID) > 128 || strings.TrimSpace(requestID) != requestID || strings.IndexFunc(requestID, unicode.IsControl) >= 0 || timeout <= 0 {
			return usageError{fmt.Errorf("task start requires --worker, --project, --request-id, brief and positive timeout")}
		}
		if base != "" {
			return usageError{fmt.Errorf("--base is unsupported by this daemon's delegate contract")}
		}
		req := taskDelegateRequest{ClientRequestID: requestID, ProjectID: strings.TrimSpace(project), Brief: brief, Agent: strings.TrimSpace(agent)}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		res, err := c.startAssignedTask(ctx, req)
		if err == nil && wait {
			res, err = c.waitAssignedTask(ctx, res.TaskID, timeout, "started")
			res.SuperAO.AssignmentID = requestID
		}
		return writeAssignedTask(cmd, res, asJSON, err)
	}}
	start.Flags().BoolVar(&worker, "worker", false, "Execute one assigned worker (required on this host)")
	start.Flags().StringVar(&project, "project", "", "Explicit local project ID")
	start.Flags().StringVar(&agent, "agent", "", "Worker agent")
	start.Flags().StringVar(&requestID, "request-id", "", "Stable assignment ID supplied by the caller")
	start.Flags().StringVar(&base, "base", "", "Reserved upstream flag; unsupported on this host")
	start.Flags().BoolVar(&wait, "wait", false, "Wait for observed work, not merely receipt")
	start.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	start.Flags().DurationVar(&timeout, "timeout", 120*time.Second, "Wait timeout")
	root.AddCommand(start)
	for _, waiting := range []bool{false, true} {
		var jsonOutput bool
		var timeLimit time.Duration
		var until string
		name := "status"
		if waiting {
			name = "wait"
		}
		cmd := &cobra.Command{Use: name + " <taskId>", Args: usageArgs(cobra.ExactArgs(1)), Short: "Observe a worker task by its receipt ID", RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if !validTerminalSession(id) {
				return usageError{fmt.Errorf("valid taskId is required")}
			}
			var res taskResult
			var err error
			if waiting {
				if timeLimit <= 0 || (until != "started" && until != "done") {
					return usageError{fmt.Errorf("positive timeout and --until started|done required")}
				}
				ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
				defer stop()
				res, err = c.waitAssignedTask(ctx, id, timeLimit, until)
			} else {
				res, err = c.readAssignedTask(cmd.Context(), id)
			}
			return writeAssignedTask(cmd, res, jsonOutput, err)
		}}
		cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
		if waiting {
			cmd.Flags().DurationVar(&timeLimit, "timeout", 120*time.Second, "Wait timeout")
			cmd.Flags().StringVar(&until, "until", "started", "Wait until sustained activity or acknowledged artifact report (not independent acceptance)")
		}
		root.AddCommand(cmd)
	}
	return root
}

func (c *commandContext) startAssignedTask(ctx context.Context, req taskDelegateRequest) (taskResult, error) {
	res := taskResult{Status: "starting", SessionIDs: []string{}, SuperAO: taskAcceptance{AssignmentID: req.ClientRequestID}}
	type receipt struct {
		OK       bool   `json:"ok"`
		WorkerID string `json:"workerId"`
	}
	// Never reuse a partially decoded receipt across attempts.
	attempt := func() (receipt, error) {
		var out receipt
		err := c.postSetupJSON(ctx, "orchestrators/delegate", req, &out)
		return out, err
	}
	out, err := attempt()
	var apiErr apiResponseError
	lost := err != nil && !errors.As(err, &apiErr)
	// Reuse the exact upstream replay path: only one retry, identical request
	// ID and payload, whose fingerprint is checked by the existing daemon.
	if lost && ctx.Err() == nil {
		out, err = attempt()
	}
	if err != nil {
		if lost || !errors.As(err, &apiErr) || apiErr.ErrorBody.Code == "CLIENT_REQUEST_INCOMPLETE" || apiErr.StatusCode >= 500 {
			res.Reason = "assignment receipt is unconfirmed"
			res.Fix = "reconcile the same request ID on this host; do not create a new assignment"
			return res, taskCommandError{4, res.Reason}
		}
		res.Status = "failed"
		res.Reason = fmt.Sprintf("assignment rejected by daemon (HTTP %d)", apiErr.StatusCode)
		if apiErr.ErrorBody.Code == "CLIENT_REQUEST_CONFLICT" {
			res.Reason = "assignment ID belongs to a different task (CLIENT_REQUEST_CONFLICT)"
		}
		return res, taskCommandError{1, res.Reason}
	}
	if !out.OK || !validTerminalSession(out.WorkerID) {
		res.Reason = "daemon returned no valid successful worker receipt; receipt unconfirmed"
		res.Fix = "reconcile the same request ID; do not create a new assignment"
		return res, taskCommandError{4, res.Reason}
	}
	res.TaskID = out.WorkerID
	res.SessionIDs = []string{out.WorkerID}
	res.Reason = "assignment received; work not yet observed"
	return res, nil
}

func (c *commandContext) readAssignedTask(ctx context.Context, id string) (taskResult, error) {
	r := taskResult{Status: "starting", TaskID: id, SessionIDs: []string{id}}
	var out sessionResponse
	if err := c.getJSON(ctx, "sessions/"+url.PathEscape(id), &out); err != nil {
		r.Reason = "task observation unavailable"
		r.Fix = "reconcile this task on its assigned host; do not resubmit"
		return r, taskCommandError{4, r.Reason}
	}
	s := out.Session
	if s.ID != id || s.Kind != "worker" {
		r.Status = "failed"
		r.Reason = "task receipt does not identify a worker"
		return r, taskCommandError{1, r.Reason}
	}
	if s.ProvisionState == "failed" || s.LastTurnError != "" || s.IsTerminated || s.Activity.State == "exited" {
		r.Status = "failed"
		r.Reason = "worker failed or exited without observed completion"
		return r, taskCommandError{1, r.Reason}
	}
	if s.StatusReadiness != "ready" || s.ProvisionState == "provisioning" {
		r.Reason = "worker status is unknown or still checking"
		return r, nil
	}
	if s.Activity.State == "blocked" || s.Activity.State == "waiting_input" {
		r.Status = "needs_input"
		r.Reason = "worker requires input"
		return r, taskCommandError{3, r.Reason}
	}
	if s.Activity.State == "active" {
		r.Status = "running"
		r.Reason = "worker activity observed"
		return r, nil
	}
	// Reuse the fork's existing conservative report/artifact outcome projection.
	// Do not infer completion from an idle pane, a prompt ACK, or a PR status.
	if report, ok := c.readArtifactReports(ctx, []sessionDTO{s})[s.ID]; ok {
		r.SuperAO.Result = taskResultFromReport(report)
		if report.DeliveryState == domain.ReportAcknowledged {
			r.Status = "done"
			r.Reason = "acknowledged completion report with artifact; independent acceptance not verified"
			return r, nil
		}
		if r.SuperAO.Result != nil {
			r.Reason = "artifact completion report persisted; legacy delivery and independent acceptance not confirmed"
			return r, nil
		}
	}
	r.Status = "starting"
	r.Reason = "no correlated completion or active work observed"
	return r, nil
}

func (c *commandContext) waitAssignedTask(ctx context.Context, id string, timeout time.Duration, until string) (taskResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var activeSince time.Time
	for {
		r, err := c.readAssignedTask(ctx, id)
		if err != nil || r.Status == "done" {
			return r, err
		}
		// Match upstream's five-second running settle: a failed login or
		// quota rejection just after pickup must not be called a start.
		if until == "started" && r.Status == "running" {
			if activeSince.IsZero() {
				activeSince = time.Now()
			}
			if time.Since(activeSince) >= 5*time.Second {
				return r, nil
			}
		} else {
			activeSince = time.Time{}
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			r.Fix = "continue observing this task; do not resubmit"
			reason := "observation timed out"
			if errors.Is(ctx.Err(), context.Canceled) {
				reason = "observation interrupted"
			}
			return r, taskCommandError{4, reason}
		case <-timer.C:
		}
	}
}
func writeAssignedTask(cmd *cobra.Command, r taskResult, asJSON bool, err error) error {
	if asJSON {
		if e := writeJSON(cmd.OutOrStdout(), r); e != nil {
			return e
		}
	} else {
		if _, e := fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s\n", r.TaskID, r.Status, r.Reason); e != nil {
			return e
		}
	}
	return err
}
