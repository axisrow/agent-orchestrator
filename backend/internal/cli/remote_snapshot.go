package cli

import (
	"context"
	"errors"
	"net/http"

	"github.com/spf13/cobra"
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
type snapshotSessions struct {
	Sessions []struct {
		ID        string `json:"id"`
		ProjectID string `json:"projectId"`
	} `json:"sessions"`
}

type localSnapshot struct {
	localIdentity
	snapshotProjects
	snapshotSessions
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
	var result localSnapshot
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
			break
		}
		headers := map[string]string{"X-AO-Expected-Host-ID": expected}
		var out any = &result.snapshotProjects
		if path != "projects" {
			out = &result.snapshotSessions
		}
		if err := read(ctx, http.MethodGet, "/api/v1/"+path, nil, out, headers); err != nil {
			return nil, err
		}
	}
	if result.Projects == nil || result.Sessions == nil {
		return nil, errors.New("missing project or session list")
	}
	return &result, nil
}
