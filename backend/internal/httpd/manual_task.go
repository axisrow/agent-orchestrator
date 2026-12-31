package httpd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var manualTaskRequestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

// This internal QA-only endpoint reuses the ordinary idempotent Spawn service.
// The SSH account and daemon must opt into the same single project; no prompts,
// arbitrary commands, credentials, or per-request privilege overrides cross it.
func manualClaudeSpawn(deps APIDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		allowed := os.Getenv("AO_QA_CLAUDE_PROJECT")
		if !localControlRequest(r) || deps.HostID == "" || r.Header.Get("X-AO-Expected-Host-ID") != deps.HostID || allowed == "" {
			envelope.WriteAPIError(w, r, http.StatusForbidden, "forbidden", "MANUAL_TASK_REFUSED", "Manual task not permitted on this host", nil)
			return
		}
		var in struct {
			ProjectID string `json:"projectId"`
			RequestID string `json:"requestId"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || in.ProjectID != allowed || !manualTaskRequestID.MatchString(in.RequestID) {
			envelope.WriteAPIError(w, r, http.StatusBadRequest, "validation", "MANUAL_TASK_REFUSED", "Invalid manual task or project", nil)
			return
		}
		fingerprint := sha256.Sum256([]byte("manual-claude-task:" + deps.HostID + ":" + in.ProjectID))
		session, _, _, err := deps.Sessions.Spawn(r.Context(), ports.SpawnConfig{
			ManualClaude: true, ProjectID: domain.ProjectID(in.ProjectID), Kind: domain.KindWorker,
			Harness: domain.HarnessClaudeCode, RequestedMode: domain.SessionModeTUI, TaskRole: domain.TaskRoleQA,
			TargetHostID: deps.HostID, ClientRequestID: "qa-manual-" + in.RequestID, ClientRequestHash: hex.EncodeToString(fingerprint[:]),
			DisplayName: "Claude Code", AgentConfig: ports.AgentConfig{Permissions: domain.PermissionModeDefault},
		})
		if err != nil {
			envelope.WriteError(w, r, err)
			return
		}
		if session.ProjectID != domain.ProjectID(in.ProjectID) || session.ID == "" || session.IsTerminated || !strings.HasPrefix(session.Metadata.RuntimeLaunchID, domain.ManualClaudeLaunchPrefix) {
			envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "MANUAL_TASK_REFUSED", "Manual task could not be verified", nil)
			return
		}
		envelope.WriteJSON(w, http.StatusCreated, map[string]string{"hostId": deps.HostID, "projectId": in.ProjectID, "sessionId": string(session.ID)})
	}
}
