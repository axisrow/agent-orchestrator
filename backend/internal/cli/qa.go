package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type qaRun struct {
	ID            string              `json:"id"`
	PRURL         string              `json:"prUrl"`
	TargetSHA     string              `json:"targetSha"`
	QASessionID   string              `json:"qaSessionId"`
	TriggerSource string              `json:"triggerSource"`
	Status        string              `json:"status"`
	Verdict       string              `json:"verdict"`
	Scenarios     []domain.QAScenario `json:"scenarios"`
	FailureReason string              `json:"failureReason"`
}

type qaPRState struct {
	PRURL     string `json:"prUrl"`
	TargetSHA string `json:"targetSha"`
	CanStart  bool   `json:"canStart"`
	AutoStart bool   `json:"autoStart"`
	Reason    string `json:"reason"`
	Run       *qaRun `json:"run"`
	StaleRun  *qaRun `json:"staleRun"`
}

type listQAResponse struct {
	Mode string      `json:"mode"`
	PRs  []qaPRState `json:"prs"`
	Runs []qaRun     `json:"runs"`
}

type triggerQARequest struct {
	PRURL string `json:"prUrl,omitempty"`
}

type triggerQAResponse struct {
	PR      qaPRState `json:"pr"`
	Run     qaRun     `json:"run"`
	Created bool      `json:"created"`
}

type submitQARequest struct {
	RunID     string              `json:"runId"`
	PRURL     string              `json:"prUrl"`
	TargetSHA string              `json:"targetSha"`
	Scenarios []domain.QAScenario `json:"scenarios"`
}

func newQACommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "qa",
		Short: "QA acceptance passes for a worker's PR",
	}
	cmd.AddCommand(newQAListCommand(ctx), newQATriggerCommand(ctx), newQASubmitCommand(ctx))
	return cmd
}

func newQAListCommand(ctx *commandContext) *cobra.Command {
	var opts qaSessionOptions
	cmd := &cobra.Command{
		Use:   "list [worker-session-id]",
		Short: "Show a worker's QA state: the gate decision per PR and every recorded pass",
		Args:  atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			session, err := qaSessionArg(args, opts.session)
			if err != nil {
				return err
			}
			var res listQAResponse
			if err := ctx.getJSON(cmd.Context(), "sessions/"+url.PathEscape(session)+"/qa", &res); err != nil {
				return err
			}
			return writeQAList(cmd.OutOrStdout(), res)
		},
	}
	cmd.Flags().StringVar(&opts.session, "session", "", "Worker session id (or pass it as the positional argument)")
	return cmd
}

func newQATriggerCommand(ctx *commandContext) *cobra.Command {
	var opts qaTriggerOptions
	cmd := &cobra.Command{
		Use:   "trigger [worker-session-id]",
		Short: "Start a QA pass for a worker's approved PR head",
		Args:  atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			session, err := qaSessionArg(args, opts.session)
			if err != nil {
				return err
			}
			var res triggerQAResponse
			path := "sessions/" + url.PathEscape(session) + "/qa/trigger"
			if err := ctx.postJSON(cmd.Context(), path, triggerQARequest{PRURL: strings.TrimSpace(opts.prURL)}, &res); err != nil {
				return err
			}
			if res.Run.ID == "" || res.Run.PRURL == "" || res.Run.TargetSHA == "" {
				return fmt.Errorf("daemon returned an empty QA pass for %s", session)
			}
			out := cmd.OutOrStdout()
			if res.Created {
				_, err = fmt.Fprintf(out, "started QA pass %s for %s at %s\n", res.Run.ID, res.Run.PRURL, shortReviewSHA(res.Run.TargetSHA))
			} else {
				_, err = fmt.Fprintf(out, "QA pass %s already holds %s at %s\n", res.Run.ID, res.Run.PRURL, shortReviewSHA(res.Run.TargetSHA))
			}
			return err
		},
	}
	cmd.Flags().StringVar(&opts.session, "session", "", "Worker session id (or pass it as the positional argument)")
	cmd.Flags().StringVar(&opts.prURL, "pr", "", "Pull request to test (default: the worker's only PR)")
	return cmd
}

func newQASubmitCommand(ctx *commandContext) *cobra.Command {
	var opts qaSubmitOptions
	cmd := &cobra.Command{
		Use:   "submit [worker-session-id]",
		Short: "Record a QA report for one running pass of a worker's PR",
		Args:  atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctx.submitQA(cmd, args, opts)
		},
	}
	cmd.Flags().StringVar(&opts.session, "session", "", "Worker session id (or pass it as the positional argument)")
	cmd.Flags().StringVar(&opts.runID, "run", "", "QA run id (required)")
	cmd.Flags().StringVar(&opts.prURL, "pr", "", "Pull request the pass tests (required)")
	cmd.Flags().StringVar(&opts.sha, "sha", "", "Commit the pass tests (required)")
	cmd.Flags().StringVar(&opts.report, "report", "", "QA report, a JSON array of scenarios: a file path, or - to read from stdin (required)")
	return cmd
}

type qaSessionOptions struct {
	session string
}

type qaTriggerOptions struct {
	qaSessionOptions
	prURL string
}

type qaSubmitOptions struct {
	qaSessionOptions
	runID  string
	prURL  string
	sha    string
	report string
}

func (c *commandContext) submitQA(cmd *cobra.Command, args []string, opts qaSubmitOptions) error {
	session, err := qaSessionArg(args, opts.session)
	if err != nil {
		return err
	}
	runID, prURL, targetSHA := strings.TrimSpace(opts.runID), strings.TrimSpace(opts.prURL), strings.TrimSpace(opts.sha)
	for _, flag := range []struct {
		name, value string
	}{{"--run", runID}, {"--pr", prURL}, {"--sha", targetSHA}, {"--report", strings.TrimSpace(opts.report)}} {
		if flag.value == "" {
			return usageError{fmt.Errorf("usage: %s is required", flag.name)}
		}
	}
	// The report describes the commit it is submitted from: a checkout at any
	// other commit cannot vouch for the pass.
	head, err := c.deps.CommandOutput(cmd.Context(), "git", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return usageError{fmt.Errorf("--sha %s: this directory has no git checkout to submit from: %w", shortReviewSHA(targetSHA), err)}
	}
	if actual := strings.TrimSpace(string(head)); actual != targetSHA {
		return usageError{fmt.Errorf("--sha %s: this checkout is at %s, submit from the exact commit", targetSHA, actual)}
	}
	var raw []byte
	switch report := strings.TrimSpace(opts.report); report {
	case "-":
		raw, err = io.ReadAll(cmd.InOrStdin())
	default:
		raw, err = os.ReadFile(report)
	}
	if err != nil {
		return usageError{fmt.Errorf("--report: %w", err)}
	}
	var scenarios []domain.QAScenario
	if err := json.Unmarshal(raw, &scenarios); err != nil {
		return usageError{fmt.Errorf("--report: not a JSON array of scenarios: %w", err)}
	}
	message, err := c.recordQA(cmd.Context(), session, submitQARequest{RunID: runID, PRURL: prURL, TargetSHA: targetSHA, Scenarios: scenarios})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
	return err
}

func (c *commandContext) recordQA(ctx context.Context, session string, report submitQARequest) (string, error) {
	path := "sessions/" + url.PathEscape(session) + "/qa/submit"
	var res struct {
		Run qaRun `json:"run"`
	}
	if err := c.postJSON(ctx, path, report, &res); err != nil {
		return "", err
	}
	if res.Run.ID == "" || res.Run.Verdict == "" {
		return "", fmt.Errorf("daemon returned an empty QA result for %s", session)
	}
	return fmt.Sprintf("recorded %s QA result for %s at %s", res.Run.Verdict, res.Run.PRURL, shortReviewSHA(res.Run.TargetSHA)), nil
}

func qaSessionArg(args []string, flag string) (string, error) {
	session := strings.TrimSpace(flag)
	if len(args) == 1 {
		session = strings.TrimSpace(args[0])
	}
	if session == "" {
		return "", usageError{errors.New("usage: worker session id is required (positional or --session)")}
	}
	return session, nil
}

func writeQAList(w io.Writer, res listQAResponse) error {
	if _, err := fmt.Fprintf(w, "qa mode %s\n", res.Mode); err != nil {
		return err
	}
	for _, pr := range res.PRs {
		state := "no pass"
		if pr.Run != nil {
			state = qaRunText(*pr.Run)
		}
		if pr.StaleRun != nil {
			state += "; stale pass for " + shortReviewSHA(pr.StaleRun.TargetSHA) + ": " + qaRunText(*pr.StaleRun)
		}
		switch {
		case pr.Reason != "":
			state += " (" + pr.Reason + ")"
		case pr.AutoStart:
			state += " (auto start due)"
		case pr.CanStart:
			state += " (can start)"
		}
		if _, err := fmt.Fprintf(w, "%s at %s: %s\n", pr.PRURL, shortReviewSHA(pr.TargetSHA), state); err != nil {
			return err
		}
	}
	for _, run := range res.Runs {
		if _, err := fmt.Fprintf(w, "  pass %s: %s\n", run.ID, qaRunText(run)); err != nil {
			return err
		}
	}
	return nil
}

func qaRunText(run qaRun) string {
	switch {
	case run.Status == string(domain.ReviewRunComplete):
		return run.Verdict + " (" + strconv.Itoa(len(run.Scenarios)) + " scenario(s))"
	case run.Status == string(domain.ReviewRunFailed) && run.FailureReason == "auth_required":
		return "launch blocked (auth_required, no verdict). Sign in on the daemon host and retry QA"
	case run.Status == string(domain.ReviewRunFailed):
		return "failed (" + run.FailureReason + ")"
	case run.QASessionID != "":
		return run.Status + " (qa session " + run.QASessionID + ")"
	default:
		return run.Status
	}
}
