package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// sessionWaitResult describes an observed activity boundary, not the result of
// an assigned task or a particular message. Use task wait or send --wait for
// their stronger, separately correlated receipts.
type sessionWaitResult struct {
	SessionID           string              `json:"sessionId"`
	State               string              `json:"state"`
	Status              string              `json:"status,omitempty"`
	Readiness           string              `json:"statusReadiness,omitempty"`
	WorkerWaits         []domain.WorkerWait `json:"workerWaits,omitempty"`
	WaitedSeconds       int                 `json:"waitedSeconds"`
	CompletionConfirmed bool                `json:"completionConfirmed"`
}

type sessionWaitObservation struct {
	birth    time.Time
	project  string
	terminal string
	activeAt time.Time
	lastAt   time.Time
}

// safePendingWaits preserves the daemon's durable public correlation ID and
// reason, but never repeats arbitrary descriptions or unknown unblocker values.
func safePendingWaits(s sessionDTO) (waits []domain.WorkerWait, pending bool) {
	seen := map[string]bool{}
	for _, w := range s.WorkerWaits {
		if w.State != "pending" {
			continue
		}
		pending = true
		if len(w.ID) != 64 || strings.ToLower(w.ID) != w.ID || w.StartedAt.IsZero() || seen[w.ID] {
			continue
		}
		if _, err := hex.DecodeString(w.ID); err != nil {
			continue
		}
		safe := domain.NewWorkerWait(domain.SessionID(s.ID), w.Reason, w.StartedAt, "")
		safe.ID = w.ID
		if safe.Unblocker != w.Unblocker {
			safe = domain.NewWorkerWait(domain.SessionID(s.ID), domain.SessionWaitUnknown, w.StartedAt, "")
			safe.ID = w.ID
		}
		seen[w.ID] = true
		waits = append(waits, safe)
	}
	return waits, pending
}

// Keep only the vocabulary of the existing session read model. Unknown
// server text is never an output field or evidence of settlement.
func sessionWaitStatus(status string) string {
	switch status {
	case "working", "pr_open", "draft", "ci_failed", "waiting_for_ci", "review_pending",
		"merge_blocked", "changes_requested", "commented", "approved", "mergeable", "merged",
		"needs_input", "exited", "idle", "terminated", "no_signal", "unknown_error":
		return status
	default:
		return "unknown"
	}
}

func sessionWaitReadiness(readiness string) string {
	switch readiness {
	case "ready", "checking", "unavailable":
		return readiness
	default:
		return "unknown"
	}
}

// observeSessionWait keeps status readiness, durable wait reasons and observed
// activity distinct. A changed row birth/terminal or a backwards activity
// cursor cannot settle a previously observed active session.
func observeSessionWait(id string, s sessionDTO, prior *sessionWaitObservation) (sessionWaitResult, bool, int) {
	r := sessionWaitResult{SessionID: id, Status: sessionWaitStatus(s.Status), Readiness: sessionWaitReadiness(s.StatusReadiness)}
	finish := func(state string, code int) (sessionWaitResult, bool, int) {
		r.State = state
		return r, true, code
	}
	if s.ID != id || s.CreatedAt.IsZero() {
		return finish("unverified", 1)
	}
	if prior.birth.IsZero() {
		prior.birth, prior.project, prior.terminal = s.CreatedAt, s.ProjectID, s.TerminalHandleID
	} else if !prior.birth.Equal(s.CreatedAt) || prior.project != s.ProjectID || prior.terminal != s.TerminalHandleID {
		return finish("identity_changed", 1)
	}
	switch {
	case s.IsTerminated:
		return finish("terminated", 1)
	case s.ProvisionState == "failed":
		return finish("failed", 1)
	case s.StatusReadiness == "checking" || s.ProvisionState == "provisioning":
		prior.activeAt = time.Time{}
		return r, false, 0
	case s.StatusReadiness != "ready":
		return finish("unverified", 1)
	case s.ProvisionState != "" && s.ProvisionState != "ready":
		return finish("unverified", 1)
	case r.Status == "unknown" || r.Status == "unknown_error":
		return finish("unverified", 1)
	case r.Status == "terminated":
		return finish("terminated", 1)
	case r.Status == "no_signal":
		return finish("no_signal", 1)
	case r.Status == "exited" || s.Activity.State == "exited":
		return finish("exited", 1)
	}
	at := s.Activity.LastActivityAt
	if at.IsZero() || at.Before(s.CreatedAt) || (!prior.lastAt.IsZero() && at.Before(prior.lastAt)) {
		return finish("unverified", 1)
	}
	prior.lastAt = at
	waits, pending := safePendingWaits(s)
	if pending || r.Status == "needs_input" || s.Activity.State == "waiting_input" || s.Activity.State == "blocked" {
		r.WorkerWaits = waits
		// If there is no verified durable reason, report unknown rather than
		// inventing a question, approval or correlation id.
		if len(waits) == 0 {
			return finish("needs_input_unknown", 3)
		}
		for _, w := range waits {
			if w.Unblocker == "owner" {
				return finish("needs_input", 3)
			}
		}
		if r.Status == "needs_input" || s.Activity.State == "blocked" || s.Activity.State == "waiting_input" {
			return finish("needs_input_unknown", 3)
		}
		return finish("waiting", 3)
	}
	switch s.Activity.State {
	case "active":
		prior.activeAt = at
	case "idle":
		if s.TurnFailure != nil || strings.TrimSpace(s.LastTurnError) != "" {
			return finish("turn_failed", 1)
		}
		// A derived working status contradicts raw idle activity. Neither
		// observation can establish settlement while they disagree.
		if r.Status == "working" {
			return finish("unverified", 1)
		}
		if !prior.activeAt.IsZero() && at.After(prior.activeAt) {
			return finish("activity_settled", 0)
		}
	default:
		return finish("unverified", 1)
	}
	return r, false, 0
}

func newSessionWaitCommand(c *commandContext) *cobra.Command {
	var timeout, interval time.Duration
	var asJSON bool
	var project string
	cmd := &cobra.Command{
		Use:   "wait <id>...",
		Short: "Wait for observed session activity or an actionable blocker",
		Long:  "Observe the first session that settles an observed active interval, needs input, or fails. Initial idle does not prove a task finished. This is read-only and does not send, answer, resume, or report completion. Use task wait or send --wait for correlated result receipts. Exit 0 is activity settled only; 3 is a blocker; 4 is timeout; 1 is unverified or failed.",
		Args:  usageArgs(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if timeout <= 0 || interval <= 0 {
				return usageError{fmt.Errorf("--timeout and --interval must be positive")}
			}
			ids := make([]string, 0, len(args))
			seen := map[string]bool{}
			for _, raw := range args {
				id, err := normalizeSessionID(raw)
				if err != nil {
					return err
				}
				if !validTerminalSession(id) {
					return usageError{errors.New("valid session id required")}
				}
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
			started := c.deps.Now()
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			emit := func(r sessionWaitResult, code int) error {
				r.WaitedSeconds = int(c.deps.Now().Sub(started).Seconds())
				if asJSON {
					if err := writeJSON(cmd.OutOrStdout(), r); err != nil {
						return err
					}
				} else {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s (task completion not confirmed)\n", r.SessionID, r.State); err != nil {
						return err
					}
					for _, w := range r.WorkerWaits {
						if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s (%s)\n", w.Reason, w.Description, w.ID); err != nil {
							return err
						}
					}
				}
				if code != 0 {
					return taskCommandError{code: code, msg: fmt.Sprintf("session wait: %s", r.State)}
				}
				return nil
			}
			return waitSessionActivity(ctx, ids, interval, func(ctx context.Context, id string) (sessionDTO, error) {
				return c.fetchScopedSession(ctx, id, project)
			}, emit)
		},
	}
	f := cmd.Flags()
	f.DurationVar(&timeout, "timeout", 10*time.Minute, "Stop waiting after this duration")
	f.DurationVar(&interval, "interval", 2*time.Second, "Interval between session status reads")
	f.BoolVar(&asJSON, "json", false, "Output as JSON")
	addSessionProjectFlag(f, &project, "Project id to scope the lookup")
	return cmd
}

// No new scheduler: only a bounded caller-owned observation loop using the
// existing read endpoint. Cancellation is checked between requests and sleeps.
func waitSessionActivity(ctx context.Context, ids []string, interval time.Duration, read func(context.Context, string) (sessionDTO, error), emit func(sessionWaitResult, int) error) error {
	observations := make(map[string]*sessionWaitObservation, len(ids))
	for _, id := range ids {
		observations[id] = &sessionWaitObservation{}
	}
	finishContext := func() error {
		if ctx.Err() == context.DeadlineExceeded {
			return emit(sessionWaitResult{SessionID: strings.Join(ids, ", "), State: "timeout"}, 4)
		}
		return ctx.Err()
	}
	for {
		for _, id := range ids {
			if ctx.Err() != nil {
				return finishContext()
			}
			s, err := read(ctx, id)
			if ctx.Err() != nil {
				return finishContext()
			}
			if err != nil {
				// A lost status read is not proof of completion; stop rather
				// than waiting against a potentially replaced daemon.
				return errors.New("session status unavailable; completion not confirmed")
			}
			if r, settled, code := observeSessionWait(id, s, observations[id]); settled {
				return emit(r, code)
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return finishContext()
		case <-timer.C:
		}
	}
}
