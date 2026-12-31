package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
	"github.com/aoagents/agent-orchestrator/backend/internal/stateaudit"
	"github.com/aoagents/agent-orchestrator/backend/internal/tmuxbin"
)

type sessionAuditOptions struct {
	json bool
}

// sessionAuditDTO mirrors the session read model fields the audit compares.
type sessionAuditDTO struct {
	ID             string          `json:"id"`
	ProjectID      string          `json:"projectId"`
	Kind           string          `json:"kind"`
	Mode           string          `json:"mode"`
	Harness        string          `json:"harness"`
	Status         string          `json:"status"`
	Activity       sessionActivity `json:"activity"`
	IsTerminated   bool            `json:"isTerminated"`
	ProvisionState string          `json:"provisionState"`
	TerminalHandle string          `json:"terminalHandleId"`

	TurnFailure *domain.TurnFailure `json:"turnFailure"`
}

type sessionAuditListResponse struct {
	Sessions []sessionAuditDTO `json:"sessions"`
}

func newSessionAuditCommand(ctx *commandContext) *cobra.Command {
	var opts sessionAuditOptions
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Check reported session states against their terminals (read-only)",
		Long: "Check AO's reported session states against what each session's terminal shows. " +
			"Read-only: it lists the sessions, enumerates the terminals AO itself hosts, reads each rendered screen " +
			"without sending input, and reports match, missed state, false status or unverified for every session. " +
			"It changes no session and resolves nothing itself. Terminal text is never printed; " +
			"--json prints the full report.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return ctx.auditSessions(cmd.Context(), cmd, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output the full report as JSON")
	return cmd
}

func (c *commandContext) auditSessions(ctx context.Context, cmd *cobra.Command, opts sessionAuditOptions) error {
	src, err := c.auditSources()
	if err != nil {
		return err
	}
	report, err := stateaudit.Run(ctx, src)
	if err != nil {
		return err
	}
	if opts.json {
		return writeJSON(cmd.OutOrStdout(), report)
	}
	return writeSessionAudit(cmd.OutOrStdout(), report)
}

func (c *commandContext) auditSources() (stateaudit.Sources, error) {
	cfg, err := config.Load()
	if err != nil {
		return stateaudit.Sources{}, err
	}
	socket, socketKnown := auditTmuxSocket(cfg.RunFilePath)
	collector := &stateaudit.Collector{
		RunFilePath:     cfg.RunFilePath,
		TmuxSocket:      socket,
		TmuxSocketKnown: socketKnown,
		PidAlive:        c.deps.ProcessAlive,
		Tmux:            c.auditTmux,
		Now:             c.deps.Now,
	}
	return stateaudit.Sources{
		Sessions:  c.auditSessionSnapshot,
		Terminals: collector.Terminals,
		Read:      collector.Read,
		Now:       c.deps.Now,
	}, nil
}

// auditTmuxSocket says which tmux server the daemon runs its tmux-backed
// sessions on. The daemon names it in running.json. A daemon older than that
// field leaves it out, and then the environment is the fallback, because a
// daemon passes its own on to the sessions it launches. From any other shell
// the socket is not known, and the audit must not guess: the default socket
// is shared with the person at the machine.
func auditTmuxSocket(runFilePath string) (socket string, known bool) {
	if info, err := runfile.Read(runFilePath); err == nil && info != nil && info.TmuxSocketName != nil {
		return *info.TmuxSocketName, true
	}
	if socket := strings.TrimSpace(os.Getenv("AO_TMUX_SOCKET_NAME")); socket != "" {
		return socket, true
	}
	return "", false
}

// auditSessionSnapshot lists the non-terminated sessions once.
func (c *commandContext) auditSessionSnapshot(ctx context.Context) ([]stateaudit.Session, error) {
	var list sessionAuditListResponse
	if err := c.getJSON(ctx, apiPath("sessions", url.Values{"active": {"true"}}), &list); err != nil {
		return nil, err
	}
	out := make([]stateaudit.Session, 0, len(list.Sessions))
	for _, s := range list.Sessions {
		out = append(out, stateaudit.Session{
			ID:             s.ID,
			TurnFailure:    s.TurnFailure,
			ProjectID:      s.ProjectID,
			Kind:           s.Kind,
			Mode:           s.Mode,
			Harness:        s.Harness,
			Status:         s.Status,
			Activity:       s.Activity.State,
			IsTerminated:   s.IsTerminated,
			Handle:         s.TerminalHandle,
			ProvisionState: s.ProvisionState,
			LastActivityAt: s.Activity.LastActivityAt,
		})
	}
	return out, nil
}

// auditTmux runs one tmux command with the binary AO resolves. It is only
// called for a session whose handle routes to tmux.
func (c *commandContext) auditTmux(ctx context.Context, args ...string) ([]byte, error) {
	tmux, err := tmuxbin.ResolveWith(os.Getenv("AO_TMUX_BINARY"), c.deps.Executable, c.deps.LookPath)
	if err != nil {
		return nil, err
	}
	return c.deps.CommandOutput(ctx, tmux.Path, args...)
}

func writeSessionAudit(out io.Writer, report *stateaudit.Report) error {
	s := report.Summary
	_, err := fmt.Fprintf(out, "AO state audit %s (read-only)\n", report.StartedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	lines := []string{
		fmt.Sprintf("sessions: %d listed (%d worker, %d standalone, %d orchestrator, %d exited)",
			s.Sessions[stateaudit.ClassWorker]+s.Sessions[stateaudit.ClassStandalone]+s.Sessions[stateaudit.ClassOrchestrator]+s.Sessions[stateaudit.ClassExited],
			s.Sessions[stateaudit.ClassWorker], s.Sessions[stateaudit.ClassStandalone], s.Sessions[stateaudit.ClassOrchestrator], s.Sessions[stateaudit.ClassExited]),
		fmt.Sprintf("terminals: %d found (%d live, %d joined to a listed session, %d unmatched, %d reviewer panes)",
			s.Terminals.Found, s.Terminals.Live, s.Terminals.Joined, s.Terminals.Unmatched, s.Terminals.Reviewer),
		fmt.Sprintf("in scope: %d, with a live terminal: %d", s.InScope, s.WithLiveTerminal),
		fmt.Sprintf("results: %d match, %d missed state, %d false status, %d unverified, %d out of scope",
			s.Results[stateaudit.ResultMatch], s.Results[stateaudit.ResultMissedState], s.Results[stateaudit.ResultFalseStatus],
			s.Results[stateaudit.ResultUnverified], s.Results[stateaudit.ResultOutOfScope]),
	}
	if len(s.UnverifiedReasons) > 0 {
		lines = append(lines, "unverified: "+countsLine(s.UnverifiedReasons))
	}
	sources := make([]string, 0, len(report.Sources))
	for source, state := range report.Sources {
		if state != "ok" {
			sources = append(sources, source+": "+state)
		}
	}
	sort.Strings(sources)
	for _, source := range sources {
		lines = append(lines, "source "+source)
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(out, line); err != nil {
			return err
		}
	}

	var attention []stateaudit.Row
	for _, row := range report.Rows {
		if row.Result != stateaudit.ResultMatch && row.Result != stateaudit.ResultOutOfScope {
			attention = append(attention, row)
		}
	}
	if len(attention) == 0 {
		_, err = fmt.Fprintln(out, "every compared session matches its terminal")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "SESSION\tCLASS\tADVERTISED\tOBSERVED\tRESULT\tREASONS"); err != nil {
		return err
	}
	for _, row := range attention {
		advertised := row.Advertised.Status
		if advertised != string(row.Advertised.State) {
			advertised = row.Advertised.Status + " / " + string(row.Advertised.State)
		}
		observed := "-"
		if row.Observed.Code != "" {
			observed = string(row.Observed.State) + " (" + row.Observed.Code + ")"
		}
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", row.SessionID, row.Class, advertised, observed, row.Result, strings.Join(row.Reasons, ",")); err != nil {
			return err
		}
	}
	return table.Flush()
}

// countsLine renders a count per reason, in a stable order.
func countsLine(counts map[string]int) string {
	parts := make([]string, 0, len(counts))
	for reason, n := range counts {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}
