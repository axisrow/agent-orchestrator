package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// sessionArchiveOptions collects the flags of `ao session archive`.
type sessionArchiveOptions struct {
	project string
	json    bool
	dryRun  bool
}

type sessionPRStateDTO struct {
	URL            string    `json:"url"`
	State          string    `json:"state"`
	HeadSHA        string    `json:"headSha"`
	SourceBranch   string    `json:"sourceBranch"`
	StateChangedAt time.Time `json:"stateChangedAt"`
}

// sessionPRListingDTO mirrors GET /sessions/{id}/pr: the tracked pull requests
// with their state, and the reported ones AO does not track.
type sessionPRListingDTO struct {
	SessionID string              `json:"sessionId"`
	PRs       []sessionPRStateDTO `json:"prs"`
	LinkedPRs []sessionPRStateDTO `json:"linkedPrs"`
}

// archiveRow is one live session as the dry-run judged it.
type archiveRow struct {
	SessionID string `json:"sessionId"`
	ProjectID string `json:"projectId,omitempty"`
	Eligible  bool   `json:"eligible"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail,omitempty"`
	// Rechecked is true when the candidate read found the session eligible, so
	// it was read again before being reported.
	Rechecked bool `json:"rechecked"`
}

type archiveOutput struct {
	DryRun bool         `json:"dryRun"`
	Data   []archiveRow `json:"data"`
	Meta   struct {
		Total    int `json:"total"`
		Eligible int `json:"eligible"`
		Skipped  int `json:"skipped"`
	} `json:"meta"`
}

func newSessionArchiveCommand(ctx *commandContext) *cobra.Command {
	var opts sessionArchiveOptions
	cmd := &cobra.Command{
		Use:   "archive",
		Short: "List the workers eligible for automatic archiving (dry-run only)",
		Long: `List the live workers automatic archiving would take, with the reason each is skipped.

A Git-backed worker is eligible only when confirmed Idle for at least two minutes,
none of its associated pull requests are open (drafts and reopened ones included),
and a fresh clean worktree matches a merged PR head from its current task window.
Unverified and non-Git results are skipped. Each eligible worker is
read again at once; anything unknown, incomplete, stale or changed skips it.

Only --dry-run exists. The command reads sessions, pull requests and Git facts; it archives,
terminates and cleans nothing.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return ctx.archiveSessions(cmd.Context(), cmd, opts)
		},
	}
	addSessionProjectFlag(cmd.Flags(), &opts.project, "Filter by project ID")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "List candidates and skip reasons; archive nothing")
	return cmd
}

func (c *commandContext) archiveSessions(ctx context.Context, cmd *cobra.Command, opts sessionArchiveOptions) error {
	if !opts.dryRun {
		return usageError{errors.New("automatic archiving is not enabled: pass --dry-run to list candidates")}
	}
	rows, err := c.archivePlan(ctx, opts.project)
	if err != nil {
		return err
	}
	return writeArchivePlan(cmd, rows, opts.json)
}

// archivePlan judges every live session. A candidate that passes is read again
// at once: the recheck an archive would need right before acting.
func (c *commandContext) archivePlan(ctx context.Context, project string) ([]archiveRow, error) {
	params := url.Values{}
	if project != "" {
		params.Set("project", project)
	}
	params.Set("active", "true")
	var res sessionListResponse
	if err := c.getJSON(ctx, apiPath("sessions", params), &res); err != nil {
		return nil, err
	}
	observedAt := c.deps.Now()
	rows := make([]archiveRow, 0, len(res.Sessions))
	for _, sess := range res.Sessions {
		candidate := archiveFacts(sess, observedAt)
		candidate.PRs, candidate.PRsComplete = c.archivePRs(ctx, sess.ID)
		decision := domain.DecideArchive(candidate, c.deps.Now())
		if decision.Reason == domain.ArchiveWorkspaceUnknown {
			candidate.Workspace = c.archiveWorkspace(ctx, sess.ID)
			decision = domain.DecideArchive(candidate, c.deps.Now())
		}
		row := archiveRow{SessionID: sess.ID, ProjectID: sess.ProjectID, Reason: string(decision.Reason), Detail: decision.Detail}
		if decision.Eligible() {
			row.Rechecked = true
			decision = c.archiveRecheck(ctx, candidate)
			row.Reason, row.Detail = string(decision.Reason), decision.Detail
		}
		row.Eligible = decision.Eligible()
		rows = append(rows, row)
	}
	// An interrupted run fails instead of reporting every worker as incomplete.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

func archiveFacts(sess sessionDTO, observedAt time.Time) domain.ArchiveFacts {
	facts := domain.ArchiveFacts{
		ID:              sess.ID,
		Kind:            domain.SessionKind(sess.Kind),
		Activity:        domain.ActivityState(sess.Activity.State),
		LastActivityAt:  sess.Activity.LastActivityAt,
		Status:          domain.SessionStatus(sess.Status),
		StatusReadiness: sess.StatusReadiness,
		IsTerminated:    sess.IsTerminated,
		ProvisionState:  domain.SessionProvisionState(sess.ProvisionState),
		ObservedAt:      observedAt,
	}
	if sess.LastUserMessageAt != nil {
		facts.LastUserPromptAt = *sess.LastUserMessageAt
	}
	return facts
}

// archivePRs reads every pull request associated with a session: the tracked
// ones with their state, and the reported ones AO does not track, whose state
// is unknown. A failed read is incomplete, never "no pull requests".
func (c *commandContext) archivePRs(ctx context.Context, id string) ([]domain.ArchivePR, bool) {
	var res sessionPRListingDTO
	if err := c.getJSON(ctx, "sessions/"+url.PathEscape(id)+"/pr", &res); err != nil {
		return nil, false
	}
	// The daemon sends empty arrays for known-empty lists. Missing or null lists
	// cannot establish that every association was checked for this worker.
	if res.SessionID != id || res.PRs == nil || res.LinkedPRs == nil {
		return nil, false
	}
	prs := make([]domain.ArchivePR, 0, len(res.PRs)+len(res.LinkedPRs))
	for _, pr := range res.PRs {
		prs = append(prs, domain.ArchivePR{URL: pr.URL, State: domain.PRState(pr.State), HeadSHA: pr.HeadSHA, SourceBranch: pr.SourceBranch, StateChangedAt: pr.StateChangedAt})
	}
	for _, pr := range res.LinkedPRs {
		prs = append(prs, domain.ArchivePR{URL: pr.URL})
	}
	return prs, true
}

func (c *commandContext) archiveWorkspace(ctx context.Context, id string) *domain.ArchiveWorkspace {
	var res struct {
		SessionID  string `json:"sessionId"`
		ArchiveGit *struct {
			HeadSHA          string `json:"headSha"`
			Branch           string `json:"branch"`
			Dirty            *bool  `json:"dirty"`
			OriginRepository string `json:"originRepository"`
			VerifiedPRURL    string `json:"verifiedPrUrl"`
		} `json:"archiveGit"`
	}
	if err := c.getJSON(ctx, "sessions/"+url.PathEscape(id)+"/workspace/archive-proof", &res); err != nil || res.SessionID != id {
		return nil
	}
	if res.ArchiveGit == nil || res.ArchiveGit.Dirty == nil {
		return nil
	}
	return &domain.ArchiveWorkspace{HeadSHA: res.ArchiveGit.HeadSHA, Branch: res.ArchiveGit.Branch, Dirty: *res.ArchiveGit.Dirty, OriginRepository: res.ArchiveGit.OriginRepository, VerifiedPRURL: res.ArchiveGit.VerifiedPRURL}
}

// archiveRecheck reads a candidate again at once and decides on that read.
func (c *commandContext) archiveRecheck(ctx context.Context, candidate domain.ArchiveFacts) domain.ArchiveDecision {
	var res sessionResponse
	if err := c.getJSON(ctx, "sessions/"+url.PathEscape(candidate.ID), &res); err != nil {
		return domain.ArchiveDecision{Reason: domain.ArchiveSnapshotStale, Detail: "recheck read failed: " + err.Error()}
	}
	fresh := archiveFacts(res.Session, c.deps.Now())
	fresh.PRs, fresh.PRsComplete = c.archivePRs(ctx, candidate.ID)
	if domain.DecideArchive(fresh, c.deps.Now()).Reason == domain.ArchiveWorkspaceUnknown {
		fresh.Workspace = c.archiveWorkspace(ctx, candidate.ID)
	}
	return domain.RecheckArchive(candidate, fresh, c.deps.Now())
}

func writeArchivePlan(cmd *cobra.Command, rows []archiveRow, asJSON bool) error {
	out := cmd.OutOrStdout()
	eligible := 0
	for _, row := range rows {
		if row.Eligible {
			eligible++
		}
	}
	if asJSON {
		res := archiveOutput{DryRun: true, Data: rows}
		res.Meta.Total = len(rows)
		res.Meta.Eligible = eligible
		res.Meta.Skipped = len(rows) - eligible
		return writeJSON(out, res)
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(out, "no live sessions; nothing was archived")
		return err
	}
	if _, err := fmt.Fprintf(out, "auto-archive dry-run: %d live session%s checked, %d eligible, %d skipped; nothing was archived\n",
		len(rows), pluralS(len(rows)), eligible, len(rows)-eligible); err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, group := range []struct {
		eligible bool
		title    string
	}{{true, "eligible, read again and confirmed"}, {false, "skipped"}} {
		if err := writeArchiveGroup(w, rows, group.eligible, group.title); err != nil {
			return err
		}
	}
	return w.Flush()
}

// writeArchiveGroup writes the rows of one verdict under their title, and
// nothing at all when there is none.
func writeArchiveGroup(w io.Writer, rows []archiveRow, eligible bool, title string) error {
	wrote := false
	for _, row := range rows {
		if row.Eligible != eligible {
			continue
		}
		if !wrote {
			if _, err := fmt.Fprintln(w, title+":"); err != nil {
				return err
			}
			wrote = true
		}
		detail := strings.TrimSpace(row.Detail)
		if eligible {
			detail = row.ProjectID
		}
		if _, err := fmt.Fprintf(w, "  %s\t%s\t%s\n", row.SessionID, row.Reason, detail); err != nil {
			return err
		}
	}
	return nil
}
