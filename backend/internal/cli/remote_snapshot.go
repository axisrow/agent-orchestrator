package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/sshcatalog"
)

// Keep the local CLI boundary narrow. Never serialize connection details,
// session prompts, repository paths or the daemon's settings.
type localIdentity struct {
	HostID     string `json:"hostId"`
	APIVersion int    `json:"apiVersion"`
}
type snapshotProjects struct {
	Projects []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"projects"`
}
type snapshotSession struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	sshcatalog.SessionState
	Manual      *manualClaudeTarget `json:"manual,omitempty"`
	Interactive *remoteInputTarget  `json:"interactive,omitempty"`
}

type snapshotSessions struct {
	Sessions []snapshotSession `json:"sessions"`
}

type localSnapshot struct {
	localIdentity
	snapshotProjects
	snapshotSessions
	OSFamily      string          `json:"osFamily,omitempty"`
	Shells        []snapshotShell `json:"shells,omitempty"`
	EndpointAgent string          `json:"endpointAgent,omitempty"`
	TaskProject   string          `json:"taskProject,omitempty"`
}

func newRemoteSnapshotCommand(c *commandContext) *cobra.Command {
	var expected string
	cmd := &cobra.Command{
		Use: "snapshot", Short: "Read this daemon's identity, projects and active sessions as JSON", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			local := *c
			client := *c.deps.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			local.deps.HTTPClient = &client
			snapshot, err := readLocalSnapshot(cmd.Context(), expected, local.doJSONPathWithHeaders)
			if err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), snapshot)
		},
	}
	cmd.Flags().StringVar(&expected, "expect-host", "", "Refuse a different AO host ID")
	return cmd
}

func readLocalSnapshot(ctx context.Context, expected string, read func(context.Context, string, string, any, any, map[string]string) error) (*localSnapshot, error) {
	result := localSnapshot{OSFamily: remoteSnapshotOSFamily(runtime.GOOS)}
	eligible := map[string]string{}
	if os.Getenv("AO_SSH_ENDPOINT_AGENT") == remoteEndpointAgent {
		result.EndpointAgent = remoteEndpointAgent
	}
	for _, path := range []string{"projects", "sessions?active=true", ""} {
		var identity localIdentity
		if err := read(ctx, http.MethodGet, "/api/v1/identity", nil, &identity, nil); err != nil {
			return nil, err
		}
		if identity.APIVersion != 1 || identity.HostID == "" || (expected != "" && identity.HostID != expected) {
			return nil, errors.New("unexpected AO host or API version")
		}
		expected = identity.HostID
		result.localIdentity = identity
		if path == "" {
			if len(eligible) != 0 {
				if grant := readRemoteInput(ctx, expected, read); grant != nil && eligible[grant.Session] == grant.Generation {
					for i := range result.Sessions {
						if result.Sessions[i].ID == grant.Session && result.Sessions[i].Manual == nil {
							result.Sessions[i].Interactive = grant
						}
					}
				}
			}
			if shell := sshShellSnapshot(ctx, expected, read); shell != nil {
				result.Shells = []snapshotShell{*shell}
			}
			break
		}
		headers := map[string]string{"X-AO-Expected-Host-ID": expected}
		var sessions struct {
			Sessions []json.RawMessage `json:"sessions"`
		}
		var out any = &result.snapshotProjects
		if path != "projects" {
			out = &sessions
		}
		if err := read(ctx, http.MethodGet, "/api/v1/"+path, nil, out, headers); err != nil {
			return nil, err
		}
		if path == "projects" {
			for _, project := range result.Projects {
				if project.ID == os.Getenv("AO_QA_CLAUDE_PROJECT") {
					result.TaskProject = project.ID
				}
			}
		}
		if sessions.Sessions != nil {
			// Only the SSH account's explicit opt-in can advertise an interactive worker.
			allowed := os.Getenv("AO_QA_CLAUDE_WORKER")
			result.Sessions = make([]snapshotSession, 0, len(sessions.Sessions))
			for _, raw := range sessions.Sessions {
				var s struct {
					ID, ProjectID, Kind, Mode, Harness, TerminalGeneration string
					ReviewOnly                                             bool
				}
				if err := json.Unmarshal(raw, &s); err != nil {
					return nil, err
				}
				item := snapshotSession{ID: s.ID, ProjectID: s.ProjectID, SessionState: sshcatalog.ProjectDaemonSessionState(raw)}
				// Old, null, malformed or unknown optional facts are still valid
				// read-only rows. They cannot establish non-terminated worker authority.
				var authority struct {
					IsTerminated bool
					Activity     sessionActivity
				}
				if item.IsTerminated == nil || *item.IsTerminated ||
					item.Activity == nil || item.Activity.State == "" || item.Activity.State == "unknown" ||
					json.Unmarshal(raw, &authority) != nil {
					result.Sessions = append(result.Sessions, item)
					continue
				}
				start := authority.Activity.State == "exited"
				workerAllowed := allowed != "" && s.ID == allowed || result.TaskProject != "" && s.ProjectID == result.TaskProject && strings.HasPrefix(s.TerminalGeneration, domain.ManualClaudeLaunchPrefix)
				if workerAllowed && s.Kind == "worker" && s.Harness == "claude-code" && s.Mode == "tui" &&
					!authority.IsTerminated && !s.ReviewOnly && s.TerminalGeneration != "" &&
					(start || strings.HasPrefix(s.TerminalGeneration, domain.ManualClaudeLaunchPrefix)) {
					item.Manual = &manualClaudeTarget{Worker: s.ID, Generation: s.TerminalGeneration, Start: start}
				}
				if item.Manual == nil && !start && s.Kind == "worker" && s.Mode == "tui" && !authority.IsTerminated && !s.ReviewOnly && validTerminalSession(s.TerminalGeneration) && !strings.HasPrefix(s.TerminalGeneration, domain.ManualClaudeLaunchPrefix) {
					eligible[s.ID] = s.TerminalGeneration
				}
				result.Sessions = append(result.Sessions, item)
			}
		}
	}
	if result.Projects == nil || result.Sessions == nil {
		return nil, errors.New("missing project or session list")
	}
	return &result, nil
}
