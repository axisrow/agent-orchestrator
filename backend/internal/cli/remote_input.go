package cli

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/spf13/cobra"
)

// A scoped host-local grant, not an SSH-facing operation or a bearer token.
type remoteInputTarget struct {
	Session    string    `json:"session"`
	Generation string    `json:"generation"`
	GrantID    string    `json:"grantId"`
	ExpiresAt  time.Time `json:"expiresAt,omitempty"`
}

func readRemoteInput(ctx context.Context, host string, read localRead) *remoteInputTarget {
	var grant remoteInputTarget
	if host == "" || read(ctx, http.MethodGet, "/internal/ssh-input", nil, &grant, map[string]string{"X-AO-Expected-Host-ID": host}) != nil || !validTerminalSession(grant.Session) || !validTerminalSession(grant.Generation) || !validTerminalSession(grant.GrantID) || !grant.ExpiresAt.After(time.Now()) {
		return nil
	}
	return &grant
}

func newRemoteInputCommand(c *commandContext) *cobra.Command {
	root := &cobra.Command{Use: "input", Short: "Host-local, one-use input consent for an existing Linux or Windows worker"}
	for _, op := range []struct{ name, method string }{{"grant", http.MethodPost}, {"status", http.MethodGet}, {"revoke", http.MethodDelete}} {
		cmd := &cobra.Command{Use: op.name, Args: noArgs, RunE: func(cmd *cobra.Command, args []string) error {
			var identity localIdentity
			// Match the exact local daemon identity; never follow redirects.
			local := *c
			client := *c.deps.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			local.deps.HTTPClient = &client
			if err := local.doJSONPathWithHeaders(cmd.Context(), http.MethodGet, "/api/v1/identity", nil, &identity, nil); err != nil {
				return err
			}
			if identity.APIVersion != 1 || identity.HostID == "" {
				return errTerminalHost
			}
			var body any
			if op.method == http.MethodPost {
				if !validTerminalSession(args[0]) || !validTerminalSession(args[1]) {
					return errors.New("invalid session or generation")
				}
				body = map[string]string{"session": args[0], "generation": args[1]}
			}
			var out map[string]any
			if err := local.doJSONPathWithHeaders(cmd.Context(), op.method, "/internal/ssh-input", body, &out, map[string]string{"X-AO-Expected-Host-ID": identity.HostID}); err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), out)
		}}
		if op.method == http.MethodPost {
			cmd.Use = "grant SESSION GENERATION"
			cmd.Args = cobra.ExactArgs(2)
			cmd.Short = "Grant one connection for at most five minutes on this host"
		}
		root.AddCommand(cmd)
	}
	return root
}
