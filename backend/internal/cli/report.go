package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionartifacts"
)

type reportOptions struct {
	waiting, blocked                    bool
	waitFor, condition, requestID       string
	note, noteFile                      string
	noteSet                             bool
	artifacts, prsCreated, prsReviewed  []string
	checkpoint, needsInput, stuck, done bool
}

type reportAPIOutput struct {
	Kind      string `json:"kind"`
	Reference string `json:"reference"`
}

type reportAPIRequest struct {
	WaitFor       string `json:"waitFor,omitempty"`
	WaitCondition string `json:"waitCondition,omitempty"`
	RequestID     string `json:"requestId,omitempty"`

	SessionID string            `json:"sessionId"`
	State     string            `json:"state,omitempty"`
	Note      string            `json:"note,omitempty"`
	Message   string            `json:"message,omitempty"`
	Outputs   []reportAPIOutput `json:"outputs,omitempty"`
}

type reportAPIResponse struct {
	ID string `json:"id"`
}

func newReportCommand(ctx *commandContext) *cobra.Command {
	var o reportOptions
	cmd := &cobra.Command{Use: "report <free-form text>", Short: "Report worker progress to the orchestrator", Args: cobra.ArbitraryArgs, RunE: func(cmd *cobra.Command, args []string) error {
		note, err := resolveFlagText(cmd, o.note, o.noteFile, "note", "note-file")
		if err != nil {
			return err
		}
		o.note = note
		o.noteSet = cmd.Flags().Changed("note") || cmd.Flags().Changed("note-file")
		return ctx.report(cmd.Context(), args, o)
	}}
	f := cmd.Flags()
	f.StringVar(&o.note, "note", "", "Structured state note")
	f.StringVar(&o.noteFile, "note-file", "", "Structured state note: read it from this file, or - for stdin (so shell metacharacters never pass through a command line)")
	f.StringArrayVar(&o.artifacts, "artifact", nil, "Attach an opaque artifact reference (repeatable)")
	f.StringArrayVar(&o.prsCreated, "pr-created", nil, "Attach a created GitHub PR or GitLab MR (repeatable)")
	f.StringArrayVar(&o.prsReviewed, "pr-reviewed", nil, "Attach a reviewed GitHub PR or GitLab MR (repeatable)")
	f.BoolVar(&o.checkpoint, "checkpoint", false, "Report a checkpoint")
	f.BoolVar(&o.needsInput, "needs-input", false, "Report that input is needed")
	f.BoolVar(&o.stuck, "stuck", false, "Report that work is stuck")
	f.BoolVar(&o.blocked, "blocked", false, "Report a blocker with its reason in --note")
	f.BoolVar(&o.waiting, "waiting", false, "Report a bounded wait with --condition and --for")
	f.StringVar(&o.waitFor, "for", "", "Waiting duration (1m to 24h)")
	f.StringVar(&o.condition, "condition", "", "Waiting predicate: checks-passed=<PR URL> or merged=<PR URL>")
	f.StringVar(&o.requestID, "request-id", "", "Stable per-session retry key for this report")
	f.BoolVar(&o.done, "done", false, "Report that work is done")
	return cmd
}

func (c *commandContext) report(ctx context.Context, args []string, o reportOptions) error {
	states := []struct {
		on    bool
		state domain.ReportState
	}{
		{o.checkpoint, domain.ReportCheckpoint}, {o.needsInput, domain.ReportNeedsInput},
		{o.stuck, domain.ReportStuck}, {o.done, domain.ReportDone},
		{o.blocked, domain.ReportBlocked}, {o.waiting, domain.ReportWaiting},
	}
	selected := domain.ReportState("")
	count := 0
	for _, candidate := range states {
		if candidate.on {
			selected = candidate.state
			count++
		}
	}
	if count > 1 {
		return usageError{errors.New("usage: state flags are mutually exclusive")}
	}

	if _, err := domain.ParseReportWait(selected, o.condition, o.waitFor); err != nil {
		return usageError{errors.New("usage: only --waiting requires --condition checks-passed=<URL> or merged=<URL> and --for 1m..24h")}
	}
	if !domain.ValidReportRequestID(o.requestID) {
		return usageError{errors.New("usage: invalid --request-id")}
	}
	outputs := make([]domain.ReportOutput, 0, len(o.artifacts)+len(o.prsCreated)+len(o.prsReviewed))
	for _, reference := range o.artifacts {
		outputs = append(outputs, domain.ReportOutput{Kind: domain.ReportOutputArtifact, Reference: reference})
	}
	for _, reference := range o.prsCreated {
		outputs = append(outputs, domain.ReportOutput{Kind: domain.ReportOutputPRCreated, Reference: reference})
	}
	for _, reference := range o.prsReviewed {
		outputs = append(outputs, domain.ReportOutput{Kind: domain.ReportOutputPRReviewed, Reference: reference})
	}

	if len(args) == 1 && legacyReportStatus(args[0]) {
		return usageError{errors.New("usage: positional report status is unsupported; use a state flag and --note")}
	}
	message := strings.Join(args, " ")
	if len(args) > 0 && (selected != "" || o.noteSet || len(outputs) > 0) {
		return usageError{errors.New("usage: free-form text cannot be combined with --note, a state flag, or output options")}
	}
	if selected != "" && strings.TrimSpace(o.note) == "" {
		return usageError{errors.New("usage: --note is required for structured state reports")}
	}
	if selected == "" && o.noteSet {
		return usageError{errors.New("usage: --note requires a structured state flag")}
	}
	if strings.TrimSpace(message) == "" && selected == "" && len(outputs) == 0 {
		return usageError{errors.New("usage: free-form text, a state flag, or at least one output option is required")}
	}
	for _, output := range outputs {
		if strings.TrimSpace(output.Reference) == "" {
			return usageError{errors.New("usage: output references must be non-empty")}
		}
		if output.Kind == domain.ReportOutputPRCreated || output.Kind == domain.ReportOutputPRReviewed {
			if _, err := domain.ParseChangeRequestURL(output.Reference); err != nil {
				return usageError{errors.New("usage: --pr-created and --pr-reviewed require complete GitHub PR or GitLab MR URLs")}
			}
		}
	}

	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	if sessionID == "" {
		return usageError{errors.New("usage: AO_SESSION_ID is required")}
	}
	var apiOutputs []reportAPIOutput
	for _, output := range outputs {
		apiOutputs = append(apiOutputs, reportAPIOutput{Kind: string(output.Kind), Reference: output.Reference})
	}
	text := message
	if message == "" {
		text = o.note
	}
	// Auto-spill generates a fresh path, which cannot be retried verbatim.
	if o.requestID != "" && utf8.RuneCountInString(text) > domain.MaxReportTextCharacters {
		return usageError{errors.New("usage: attach long text with --artifact when using --request-id")}
	}
	inline, spilledPath, err := spillReportText(text, sessionID)
	if err != nil {
		return err
	}
	if spilledPath != "" {
		apiOutputs = append(apiOutputs, reportAPIOutput{Kind: string(domain.ReportOutputArtifact), Reference: spilledPath})
	}
	req := reportAPIRequest{WaitFor: o.waitFor, WaitCondition: o.condition, RequestID: o.requestID, SessionID: sessionID, State: string(selected), Outputs: apiOutputs}
	if message != "" {
		req.Message = inline
	} else {
		req.Note = inline
	}
	var response reportAPIResponse
	return c.postJSON(ctx, "reports", req, &response)
}

// spillReportText keeps reports short: text longer than MaxReportTextCharacters
// is written whole to the session artifact directory and the report carries
// leading whole lines plus a visible link to the file instead. It returns the
// inline text and, when spilled, the artifact path.
func spillReportText(text, sessionID string) (string, string, error) {
	if utf8.RuneCountInString(text) <= domain.MaxReportTextCharacters {
		return text, "", nil
	}
	cfg, err := config.Load()
	if err != nil {
		return "", "", err
	}
	dir := sessionartifacts.Dir(cfg.DataDir, domain.SessionID(sessionID))
	if dir == "" {
		return "", "", errors.New("report: cannot resolve the session artifact directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("report-%d.md", time.Now().UnixNano()))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return "", "", err
	}
	link := "[full report: " + path + "]"
	budget := domain.MaxReportTextCharacters - utf8.RuneCountInString(link) - 1
	if budget < 1 {
		return "", "", fmt.Errorf("report: artifact link does not fit the %d character limit", domain.MaxReportTextCharacters)
	}
	runes := []rune(text)
	cut := budget
	if i := lastNewline(runes[:cut]); i > 0 {
		// Keep the newline: the inline part ends with a complete line.
		cut = i + 1
	}
	return strings.TrimRight(string(runes[:cut]), " \t") + "\n" + link, path, nil
}

func lastNewline(runes []rune) int {
	for i := len(runes) - 1; i > 0; i-- {
		if runes[i] == '\n' {
			return i
		}
	}
	return -1
}

func legacyReportStatus(value string) bool {
	switch strings.ToLower(strings.ReplaceAll(value, "-", "_")) {
	case "working", "checkpoint", "needs_input", "stuck", "done", "pr_created", "pr_reviewed", "artifact":
		return true
	default:
		return false
	}
}
