package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/envfilter"
)

const supervisedExitReportTimeout = 5 * time.Second

func newAgentProcessCommand(ctx *commandContext) *cobra.Command {
	root := &cobra.Command{
		Use:    "agent-process",
		Short:  "Run an AO-managed agent process (internal)",
		Hidden: true,
	}
	root.AddCommand(newAgentProcessSuperviseCommand(ctx))
	return root
}

func newAgentProcessSuperviseCommand(ctx *commandContext) *cobra.Command {
	var sessionID string
	var reviewID string
	var activityReviewID string
	var launchID string
	var confined bool
	cmd := &cobra.Command{
		Use:    "supervise (--session <id>|--review <id>) [--activity-review <id>] --launch <id> -- <command> [args...]",
		Short:  "Supervise one managed agent process (internal)",
		Hidden: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usageError{fmt.Errorf("agent command is required")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionID = strings.TrimSpace(sessionID)
			reviewID = strings.TrimSpace(reviewID)
			activityReviewID = strings.TrimSpace(activityReviewID)
			launchID = strings.TrimSpace(launchID)
			if (sessionID == "") == (reviewID == "") {
				return usageError{fmt.Errorf("exactly one of --session or --review is required")}
			}
			if activityReviewID != "" && sessionID == "" {
				return usageError{fmt.Errorf("--activity-review requires --session")}
			}
			activityID := sessionID
			if activityID == "" {
				activityID = reviewID
			}
			if !sessionIDPattern.MatchString(activityID) {
				return usageError{fmt.Errorf("invalid activity id")}
			}
			if activityReviewID != "" && !sessionIDPattern.MatchString(activityReviewID) {
				return usageError{fmt.Errorf("invalid review activity id")}
			}
			if !sessionIDPattern.MatchString(strings.TrimSpace(launchID)) {
				return usageError{fmt.Errorf("invalid launch id")}
			}
			if activityReviewID == "" {
				activityReviewID = reviewID
			}
			ctx.runSupervisedProcess(cmd.Context(), sessionID, activityReviewID, launchID, args, confined)
			return nil
		},
	}
	cmd.Flags().StringVar(&sessionID, "session", "", "AO session id")
	cmd.Flags().StringVar(&reviewID, "review", "", "AO review id")
	cmd.Flags().StringVar(&activityReviewID, "activity-review", "", "AO review id to receive process activity")
	cmd.Flags().StringVar(&launchID, "launch", "", "AO process launch id")
	cmd.Flags().BoolVar(&confined, "standalone-sandbox", false, "Require standalone reviewer confinement")
	return cmd
}

func (c *commandContext) runSupervisedProcess(ctx context.Context, sessionID, reviewID, launchID string, argv []string, confined bool) {
	var child *exec.Cmd
	var monitor standaloneMonitor
	if confined {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var err error
		child, err = c.confineReviewer(ctx, launchID, argv, &monitor)
		if err != nil {
			monitor.record("setup_failed", 0)
			_, _ = fmt.Fprintln(c.deps.Err, "ao: standalone sandbox setup failed")
			return
		}
	} else {
		child = exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec,forbidigo // interactive CLI child must inherit the caller's console.
		// Recheck at the last exec boundary, including after a shell or PTY
		// host has reconstructed its environment.
		if os.Getenv(envStandaloneReviewRunID) != "" {
			child.Env = envfilter.WithoutSCMCredentials(os.Environ())
		}
	}
	child.Stdin = c.deps.In
	child.Stdout = c.deps.Out
	child.Stderr = c.deps.Err

	if err := child.Start(); err != nil {
		if confined {
			monitor.record("start_failed", 0)
			_, _ = fmt.Fprintln(c.deps.Err, "ao: standalone sandbox start failed")
		} else {
			_, _ = fmt.Fprintf(c.deps.Err, "ao: start managed agent: %v\n", err)
		}
		c.reportSupervisedExit(sessionID, reviewID, launchID)
		return
	}
	monitor.record("started", 0)

	// The child shares the terminal foreground process group and therefore
	// receives Ctrl-C directly. Consume the supervisor's copy so it remains
	// alive long enough to reap the child and publish the exit observation.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	_ = child.Wait()
	signal.Stop(interrupts)
	if confined {
		monitor.record("exited", child.ProcessState.ExitCode())
	}

	c.reportSupervisedExit(sessionID, reviewID, launchID)
}

func (c *commandContext) reportSupervisedExit(sessionID, reviewID, launchID string) {
	// The standalone queue probes the exact supervised process. Its terminal
	// name is not a worker session to which activity can be delivered.
	if os.Getenv(envStandaloneReviewRunID) != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisedExitReportTimeout)
	defer cancel()
	activityID := sessionID
	path := "sessions/" + url.PathEscape(sessionID) + "/activity"
	var req any = setActivityAPIRequest{State: "exited", Event: "process-exited", LaunchID: launchID}
	if reviewID != "" {
		activityID = reviewID
		path = "reviews/" + url.PathEscape(reviewID) + "/activity"
		req = setReviewActivityAPIRequest{State: "exited", Event: "process-exited", LaunchID: launchID}
	}
	if err := c.postJSON(ctx, path, req, nil); err != nil {
		// Reconciliation will recover this event from process absence. Keep the
		// delivery failure visible without preventing the terminal's shell.
		c.reportHookFailure("agent-process", "process-exited", activityID, err)
	}
}
