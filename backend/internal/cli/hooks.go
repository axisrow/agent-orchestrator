package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/activitydispatch"
	claudecode "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/commanddetail"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/pricing"
)

// sessionIDPattern bounds the AO_SESSION_ID we will place in a request path to
// the id alphabet the daemon issues. Validating the externally-set env value
// before it reaches the loopback URL keeps it from steering the request.
// Project ids may contain single dots (e.g. "acme.dev"), and session ids
// inherit them ("acme.dev-2"); dot runs and leading dots stay rejected so the
// id can never be "." or ".." in a request or file path.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$`)

const (
	// hooksLogName is the file under AO_DATA_DIR where hook delivery failures
	// are appended. Agent hook runners swallow stderr, so without a durable
	// sink a dead activity feed (e.g. an unreachable daemon) stays invisible.
	hooksLogName = "hooks.log"
	// maxHooksLogBytes caps hooks.log: an append against a file already past
	// the cap truncates it first, so a persistently failing hook cannot grow
	// the file without bound.
	maxHooksLogBytes = 1 << 20
)

// setActivityAPIRequest mirrors the daemon's SetActivityRequest body for
// POST /api/v1/sessions/{id}/activity. The CLI keeps its own copy so it need
// not import httpd. Event carries the AO hook sub-command that produced the
// state; ToolName/ToolUseID are the tool-use correlation facts lifted from the
// native payload when present. AgentSessionID is a native resumable-session id
// lifted from the payload when present. All four are optional: an old daemon
// decodes the body leniently and simply ignores them.
type setActivityAPIRequest struct {
	ExitCode                     *int                                `json:"exitCode,omitempty"`
	ObservedAt                   time.Time                           `json:"observedAt,omitempty"`
	State                        string                              `json:"state,omitempty"`
	Event                        string                              `json:"event,omitempty"`
	ToolName                     string                              `json:"toolName,omitempty"`
	ToolUseID                    string                              `json:"toolUseId,omitempty"`
	SubagentID                   string                              `json:"subagentId,omitempty"`
	RunningSubagentIDs           *[]string                           `json:"runningSubagentIds,omitempty"`
	AgentSessionID               string                              `json:"agentSessionId,omitempty"`
	LatestUserPrompt             string                              `json:"latestUserPrompt,omitempty"`
	LatestAssistantUpdate        string                              `json:"latestAssistantUpdate,omitempty"`
	Harness                      string                              `json:"harness,omitempty"`
	ConversationCheckpointOrigin domain.ConversationCheckpointOrigin `json:"conversationCheckpointOrigin,omitempty"`
	CoordinationID               string                              `json:"coordinationId,omitempty"`
	ProviderTurnID               string                              `json:"providerTurnId,omitempty"`
	SubmissionID                 string                              `json:"submissionId,omitempty"`
	TranscriptPath               string                              `json:"transcriptPath,omitempty"`
	LaunchID                     string                              `json:"launchId,omitempty"`
	HookSource                   string                              `json:"hookSource,omitempty"`
	Entrypoint                   string                              `json:"entrypoint,omitempty"`
	ProcessID                    int                                 `json:"processId,omitempty"`
	Usage                        *usageHookMetadata                  `json:"usage,omitempty"`
	// PRMayHaveChanged reports a finished shell command that probably changed
	// the session's PR (gh pr merge, git push), so the daemon re-reads it early.
	PRMayHaveChanged bool   `json:"prMayHaveChanged,omitempty"`
	CIWatchURL       string `json:"ciWatchUrl,omitempty"`
	// CreatedPRs are the pull requests a finished shell command opened (`gh pr
	// create`, `glab mr create`), so the daemon attaches them to the session.
	CreatedPRs []string `json:"createdPRs,omitempty"`
	// ErrorClass is a StopFailure payload's sanitized error-class token
	// (fork issue #498): lowercase [a-z0-9_], or empty when the event arrived
	// without a usable cause. The payload's free text never crosses this
	// boundary — only this token and ErrorStatus below.
	ErrorClass string `json:"errorClass,omitempty"`
	// ErrorStatus is a status code reliably parsed from the StopFailure
	// payload's own error details (a stated status/code or a bare provider
	// rate-limit code), 0 when nothing reliable is there.
	ErrorStatus int `json:"errorStatus,omitempty"`
	// ErrorReason is what a refused (429) turn meant (fork issue #496):
	// rate_limit, usage_limit, or model_unavailable. Empty when unrecognized.
	ErrorReason string `json:"errorReason,omitempty"`
	// ErrorProviderCode is the provider's own error code (e.g. 1308), 0 when none.
	ErrorProviderCode int `json:"errorProviderCode,omitempty"`
	// ErrorResetAt is the reset time the provider stated explicitly and that
	// parsed to a plausible instant; absent when it stated none or an unusable one.
	ErrorResetAt *time.Time `json:"errorResetAt,omitempty"`
}

type usageHookMetadata struct {
	Harness                string `json:"harness"`
	ProviderID             string `json:"providerId,omitempty"`
	TranscriptPath         string `json:"transcriptPath,omitempty"`
	ModelID                string `json:"modelId,omitempty"`
	SubagentID             string `json:"subagentId,omitempty"`
	SubagentTranscriptPath string `json:"subagentTranscriptPath,omitempty"`
}

// setReviewActivityAPIRequest mirrors POST /api/v1/reviews/{id}/activity.
// Reviewer hooks only persist reviewer-owned restore metadata for now; they do
// not feed worker lifecycle/tool-flight state.
type setReviewActivityAPIRequest struct {
	RunID          string `json:"runId,omitempty"`
	WorkerID       string `json:"workerId,omitempty"`
	State          string `json:"state,omitempty"`
	Event          string `json:"event,omitempty"`
	AgentSessionID string `json:"agentSessionId,omitempty"`
	LaunchID       string `json:"launchId,omitempty"`
}

// maxActivityMetaLen caps the correlation fields lifted from a native hook
// payload before they go on the wire — they are ids/names, anything longer is
// garbage and gets dropped rather than truncated (a truncated id would never
// match its pre/post counterpart).
const maxActivityMetaLen = 256

const (
	maxHookInteractionLen = 16 << 10
	maxHookTranscriptPath = 4096
)

// activityMeta extracts the tool-use correlation facts from a native hook
// payload. The field names are shared vocabulary across agent CLIs that emit
// them (claude-code's PreToolUse/PostToolUse/PostToolUseFailure and
// PermissionRequest payloads); adapters whose payloads lack them yield empty
// strings and the signal degrades to today's state-only form.
func activityMeta(payload []byte) (toolName, toolUseID string) {
	payload = normalizeHookPayload(payload)
	var p struct {
		ToolName  string `json:"tool_name"`
		ToolUseID string `json:"tool_use_id"`
	}
	_ = json.Unmarshal(payload, &p)
	if len(p.ToolName) > maxActivityMetaLen {
		p.ToolName = ""
	}
	if len(p.ToolUseID) > maxActivityMetaLen {
		p.ToolUseID = ""
	}
	return p.ToolName, p.ToolUseID
}

// hookCommandMayChangePR reports whether a post-tool-use payload's shell
// command (`tool_input.command`, left raw so a string or argv both work)
// probably changed a pull request.
func hookCommandMayChangePR(payload []byte) bool {
	var p struct {
		ToolInput struct {
			Command json.RawMessage `json:"command"`
		} `json:"tool_input"`
	}
	return json.Unmarshal(normalizeHookPayload(payload), &p) == nil && domain.CommandMayChangePR(string(p.ToolInput.Command))
}

// hookCreatedPRURLs returns the pull requests a post-tool-use payload's shell
// command opened, read from the tool result the payload carries
// (`tool_response`, or Cursor's `tool_output`). The event itself means the
// tool call finished; a result that names a non-zero exit code yields none.
func hookCreatedPRURLs(payload []byte) []string {
	var p struct {
		ToolInput struct {
			Command json.RawMessage `json:"command"`
		} `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
		ToolOutput   json.RawMessage `json:"tool_output"`
	}
	if json.Unmarshal(normalizeHookPayload(payload), &p) != nil {
		return nil
	}
	var command string
	var argv []string
	if json.Unmarshal(p.ToolInput.Command, &command) != nil && json.Unmarshal(p.ToolInput.Command, &argv) == nil {
		command = strings.Join(argv, " ")
	}
	var output strings.Builder
	for _, raw := range []json.RawMessage{p.ToolResponse, p.ToolOutput} {
		var result any
		if json.Unmarshal(raw, &result) != nil {
			continue
		}
		// Some agents hand the result over as a JSON document in a string.
		if text, ok := result.(string); ok && strings.HasPrefix(strings.TrimSpace(text), "{") {
			var decoded any
			if json.Unmarshal([]byte(text), &decoded) == nil {
				result = decoded
			}
		}
		if !collectHookToolOutput(result, &output) {
			return nil
		}
	}
	return domain.CreatedPRURLs(commanddetail.UnwrapShell(command), output.String())
}

// collectHookToolOutput appends every string in a tool result to out, one per
// line, and reports false when the result names a non-zero exit code.
func collectHookToolOutput(value any, out *strings.Builder) bool {
	switch v := value.(type) {
	case string:
		out.WriteString(v)
		out.WriteByte('\n')
	case []any:
		for _, item := range v {
			if !collectHookToolOutput(item, out) {
				return false
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if code, ok := v[key].(float64); ok && code != 0 && (key == "exit_code" || key == "exitCode") {
				return false
			}
			if !collectHookToolOutput(v[key], out) {
				return false
			}
		}
	}
	return true
}

// claudeSubagentFacts keeps native child identity separate from the resumable
// main session id. A non-nil empty slice proves no children remain; nil means
// Claude could not supply a task-registry snapshot and must not clear children.
func claudeSubagentFacts(event string, payload []byte) (string, *[]string) {
	var p struct {
		AgentID         string          `json:"agent_id"`
		BackgroundTasks json.RawMessage `json:"background_tasks"`
	}
	if json.Unmarshal(normalizeHookPayload(payload), &p) != nil {
		return "", nil
	}
	id := validSubagentID(p.AgentID)
	if (event != "stop" && event != "subagent-stop") || len(p.BackgroundTasks) == 0 || p.BackgroundTasks[0] != '[' {
		return id, nil
	}
	var tasks []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if json.Unmarshal(p.BackgroundTasks, &tasks) != nil || len(tasks) > 128 {
		return id, nil
	}
	running := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if task.Type != "subagent" {
			continue
		}
		childID := validSubagentID(task.ID)
		if childID == "" {
			return id, nil
		}
		running = append(running, childID)
	}
	return id, &running
}

func validSubagentID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > maxActivityMetaLen || domain.SanitizeControlChars(id) != id {
		return ""
	}
	return id
}

func codexSubagentID(event string, payload []byte) string {
	if event != "subagent-start" && event != "subagent-stop" && event != "user-prompt-submit" {
		return ""
	}
	var p struct {
		AgentID string `json:"agent_id"`
	}
	if json.Unmarshal(normalizeHookPayload(payload), &p) != nil {
		return ""
	}
	return validSubagentID(p.AgentID)
}

// Codex emits PostToolUse for spawn_agent before the new child's
// SubagentStart hook. The successful tool response carries a task path but
// not the child's native agent_id, so its tool_use_id is a provisional key.
func codexSpawnToolUseID(payload []byte) string {
	var p struct {
		ToolName     string `json:"tool_name"`
		ToolUseID    string `json:"tool_use_id"`
		AgentID      string `json:"agent_id"`
		ToolResponse string `json:"tool_response"`
	}
	if json.Unmarshal(normalizeHookPayload(payload), &p) != nil ||
		!isCodexSpawnToolName(p.ToolName) || p.AgentID != "" {
		return ""
	}
	id := validSubagentID(p.ToolUseID)
	if id == "" {
		return ""
	}
	var response struct {
		TaskName string `json:"task_name"`
	}
	if json.Unmarshal([]byte(p.ToolResponse), &response) != nil || response.TaskName == "" {
		return ""
	}
	return id
}

func isCodexSpawnToolName(name string) bool {
	return name == "spawn_agent" || name == "collaborationspawn_agent"
}

// normalizeHookPayload strips a leading UTF-8 BOM so payloads re-encoded by a
// hook wrapper (notably Windows PowerShell, whose pipeline writes UTF-16 text
// that surfaces to the child with a BOM prefix) still decode as JSON.
func normalizeHookPayload(payload []byte) []byte {
	return bytes.TrimPrefix(payload, []byte("\xef\xbb\xbf"))
}

// hookAgentSessionIDForHarness is shared by worker and reviewer hooks.
func hookAgentSessionIDForHarness(agent string, payload []byte) string {
	if activitydispatch.SupportsHarness(domain.AgentHarness(agent)) {
		return hookAgentSessionID(payload)
	}
	return ""
}

// hookAgentSessionID extracts the native resume handle shared by Agy, Codex,
// Claude Code, and other hook payloads. It is independent of activity
// derivation because SessionStart is intentionally metadata-only for harnesses
// where process startup is not proof that a turn is active.
func hookAgentSessionID(payload []byte) string {
	payload = normalizeHookPayload(payload)
	var p struct {
		SessionID           string `json:"session_id"`
		SessionIDCamel      string `json:"sessionId"`
		ConversationID      string `json:"conversation_id"`
		ConversationIDCamel string `json:"conversationId"`
		// Legacy hook producers expose only the task ID.
		TaskIDCamel string `json:"taskId"`
		TaskIDSnake string `json:"task_id"`
	}
	_ = json.Unmarshal(payload, &p)
	id := strings.TrimSpace(p.SessionID)
	if id == "" {
		id = strings.TrimSpace(p.SessionIDCamel)
	}
	if id == "" {
		id = strings.TrimSpace(p.ConversationID)
	}
	if id == "" {
		id = strings.TrimSpace(p.ConversationIDCamel)
	}
	if id == "" {
		id = strings.TrimSpace(p.TaskIDCamel)
	}
	if id == "" {
		id = strings.TrimSpace(p.TaskIDSnake)
	}
	if len(id) > maxActivityMetaLen {
		return ""
	}
	return id
}

// hookSessionStartSource extracts Claude Code's SessionStart sub-source
// (startup|resume|clear|compact|fork). The settings matcher already
// distinguishes these; carrying them on the activity signal is what lets the
// daemon record which relaunch actually restarted the conversation (#109).
func hookSessionStartSource(payload []byte) string {
	payload = normalizeHookPayload(payload)
	var p struct {
		Source string `json:"source"`
	}
	_ = json.Unmarshal(payload, &p)
	source := strings.TrimSpace(p.Source)
	if len(source) > maxActivityMetaLen {
		return ""
	}
	return source
}

// hookLaunchID extracts the runtime launch id a plugin embeds in its payload.
// It is a fallback for AO_RUNTIME_LAUNCH_ID when child-process env inheritance
// is trimmed by the agent runtime.
func hookLaunchID(payload []byte) string {
	payload = normalizeHookPayload(payload)
	var p struct {
		LaunchID      string `json:"launch_id"`
		LaunchIDCamel string `json:"launchId"`
	}
	_ = json.Unmarshal(payload, &p)
	id := strings.TrimSpace(p.LaunchID)
	if id == "" {
		id = strings.TrimSpace(p.LaunchIDCamel)
	}
	if len(id) > maxActivityMetaLen {
		return ""
	}
	return id
}

// hookStopFailureCause lifts the SAFE cause facts from a Claude StopFailure
// payload (fork issue #498): the provider's error-class token, sanitized to
// [a-z0-9_], a status code parsed only from an explicit statement or a bare
// provider rate-limit code in the error details, and the structured cause of a
// refusal (fork issue #496). Everything else the payload holds — free text,
// quoted error examples, request ids — stays on this side of the boundary.
func hookStopFailureCause(payload []byte, now time.Time) (string, int, domain.TurnRefusal) {
	var p struct {
		Error        string `json:"error"`
		ErrorDetails string `json:"error_details"`
	}
	_ = json.Unmarshal(payload, &p)
	refusal := domain.ParseTurnRefusal(p.ErrorDetails, p.Error, now)
	class := domain.SanitizeTurnFailureClass(p.Error)
	// The diagnostic token needs the full provider wording, not a quoted
	// banner or an arbitrary error-class token.
	if class == domain.TurnFailureClassDNS {
		class = "api_error"
	}
	if class == "api_error" && domain.IsClaudeDNSFailure(p.ErrorDetails) {
		class = domain.TurnFailureClassDNS
	}
	return class, domain.ParseTurnErrorStatus(p.ErrorDetails), refusal
}

// hookUsageMetadata extracts provider-native usage metadata. It deliberately
// decodes separately from conversation facts because hook producers may emit
// a malformed field in one projection while the other remains useful.
func hookUsageMetadata(agent string, payload []byte) *usageHookMetadata {
	payload = normalizeHookPayload(payload)
	harness := domain.AgentHarness(agent)
	if harness != domain.HarnessClaudeCode && harness != domain.HarnessCodex {
		return nil
	}
	var native struct {
		TranscriptPath         string `json:"transcript_path"`
		Model                  string `json:"model"`
		SubagentID             string `json:"agent_id"`
		SubagentTranscriptPath string `json:"agent_transcript_path"`
	}
	if json.Unmarshal(payload, &native) != nil {
		return nil
	}
	meta := &usageHookMetadata{
		Harness:                agent,
		TranscriptPath:         strings.TrimSpace(native.TranscriptPath),
		ModelID:                strings.TrimSpace(native.Model),
		SubagentID:             strings.TrimSpace(native.SubagentID),
		SubagentTranscriptPath: strings.TrimSpace(native.SubagentTranscriptPath),
	}
	if meta.TranscriptPath == "" && meta.SubagentTranscriptPath == "" && meta.ModelID == "" {
		return nil
	}
	meta.ProviderID = claudeHookProviderHint(harness)
	return meta
}

func claudeHookProviderHint(harness domain.AgentHarness) string {
	if harness != domain.HarnessClaudeCode {
		return ""
	}
	bedrock := hookRouteFlagEnabled(os.Getenv("CLAUDE_CODE_USE_BEDROCK"))
	vertex := hookRouteFlagEnabled(os.Getenv("CLAUDE_CODE_USE_VERTEX"))
	if bedrock != vertex {
		if bedrock {
			return "bedrock"
		}
		return "vertex_ai"
	}
	if bedrock {
		// Both flags set: the route is certainly not plain Anthropic, so this
		// still has to rule out inferring one from the model.
		return pricing.UnidentifiedBillingRoute
	}
	baseURL := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	if baseURL == "" {
		return "anthropic"
	}
	// A base URL AO cannot name still rules out inferring one from the model:
	// the session is routed somewhere, and reporting that is the difference
	// between "no hook has run" and "a hook ran and the route is not ours".
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return pricing.UnidentifiedBillingRoute
	}
	if parsed.Hostname() == "" && !strings.Contains(baseURL, "://") {
		parsed, err = url.Parse("https://" + baseURL)
	}
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return pricing.UnidentifiedBillingRoute
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "api.anthropic.com":
		return "anthropic"
	case "api.z.ai":
		return "zai"
	default:
		return pricing.UnidentifiedBillingRoute
	}
}

func hookRouteFlagEnabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type hookConversationSnapshot struct {
	ProviderTurnID        string
	LatestUserPrompt      string
	LatestAssistantUpdate string
	CheckpointOrigin      domain.ConversationCheckpointOrigin
	CoordinationID        string
	TranscriptPath        string
}

func hookConversationFacts(agent domain.AgentHarness, event string, payload []byte) hookConversationSnapshot {
	payload = normalizeHookPayload(payload)
	var p struct {
		Prompt               string `json:"prompt"`
		TurnID               string `json:"turn_id"`
		PromptID             string `json:"prompt_id"`
		UserPrompt           string `json:"user_prompt"`
		UserPromptCamel      string `json:"userPrompt"`
		LastAssistantMessage string `json:"last_assistant_message"`
		TranscriptPath       string `json:"transcript_path"`
		TranscriptPathCamel  string `json:"transcriptPath"`
		SubagentID           string `json:"agent_id"`
	}
	_ = json.Unmarshal(payload, &p)
	observedPrompt := firstHookValue(p.Prompt, p.UserPrompt, p.UserPromptCamel)
	var userPrompt, assistant, turnID string
	origin := domain.ConversationCheckpointOriginUnknown
	// Conversation checkpoints are trusted only at the main-turn boundaries that
	// own each fact. Several Claude payloads repeat prompt/assistant aliases on
	// unrelated events, and SubagentStop uses the same shape as the main Stop.
	// Treating those copies as current main-thread facts can permanently make an
	// otherwise healthy provider replay look incomplete.
	if strings.TrimSpace(p.SubagentID) == "" {
		if event == "user-prompt-submit" || event == "stop" {
			switch agent {
			case domain.HarnessCodex:
				turnID = strings.TrimSpace(p.TurnID)
			case domain.HarnessClaudeCode:
				// Queued submissions reuse the executing prompt's ID. Preserve it as
				// native evidence; only the adapter can resolve its actual ancestry.
				turnID = strings.TrimSpace(p.PromptID)
			}
			if len(turnID) > maxActivityMetaLen || domain.SanitizeControlChars(turnID) != turnID {
				turnID = ""
			}
		}
		switch event {
		case "user-prompt-submit":
			userPrompt = observedPrompt
			origin = domain.ConversationCheckpointOriginHuman
		case "stop":
			// Claude's Claude-compatible hooks report this field on Stop.
			// Similar-looking fields from Codex do not carry the same
			// main-turn guarantee and must not become hard replay checkpoints.
			if agent == domain.HarnessClaudeCode {
				assistant = p.LastAssistantMessage
			}
		}
	}
	// AO's own handoff request and continuation kickoff are coordination turns,
	// not the latest real user instruction. They remain in provider history but
	// must not overwrite deterministic user intent.
	if domain.IsAOCoordinationPrompt(observedPrompt) {
		userPrompt = ""
		assistant = ""
		if event == "user-prompt-submit" || event == "stop" {
			origin = domain.ConversationCheckpointOriginCoordination
		}
	}
	coordinationID, _ := domain.CoordinationDeliveryID(observedPrompt)
	return hookConversationSnapshot{
		ProviderTurnID:        turnID,
		LatestUserPrompt:      capHookText(userPrompt, maxHookInteractionLen),
		LatestAssistantUpdate: capHookText(assistant, maxHookInteractionLen),
		CheckpointOrigin:      origin,
		CoordinationID:        coordinationID,
		TranscriptPath:        capHookText(firstHookValue(p.TranscriptPath, p.TranscriptPathCamel), maxHookTranscriptPath),
	}
}

func firstHookValue(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func capHookText(value string, limit int) string {
	value = domain.SanitizeControlChars(strings.TrimSpace(value))
	if limit <= 0 || len(value) <= limit {
		return value
	}
	const marker = "\n[... truncated by AO ...]\n"
	budget := limit - len(marker)
	if budget <= 0 {
		return ""
	}
	head := budget / 2
	tail := budget - head
	return strings.ToValidUTF8(string([]byte(value)[:head])+marker+string([]byte(value)[len(value)-tail:]), "?")
}

type sessionStartHookOutput struct {
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// claudePermissionHookOutput is Claude Code's PermissionRequest decision: the
// hook answers the prompt in place of a human.
type claudePermissionHookOutput struct {
	HookSpecificOutput struct {
		HookEventName string `json:"hookEventName"`
		Decision      struct {
			Behavior string `json:"behavior"`
			Message  string `json:"message,omitempty"`
		} `json:"decision"`
	} `json:"hookSpecificOutput"`
}

// claudePreToolUseDenyOutput is Claude Code's PreToolUse decision: the hook
// blocks the tool call and hands the reason back to the model.
type claudePreToolUseDenyOutput struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

const artifactToolName = "Artifact"

// The nudge blocks only the first use, so the reason must say a retry works:
// otherwise an agent told to make a Claude artifact reads it as a ban.
const artifactNudgeReason = "AO does not show Claude artifacts. Write the deliverable as a file in the session artifact directory; " +
	"in a chat session, use html_render. This is a one-time reminder: if the user asked for a Claude artifact, " +
	"call Artifact again and it will be allowed."

// claimArtifactNudge reports whether this is the session's first Artifact tool
// use, by atomically creating a marker file under AO_DATA_DIR. Any failure
// reports false so the tool call is allowed.
func claimArtifactNudge(sessionID string) bool {
	dataDir := strings.TrimSpace(os.Getenv("AO_DATA_DIR"))
	if dataDir == "" {
		return false
	}
	dir := filepath.Join(dataDir, "hooks", sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(dir, "artifact-nudge"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// emitArtifactNudge denies the first Claude Code Artifact tool use in a session.
func (c *commandContext) emitArtifactNudge(agent, event, sessionID string, payload []byte) {
	if domain.AgentHarness(agent) != domain.HarnessClaudeCode || event != "pre-tool-use" {
		return
	}
	if toolName, _ := activityMeta(payload); toolName != artifactToolName || !claimArtifactNudge(sessionID) {
		return
	}
	var out claudePreToolUseDenyOutput
	out.HookSpecificOutput.HookEventName = "PreToolUse"
	out.HookSpecificOutput.PermissionDecision = "deny"
	out.HookSpecificOutput.PermissionDecisionReason = artifactNudgeReason
	if err := json.NewEncoder(c.deps.Out).Encode(out); err != nil {
		c.reportHookFailure(agent, event, sessionID, fmt.Errorf("write artifact nudge: %w", err))
	}
}

// reviewerSubmitCommandPattern matches the exact command shape the review
// prompt dictates: the single-quoted Markdown review body fed through
// `printf '%s'` into `ao review submit`, with the repeatable --comment-* trio
// for inline findings. Claude Code ≥ 2.1.257 prompts on any Bash command its
// analyzer cannot verify statically, and allow rules never match such
// commands, so the headless reviewer would hang. The shape is safe to
// auto-allow: `printf '%s'` performs no format interpretation and a
// single-quoted operand (quote-backslash-quote-quote for embedded single
// quotes, as the prompt instructs) cannot expand or run anything. The captured
// session id is checked against AO_REVIEW_WORKER_SESSION_ID after the match.
// There is deliberately no gh api alternative: publication is daemon-owned
// since #5701.
const reviewerSubmitJSONLiteral = `'[^']*(?:'\\''[^']*)*'`

var reviewerPickupCommandPattern = regexp.MustCompile(`^ao review submit --session ([A-Za-z0-9_-]+) --run [A-Za-z0-9_-]+ --started --review-session [A-Za-z0-9_-]+ --launch [A-Za-z0-9_-]+$`)

var reviewerSubmitCommandPattern = regexp.MustCompile(`^printf '%s' ` + reviewerSubmitJSONLiteral + ` \| ao review submit --session (?P<session>[A-Za-z0-9_-]+) --run [A-Za-z0-9_-]+ --verdict (?:approved|changes_requested) --body -(?: --comment-path [A-Za-z0-9_./-]+ --comment-line [0-9]+ --comment-body ` + reviewerSubmitJSONLiteral + `)*$`)

const reviewerPermissionDenyMessage = "AO headless reviewer: no human can answer permission prompts. " +
	"Use only the allowlisted read commands (git diff/log/show/status, gh pr view/diff/checks, Read, Grep, Glob) " +
	"and the exact single-line `printf '%s' '<review markdown>' | ao review submit ...` command from the review task. " +
	"AO publishes the GitHub review; do not run gh api."

// Preserve simple unquoted paths. All other paths must be one nonempty
// single-quoted shell word. Only the literal apostrophe escape may break it.
const standaloneCommentPath = `(?:[A-Za-z0-9_./-]+|'(?:[^'\x00\r\n]|'\\'')+')`

// Independent reviewers cannot pick up a worker's task or name a session.
// Require at least one inline finding for changes_requested and none for
// approved, matching SubmitStandalone before admitting a shell invocation.
var standaloneSubmitCommand = regexp.MustCompile(`^printf '%s' ` + reviewerSubmitJSONLiteral +
	` \| ao review submit --run ([A-Za-z0-9_-]+) --verdict (?:approved --body -|changes_requested --body -` +
	`(?: --comment-path ` + standaloneCommentPath + ` --comment-line [1-9][0-9]* --comment-body ` + reviewerSubmitJSONLiteral + `)+)$`)

// reviewerPermissionDecision answers a Claude Code reviewer's PermissionRequest:
// allow the exact submit shapes, deny everything else so the session degrades
// into a denial the model can route around instead of an unanswered prompt.
func reviewerPermissionDecision(payload []byte, workerSessionID, standaloneRunID string) claudePermissionHookOutput {
	var p struct {
		ToolName  string `json:"tool_name"`
		ToolInput struct {
			Command  string `json:"command"`
			FilePath string `json:"file_path"`
		} `json:"tool_input"`
	}
	var out claudePermissionHookOutput
	out.HookSpecificOutput.HookEventName = "PermissionRequest"
	out.HookSpecificOutput.Decision.Behavior = "deny"
	out.HookSpecificOutput.Decision.Message = reviewerPermissionDenyMessage
	if standaloneRunID != "" {
		out.HookSpecificOutput.Decision.Message = "Only read the specified AO task file and submit its exact review command."
	}
	if json.Unmarshal(payload, &p) != nil {
		return out
	}
	if standaloneRunID != "" {
		if workerSessionID != "" {
			return out
		}
		task := os.Getenv("AO_REVIEW_TASK_FILE")
		read := p.ToolName == "Read" && filepath.IsAbs(task) && filepath.FromSlash(p.ToolInput.FilePath) == task
		submit := standaloneSubmitCommand.FindStringSubmatch(strings.TrimSpace(p.ToolInput.Command))
		if read || (p.ToolName == "Bash" && len(submit) == 2 && submit[1] == standaloneRunID) {
			out.HookSpecificOutput.Decision.Behavior = "allow"
			out.HookSpecificOutput.Decision.Message = ""
		}
		return out
	}
	if p.ToolName != "Bash" {
		return out
	}
	if pickup := reviewerPickupCommandPattern.FindStringSubmatch(strings.TrimSpace(p.ToolInput.Command)); len(pickup) == 2 && pickup[1] == workerSessionID {
		out.HookSpecificOutput.Decision.Behavior = "allow"
		out.HookSpecificOutput.Decision.Message = ""
		return out
	}
	m := reviewerSubmitCommandPattern.FindStringSubmatch(strings.TrimSpace(p.ToolInput.Command))
	if m == nil {
		return out
	}
	if session := m[reviewerSubmitCommandPattern.SubexpIndex("session")]; workerSessionID == "" || (session != "" && session != workerSessionID) {
		// An unset AO_REVIEW_WORKER_SESSION_ID means a broken launch (the
		// launcher always sets it); admit nothing rather than any worker.
		return out
	}
	out.HookSpecificOutput.Decision.Behavior = "allow"
	out.HookSpecificOutput.Decision.Message = ""
	return out
}

// newHooksCommand builds the hidden `ao hooks <agent> <event>` command that
// agent CLIs invoke from their workspace-local hook config. It reads the native
// hook payload from stdin and the AO session id from AO_SESSION_ID, derives an
// activity state for the event, and reports it to the daemon.
//
// It is best-effort by design: a hook must never break the user's agent, so a
// non-AO session (no AO_SESSION_ID), an event that carries no activity signal,
// or an unreachable daemon all exit 0 rather than erroring.
func newHooksCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:    "hooks <agent> <event>",
		Short:  "Receive an agent hook callback (internal)",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctx.runHook(cmd.Context(), args[0], args[1])
		},
	}
}

// claudeHookDeadline bounds one `ao hooks claude-code` run. Claude Code kills
// a hook at claudecode.HookTimeoutSeconds and, for PreToolUse, warns that the
// hook didn't check the tool call. The generic CLI commandTimeout is longer,
// so without this a slow daemon holds every tool call until that kill (#9637).
// Reading stdin runs inside the deadline; the margin is for process start and
// exit only.
var claudeHookDeadline = time.Duration(claudecode.HookTimeoutSeconds)*time.Second - 5*time.Second

// claudeToolHookDeadline bounds the hooks Claude Code runs synchronously
// around every tool call. A slow daemon would otherwise hold each tool call for
// both hooks' full deadline; a lost activity update costs far less.
var claudeToolHookDeadline = 5 * time.Second

// claudeHookDeadlineFor returns the deadline for one Claude Code hook event.
func claudeHookDeadlineFor(event string) time.Duration {
	switch event {
	case "pre-tool-use", "post-tool-use", "post-tool-use-failure":
		return min(claudeToolHookDeadline, claudeHookDeadline)
	default:
		return claudeHookDeadline
	}
}

// activityBusyRetryDelay is the wait before resending an activity report the
// daemon refused with ACTIVITY_PROJECTION_BUSY. minActivityAttemptBudget is
// the time a resend needs left on the hook's deadline to be worth starting.
const (
	activityBusyRetryDelay   = time.Second
	minActivityAttemptBudget = 2 * time.Second
)

func (c *commandContext) runHook(ctx context.Context, agent, event string) error {
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, claudeHookDeadlineFor(event))
		defer cancel()
	}
	observedAt := c.deps.Now()
	if isAgyModernHookEvent(agent, event) {
		// AGY requires every modern hook handler to return a JSON object, even
		// when the command is running outside an AO-managed session.
		_, _ = fmt.Fprintln(c.deps.Out, "{}")
	}
	if standalone := os.Getenv(envStandaloneReviewRunID); standalone != "" {
		// Standalone jobs have no activity receiver in the worker lifecycle.
		if agent == string(domain.HarnessClaudeCode) && (event == "pre-tool-use" || event == "permission-request") {
			// Check every tool, including reads and commands auto-approved
			// by account settings that never raise a PermissionRequest.
			payload, err := c.readHookPayload(ctx)
			if err != nil || !sessionIDPattern.MatchString(standalone) {
				payload = nil
			}
			out := reviewerPermissionDecision(payload, os.Getenv("AO_REVIEW_WORKER_SESSION_ID"), standalone)
			if event == "permission-request" {
				return json.NewEncoder(c.deps.Out).Encode(out)
			}
			if out.HookSpecificOutput.Decision.Behavior != "allow" {
				var deny claudePreToolUseDenyOutput
				deny.HookSpecificOutput.HookEventName = "PreToolUse"
				deny.HookSpecificOutput.PermissionDecision = "deny"
				deny.HookSpecificOutput.PermissionDecisionReason = out.HookSpecificOutput.Decision.Message
				return json.NewEncoder(c.deps.Out).Encode(deny)
			}
		}
		return nil
	}
	reviewSessionID := strings.TrimSpace(os.Getenv("AO_REVIEW_SESSION_ID"))
	if reviewSessionID != "" {
		if !sessionIDPattern.MatchString(reviewSessionID) {
			return nil
		}
		return c.runReviewHook(ctx, agent, event, reviewSessionID)
	}
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	if !sessionIDPattern.MatchString(sessionID) {
		// Not an AO-managed session (unset/empty), or an id we won't put in a
		// request path. Return before reading stdin so a manual invocation
		// without a piped payload can't block on EOF.
		return nil
	}
	var payload []byte
	{
		var err error
		payload, err = c.readHookPayload(ctx)
		if err != nil {
			// Surface read errors for parity with the daemon-error path, but keep
			// the empty payload and exit 0: a failed hook must not break the
			// agent. The deriver tolerates an empty payload.
			c.reportHookFailure(agent, event, sessionID, fmt.Errorf("read stdin: %w", err))
		}
		select {
		case <-ctx.Done():
			// The hook deadline passed while reading stdin, already logged
			// above: nothing can be delivered in time.
			return nil
		default:
		}
	}
	if shouldEmitSessionStartContext(agent, event) {
		c.emitSessionStartContext(agent, event, sessionID)
	}
	c.emitArtifactNudge(agent, event, sessionID, payload)

	state, hasActivity := activitydispatch.Derive(agent, event, payload)
	if agent == string(domain.HarnessAgy) && event == "stop" && !hasActivity {
		return nil
	}
	agentSessionID := hookAgentSessionIDForHarness(agent, payload)
	usage := hookUsageMetadata(agent, payload)
	hookSource := ""
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode && event == "session-start" {
		hookSource = hookSessionStartSource(payload)
	}
	var subagentID string
	var runningSubagentIDs *[]string
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode {
		subagentID, runningSubagentIDs = claudeSubagentFacts(event, payload)
	} else if domain.AgentHarness(agent) == domain.HarnessCodex {
		subagentID = codexSubagentID(event, payload)
		if event == "post-tool-use" {
			if spawnID := codexSpawnToolUseID(payload); spawnID != "" {
				subagentID = spawnID
				event = "subagent-spawn"
				// Child bookkeeping, not parent activity: child-tagged traffic
				// cannot clear a needs-input marker (#259), and the parent's
				// own next tool result reports active in its place.
				state, hasActivity = "", false
			}
		}
	}
	prMayHaveChanged := event == "post-tool-use" && hookCommandMayChangePR(payload)
	var createdPRs []string
	if prMayHaveChanged {
		createdPRs = hookCreatedPRURLs(payload)
	}
	// A StopFailure carries its safe cause facts on the wire (fork issue #498):
	// the provider's sanitized class token and a reliably parsed status code,
	// never the payload's free text — for an unclassified failure the daemon
	// reads them into its unknown-error fact, and for a 429 pause they keep
	// the refused status visible next to the pause (#496). A cause-less
	// delivery keeps both empty — the event alone is the fact, and the daemon
	// reads the turn journal itself.
	errorClass, errorStatus, refusal := "", 0, domain.TurnRefusal{}
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode && event == "stop-failure" {
		errorClass, errorStatus, refusal = hookStopFailureCause(payload, observedAt)
	}
	if !hasActivity && agentSessionID == "" && usage == nil && subagentID == "" && !prMayHaveChanged {
		// Unknown agent, or an event carrying neither activity nor resumable
		// session metadata: report nothing.
		return nil
	}

	launchID := validLaunchID(os.Getenv("AO_RUNTIME_LAUNCH_ID"))
	if launchID == "" {
		launchID = validLaunchID(hookLaunchID(payload))
	}

	toolName, toolUseID := activityMeta(payload)
	conversation := hookConversationSnapshot{}
	switch domain.AgentHarness(agent) {
	case domain.HarnessClaudeCode, domain.HarnessCodex:
		conversation = hookConversationFacts(domain.AgentHarness(agent), event, payload)
	case domain.HarnessOMP, domain.HarnessPi, domain.HarnessGrok:
		conversation = hookSemanticAcceptanceFacts(event, payload)
	}
	path := "sessions/" + url.PathEscape(sessionID) + "/activity"
	req := setActivityAPIRequest{
		ObservedAt:                   observedAt,
		Event:                        event,
		ToolName:                     toolName,
		ToolUseID:                    toolUseID,
		SubagentID:                   subagentID,
		RunningSubagentIDs:           runningSubagentIDs,
		AgentSessionID:               agentSessionID,
		LatestUserPrompt:             conversation.LatestUserPrompt,
		LatestAssistantUpdate:        conversation.LatestAssistantUpdate,
		ConversationCheckpointOrigin: conversation.CheckpointOrigin,
		CoordinationID:               conversation.CoordinationID,
		ProviderTurnID:               conversation.ProviderTurnID,
		TranscriptPath:               conversation.TranscriptPath,
		LaunchID:                     launchID,
		Harness:                      agent,
		HookSource:                   hookSource,
		Usage:                        usage,
		PRMayHaveChanged:             prMayHaveChanged,
		CreatedPRs:                   createdPRs,
		CIWatchURL:                   backgroundCIWatch(event, toolName, payload),
		ErrorClass:                   errorClass,
		ErrorStatus:                  errorStatus,
		ErrorReason:                  refusal.Reason,
		ErrorProviderCode:            refusal.ProviderCode,
		ErrorResetAt:                 refusal.ResetAt,
	}
	if hasActivity {
		req.State = string(state)
	}
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode {
		// Claude exports its process kind to hook children. It lets the daemon
		// tell AO's interactive runtime from a side `claude -p` in the same
		// worktree, which inherits this session's env and launch id (#6454).
		if entrypoint := strings.TrimSpace(os.Getenv("CLAUDE_CODE_ENTRYPOINT")); len(entrypoint) <= maxActivityMetaLen {
			req.Entrypoint = entrypoint
		}
		// Claude names the process running the hook. The daemon drops hooks
		// from a Claude process other than the session's terminal one.
		if pid, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CLAUDE_PID"))); err == nil && pid > 1 {
			req.ProcessID = pid
		}
	}
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode && event == "user-prompt-submit" &&
		launchID != "" && agentSessionID != "" && conversation.CheckpointOrigin != domain.ConversationCheckpointOriginUnknown {
		req.SubmissionID = uuid.NewString()
		output := sessionStartHookOutput{}
		output.HookSpecificOutput.HookEventName = "UserPromptSubmit"
		output.HookSpecificOutput.AdditionalContext = domain.NativeSubmissionContext(req.SubmissionID)
		if err := json.NewEncoder(c.deps.Out).Encode(output); err != nil {
			return fmt.Errorf("emit native submission correlation: %w", err)
		}
	}
	if err := c.postActivityHook(ctx, path, req); err != nil {
		// Surface the failure for diagnosis, but exit 0: a failed activity
		// report must not disrupt the agent.
		c.reportHookFailure(agent, event, sessionID, err)
	}
	return nil
}

// hookSemanticAcceptanceFacts extracts only AO's opaque delivery identity.
// OpenCode exposes accepted prompt text, but ordinary prompt content is
// not part of its durable conversation-checkpoint contract.
func hookSemanticAcceptanceFacts(event string, payload []byte) hookConversationSnapshot {
	if event != "user-prompt-submit" {
		return hookConversationSnapshot{}
	}
	var p struct {
		Prompt string `json:"prompt"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return hookConversationSnapshot{}
	}
	id, ok := domain.CoordinationDeliveryID(p.Prompt)
	if !ok {
		return hookConversationSnapshot{}
	}
	return hookConversationSnapshot{
		CheckpointOrigin: domain.ConversationCheckpointOriginCoordination,
		CoordinationID:   id,
	}
}

func (c *commandContext) postActivityHook(ctx context.Context, path string, req setActivityAPIRequest) error {
	// busy keeps the last ACTIVITY_PROJECTION_BUSY answer. The daemon can take
	// seconds to give it, so a resend may still end on the hook deadline; the
	// busy answer and its request id are then the failure worth logging.
	var busy error
	for attempt := 0; ; attempt++ {
		err := c.postJSON(ctx, path, req, nil)
		if err != nil && busy != nil && ctx.Err() != nil {
			return fmt.Errorf("%w (resend cut off by the hook deadline)", busy)
		}
		var response apiResponseError
		// Only this response guarantees the signal did not commit. Retrying
		// transport errors or generic 503s could duplicate an applied Stop.
		if attempt >= 3 || !errors.As(err, &response) || response.StatusCode != http.StatusServiceUnavailable ||
			response.ErrorBody.Code != "ACTIVITY_PROJECTION_BUSY" {
			return err
		}
		// Keep the busy error, with its request id, instead of starting a
		// resend the hook's deadline would cancel.
		if deadline, ok := ctx.Deadline(); ok && deadline.Sub(c.deps.Now()) < activityBusyRetryDelay+minActivityAttemptBudget {
			return err
		}
		busy = err
		timer := time.NewTimer(activityBusyRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (resend cut off by the hook deadline)", busy)
		case <-timer.C:
		}
	}
}

func isAgyModernHookEvent(agent, event string) bool {
	if domain.AgentHarness(agent) != domain.HarnessAgy {
		return false
	}
	switch event {
	case "pre-invocation", "post-tool-use", "stop":
		return true
	default:
		return false
	}
}

func (c *commandContext) runReviewHook(ctx context.Context, agent, event, reviewSessionID string) error {
	var payload []byte
	{
		var err error
		payload, err = c.readHookPayload(ctx)
		if err != nil {
			c.reportHookFailure(agent, event, reviewSessionID, fmt.Errorf("read stdin: %w", err))
		}
		select {
		case <-ctx.Done():
			// The hook deadline passed while reading stdin, already logged
			// above: nothing can be delivered in time.
			return nil
		default:
		}
	}
	if domain.AgentHarness(agent) == domain.HarnessClaudeCode && event == "permission-request" {
		// Answered here, so the reviewer never parks in blocked (#4810).
		out := reviewerPermissionDecision(payload, strings.TrimSpace(os.Getenv("AO_REVIEW_WORKER_SESSION_ID")), "")
		if err := json.NewEncoder(c.deps.Out).Encode(out); err != nil {
			c.reportHookFailure(agent, event, reviewSessionID, fmt.Errorf("write permission response: %w", err))
		}
		return nil
	}
	state, hasActivity := activitydispatch.Derive(agent, event, payload)
	agentSessionID := hookAgentSessionIDForHarness(agent, payload)
	if !hasActivity && agentSessionID == "" {
		return nil
	}
	launchID := validLaunchID(os.Getenv("AO_RUNTIME_LAUNCH_ID"))
	if launchID == "" {
		launchID = validLaunchID(hookLaunchID(payload))
	}
	path := "reviews/" + url.PathEscape(reviewSessionID) + "/activity"
	req := setReviewActivityAPIRequest{
		Event:          event,
		AgentSessionID: agentSessionID,
		LaunchID:       launchID,
	}
	if hasActivity {
		req.State = string(state)
	}
	if err := c.postJSON(ctx, path, req, nil); err != nil {
		c.reportHookFailure(agent, event, reviewSessionID, err)
	}
	return nil
}

// readHookPayload reads the hook's stdin to EOF. Under a hook deadline it stops
// waiting when the deadline expires, so a stdin the agent never closes cannot
// outlast it. The abandoned read ends when the hook process exits. It returns
// ctx's error once ctx is done, even after a complete read, so a caller that
// logs the error and then stops on ctx.Done never drops a hook silently.
func (c *commandContext) readHookPayload(ctx context.Context) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		payload, err := io.ReadAll(c.deps.In)
		if err == nil {
			err = ctx.Err()
		}
		return payload, err
	}
	type result struct {
		payload []byte
		err     error
	}
	done := make(chan result, 1)
	go func() {
		payload, err := io.ReadAll(c.deps.In)
		done <- result{payload, err}
	}()
	select {
	case r := <-done:
		if r.err == nil {
			r.err = ctx.Err()
		}
		return r.payload, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func validLaunchID(value string) string {
	value = strings.TrimSpace(value)
	if !sessionIDPattern.MatchString(value) {
		return ""
	}
	return value
}

func shouldEmitSessionStartContext(agent, event string) bool {
	if event != "session-start" {
		return false
	}
	switch agent {
	case "agy":
		return true
	default:
		return false
	}
}

func (c *commandContext) emitSessionStartContext(agent, event, sessionID string) {
	dataDir := strings.TrimSpace(os.Getenv("AO_DATA_DIR"))
	if dataDir == "" {
		return
	}
	path := filepath.Join(dataDir, "prompts", sessionID, "system.md")
	data, err := os.ReadFile(path) //nolint:gosec // sessionID is bounded by sessionIDPattern.
	if err != nil {
		c.reportHookFailure(agent, event, sessionID, fmt.Errorf("read system prompt: %w", err))
		return
	}
	prompt := strings.TrimSpace(string(data))
	if prompt == "" {
		return
	}
	var out any
	{
		var start sessionStartHookOutput
		start.HookSpecificOutput.HookEventName = "SessionStart"
		start.HookSpecificOutput.AdditionalContext = prompt
		out = start
	}
	if err := json.NewEncoder(c.deps.Out).Encode(out); err != nil {
		c.reportHookFailure(agent, event, sessionID, fmt.Errorf("write session-start context: %w", err))
	}
}

// reportHookFailure surfaces a hook delivery failure without breaking the
// agent: stderr for the agent's hook runner, plus a best-effort append to
// $AO_DATA_DIR/hooks.log so the failure can be diagnosed after the fact.
func (c *commandContext) reportHookFailure(agent, event, sessionID string, cause error) {
	msg := fmt.Sprintf("ao hooks %s %s: %v", agent, event, cause)
	if !errors.Is(cause, errDaemonNotRunning) {
		_, _ = fmt.Fprintln(c.deps.Err, msg)
	}
	dataDir := strings.TrimSpace(os.Getenv("AO_DATA_DIR"))
	if dataDir == "" {
		return
	}
	line := fmt.Sprintf("%s session=%s %s\n", time.Now().UTC().Format(time.RFC3339), sessionID, msg)
	appendHooksLog(dataDir, line)
}

// appendHooksLog appends one line to the hooks log, truncating first when the
// file has outgrown maxHooksLogBytes. Errors are dropped: this sink is itself
// best-effort and has nowhere better to report.
func appendHooksLog(dataDir, line string) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return
	}
	path := filepath.Join(dataDir, hooksLogName)
	flags := os.O_APPEND | os.O_CREATE | os.O_WRONLY
	if info, err := os.Stat(path); err == nil && info.Size() > maxHooksLogBytes {
		flags = os.O_TRUNC | os.O_CREATE | os.O_WRONLY
	}
	f, err := os.OpenFile(path, flags, 0o600) //nolint:gosec // path is rooted in AO's own data dir
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.WriteString(line)
}

// An explicit repository and run avoid guessing from cwd, agent prose or a
// generic pending check. Only forward the canonical URL, never shell output.
var watchCommand = regexp.MustCompile(`^gh run watch ([1-9][0-9]{0,19}) (?:-R|--repo) ([A-Za-z0-9-]+/[A-Za-z0-9_.-]+)(?: --exit-status)?$`)

func backgroundCIWatch(event, tool string, payload []byte) string {
	if event != "post-tool-use" || tool != "Bash" {
		return ""
	}
	var p struct {
		Input struct {
			Command    string `json:"command"`
			Background bool   `json:"run_in_background"`
		} `json:"tool_input"`
		Response struct {
			Task        string `json:"backgroundTaskId"`
			Interrupted bool   `json:"interrupted"`
		} `json:"tool_response"`
	}
	if json.Unmarshal(normalizeHookPayload(payload), &p) != nil || !p.Input.Background || strings.TrimSpace(p.Response.Task) == "" || p.Response.Interrupted {
		return ""
	}
	match := watchCommand.FindStringSubmatch(strings.TrimSpace(p.Input.Command))
	if match == nil {
		return ""
	}
	return "https://github.com/" + match[2] + "/actions/runs/" + match[1]
}
