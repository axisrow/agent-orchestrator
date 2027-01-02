package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
)

const (
	sessionHistoryLimitMax = 100
	// A page also includes queued/running turns outside the entry cursor.
	sessionHistoryTurnLimitMax = 500
)

// sessionHistoryWire deliberately decodes only existing conversation metadata.
// The existing GET still returns its full authorized wire response and may
// reconcile a legacy authentication marker. We do not print that payload: text,
// detail, credentials and attachment fields are not part of this view, even on errors.
type sessionHistoryWire struct {
	SessionID      string `json:"sessionId"`
	ConversationID string `json:"conversationId"`
	Mode           string `json:"mode"`
	Controller     string `json:"controller"`
	LatestSequence int64  `json:"latestSequence"`
	OldestSequence int64  `json:"oldestSequence"`
	HasMoreBefore  bool   `json:"hasMoreBefore"`
	Turns          []struct {
		State string `json:"state"`
	} `json:"turns"`
	Messages []struct {
		Sequence  int64     `json:"sequence"`
		Role      string    `json:"role"`
		Streaming bool      `json:"streaming"`
		CreatedAt time.Time `json:"createdAt"`
	} `json:"messages"`
	Activities []struct {
		Sequence  int64     `json:"sequence"`
		Kind      string    `json:"activityKind"`
		Status    string    `json:"status"`
		CreatedAt time.Time `json:"createdAt"`
	} `json:"activities"`
}

type sessionHistoryEntry struct {
	Sequence     int64  `json:"sequence"`
	Kind         string `json:"kind"`
	Role         string `json:"role,omitempty"`
	ActivityKind string `json:"activityKind,omitempty"`
	Status       string `json:"status,omitempty"`
	Streaming    bool   `json:"streaming,omitempty"`
	CreatedAt    string `json:"createdAt,omitempty"`
}

type sessionHistoryMetadata struct {
	Source          string                `json:"source"`
	Controller      string                `json:"controller"`
	HasConversation bool                  `json:"hasConversation"`
	LatestSequence  int64                 `json:"latestSequence"`
	OldestSequence  int64                 `json:"oldestSequence"`
	NextBefore      int64                 `json:"nextBefore,omitempty"`
	TurnStateScope  string                `json:"turnStateScope"`
	TurnStates      map[string]int        `json:"turnStates"`
	Entries         []sessionHistoryEntry `json:"entries"`
}

func newSessionHistoryCommand(ctx *commandContext) *cobra.Command {
	var project string
	var limit int
	var before int64
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "history <id>",
		Short: "Read a bounded session history metadata page (no transcript content)",
		Args:  oneSessionIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := normalizeSessionID(args[0])
			if err != nil {
				return err
			}
			if !historyScopeID(id) || !historyScopeID(project) {
				return usageError{errors.New("an exact session id and --project are required")}
			}
			if limit < 1 || limit > sessionHistoryLimitMax || before < 0 || (cmd.Flags().Changed("before") && before == 0) {
				return usageError{errors.New("--limit must be 1 to 100 and --before must be a positive sequence")}
			}
			return ctx.printHistoryMetadata(cmd.Context(), cmd, id, project, limit, before, asJSON)
		},
	}
	addSessionProjectFlag(cmd.Flags(), &project, "Required exact project id")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum timeline entries (1 to 100)")
	cmd.Flags().Int64Var(&before, "before", 0, "Read entries strictly before this sequence")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

func historyScopeID(id string) bool {
	return id != "" && len(id) <= 256 && id != "." && id != ".." &&
		!strings.ContainsAny(id, "/\\?#") &&
		!strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

func (c *commandContext) printHistoryMetadata(ctx context.Context, cmd *cobra.Command, id, project string, limit int, before int64, asJSON bool) error {
	path := "sessions/" + url.PathEscape(id)
	session, err := c.readHistorySession(ctx, path, id, project)
	if err != nil {
		return err
	}
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if before > 0 {
		query.Set("beforeSequence", strconv.FormatInt(before, 10))
	}
	var snapshot sessionHistoryWire
	if err := c.getJSON(ctx, apiPath(path+"/conversation", query), &snapshot); err != nil {
		return errors.New("conversation metadata unavailable")
	}
	view, err := projectHistoryMetadata(snapshot, id, limit, before)
	if err != nil {
		return err
	}
	// A session id can be reused after deletion. Observe its immutable birth
	// again before disclosing anything. This is a readback fence, not an
	// atomic cross-endpoint snapshot; a concurrent mutation may still race it.
	current, err := c.readHistorySession(ctx, path, id, project)
	if err != nil {
		return err
	}
	if !current.CreatedAt.Equal(session.CreatedAt) {
		return errors.New("session identity changed during history read")
	}
	out := cmd.OutOrStdout()
	if asJSON {
		return writeJSON(out, view)
	}
	if !view.HasConversation {
		_, err := fmt.Fprintln(out, "No durable conversation recorded.")
		return err
	}
	if _, err := fmt.Fprintf(out, "Conversation metadata: %s; %d entries (oldest first), latest sequence %d\n", view.Controller, len(view.Entries), view.LatestSequence); err != nil {
		return err
	}
	if len(view.TurnStates) != 0 {
		if _, err := fmt.Fprintln(out, "Returned turn states (may include queued/running turns outside this page):"); err != nil {
			return err
		}
	}
	for _, state := range []string{"queued", "running", "completed", "recovered", "interrupted", "failed", "cancelled", "unknown"} {
		if count := view.TurnStates[state]; count > 0 {
			if _, err := fmt.Fprintf(out, "turns %s: %d\n", state, count); err != nil {
				return err
			}
		}
	}
	for _, e := range view.Entries {
		if _, err := fmt.Fprintf(out, "#%d %s %s %s %s %s streaming=%t\n", e.Sequence, e.CreatedAt, e.Kind, e.Role, e.ActivityKind, e.Status, e.Streaming); err != nil {
			return err
		}
	}
	if view.NextBefore > 0 {
		_, err := fmt.Fprintf(out, "Older entries: --before %d\n", view.NextBefore)
		return err
	}
	return nil
}

type historySessionIdentity struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Mode      string    `json:"mode"`
	CreatedAt time.Time `json:"createdAt"`
}

func (c *commandContext) readHistorySession(ctx context.Context, path, id, project string) (historySessionIdentity, error) {
	var response struct {
		Session historySessionIdentity `json:"session"`
	}
	if err := c.getJSON(ctx, path, &response); err != nil {
		return historySessionIdentity{}, errors.New("session metadata unavailable")
	}
	s := response.Session
	if s.ID != id || s.ProjectID != project || s.CreatedAt.IsZero() {
		return historySessionIdentity{}, errors.New("session identity or project does not match the requested scope")
	}
	if s.Mode != "chat" {
		return historySessionIdentity{}, errors.New("durable chat history unavailable for non-chat or unknown session mode")
	}
	return s, nil
}

// projectHistoryMetadata only emits fixed enum values, numeric sequences and
// parsed timestamps. Unknown vocabulary is not copied into logs or output.
func projectHistoryMetadata(s sessionHistoryWire, id string, limit int, before int64) (sessionHistoryMetadata, error) {
	bad := errors.New("invalid or unverified conversation metadata")
	view := sessionHistoryMetadata{
		Source: "ao_conversation_metadata", Controller: historyEnum(s.Controller, "connecting", "ready", "busy", "recovering", "hibernated", "stopped"),
		HasConversation: s.ConversationID != "", LatestSequence: s.LatestSequence, OldestSequence: s.OldestSequence,
		TurnStateScope: "returned_turns_including_active_outside_page", TurnStates: map[string]int{}, Entries: []sessionHistoryEntry{},
	}
	if s.SessionID != id || s.Mode != "chat" || s.LatestSequence < 0 || s.OldestSequence < 0 ||
		s.OldestSequence > s.LatestSequence || len(s.Messages)+len(s.Activities) > limit || len(s.Turns) > sessionHistoryTurnLimitMax {
		return sessionHistoryMetadata{}, bad
	}
	if !view.HasConversation && (s.LatestSequence != 0 || s.OldestSequence != 0 || s.HasMoreBefore || len(s.Messages)+len(s.Activities)+len(s.Turns) != 0) {
		return sessionHistoryMetadata{}, bad
	}
	for _, t := range s.Turns {
		view.TurnStates[historyEnum(t.State, "queued", "running", "completed", "recovered", "interrupted", "failed", "cancelled")]++
	}
	for _, m := range s.Messages {
		view.Entries = append(view.Entries, sessionHistoryEntry{Sequence: m.Sequence, Kind: "message",
			Role: historyEnum(m.Role, "user", "assistant"), Streaming: m.Streaming, CreatedAt: historyStamp(m.CreatedAt)})
	}
	for _, a := range s.Activities {
		view.Entries = append(view.Entries, sessionHistoryEntry{Sequence: a.Sequence, Kind: "activity",
			ActivityKind: historyEnum(a.Kind, "command", "file_change", "plan", "reasoning", "approval", "usage", "error", "system", "mcp_tool", "auto_review", "user_input"),
			Status:       historyEnum(a.Status, "running", "completed", "recovered", "failed", "cancelled", "pending", "resolved"), CreatedAt: historyStamp(a.CreatedAt)})
	}
	sort.Slice(view.Entries, func(i, j int) bool { return view.Entries[i].Sequence < view.Entries[j].Sequence })
	var previous int64
	for _, e := range view.Entries {
		if e.Sequence <= previous || e.Sequence > s.LatestSequence || (before > 0 && e.Sequence >= before) {
			return sessionHistoryMetadata{}, bad
		}
		previous = e.Sequence
	}
	if len(view.Entries) > 0 && view.Entries[0].Sequence != s.OldestSequence {
		return sessionHistoryMetadata{}, bad
	}
	if s.HasMoreBefore {
		if len(view.Entries) == 0 || s.OldestSequence < 1 || (before > 0 && s.OldestSequence >= before) {
			return sessionHistoryMetadata{}, bad
		}
		view.NextBefore = s.OldestSequence
	}
	return view, nil
}

func historyEnum(value string, allowed ...string) string {
	for _, a := range allowed {
		if value == a {
			return a
		}
	}
	return "unknown"
}

func historyStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
