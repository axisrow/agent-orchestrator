package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/sshcatalog"
)

type catalogCall func(context.Context, string, string, any, any) error

// newRemoteCatalogCommand only speaks the existing local daemon catalog API.
// It never opens a tunnel, invokes SSH itself, or reads another config file.
func newRemoteCatalogCommand(call catalogCall) *cobra.Command {
	root := &cobra.Command{Use: "catalog", Short: "Manage the shared verified local SSH host catalog"}
	list := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "List registered SSH hosts", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var out struct {
			Hosts []sshcatalog.Entry `json:"hosts"`
		}
		if err := call(cmd.Context(), http.MethodGet, sshcatalog.RoutePrefix+"/hosts", nil, &out); err != nil {
			return err
		}
		if out.Hosts == nil {
			return errors.New("catalog returned no host list")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	var input struct {
		sshcatalog.Target
		Label *string `json:"label,omitempty"`
	}
	var label string
	register := &cobra.Command{Use: "register", Short: "Verify and register an already trusted SSH host", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("label") {
			input.Label = &label
		} else {
			input.Label = nil
		}
		var out struct {
			Host sshcatalog.Entry `json:"host"`
		}
		if err := call(cmd.Context(), http.MethodPost, sshcatalog.RoutePrefix+"/register", input, &out); err != nil {
			return err
		}
		if !sshcatalog.ValidHostID(out.Host.HostID) || out.Host.Target != input.Target {
			return errors.New("catalog returned unexpected host identity")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	register.Flags().StringVar(&input.Host, "host", "127.0.0.1", "Trusted SSH address")
	register.Flags().IntVar(&input.Port, "port", 22, "SSH port")
	register.Flags().StringVar(&input.User, "user", "", "SSH user")
	register.Flags().StringVar(&input.Profile, "profile", "", "Fixed SSH profile: pilot or windows-pilot (nonlocal hosts)")
	register.Flags().StringVar(&label, "label", "", "Optional display label")
	_ = register.MarkFlagRequired("user")
	refresh := &cobra.Command{Use: "refresh <host-id-or-label>", Short: "Verify the selected pinned host", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var out struct {
			Host sshcatalog.Entry `json:"host"`
		}
		if err := call(cmd.Context(), http.MethodPost, sshcatalog.RoutePrefix+"/refresh", map[string]string{"selector": args[0]}, &out); err != nil {
			return err
		}
		if !sshcatalog.ValidHostID(out.Host.HostID) || (sshcatalog.ValidHostID(args[0]) && out.Host.HostID != args[0]) {
			return errors.New("catalog returned no verified host")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	remove := &cobra.Command{Use: "remove <host-id>", Short: "Explicitly unregister a local catalog record without contacting the host", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var out struct {
			Removed bool `json:"removed"`
		}
		if err := call(cmd.Context(), http.MethodPost, sshcatalog.RoutePrefix+"/remove", map[string]string{"hostId": args[0]}, &out); err != nil {
			return err
		}
		if !out.Removed {
			return errors.New("catalog did not confirm removal")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	snapshot := &cobra.Command{Use: "snapshot <host-id-or-label>", Short: "Read the selected pinned host's projects and active sessions", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var out sshcatalog.Snapshot
		if err := call(cmd.Context(), http.MethodPost, sshcatalog.RoutePrefix+"/snapshot", map[string]string{"selector": args[0]}, &out); err != nil {
			return err
		}
		if !sshcatalog.ValidHostID(out.HostID) || out.APIVersion != 1 || out.Projects == nil || out.Sessions == nil || (sshcatalog.ValidHostID(args[0]) && out.HostID != args[0]) {
			return errors.New("catalog returned no verified snapshot")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	root.AddCommand(list, register, refresh, snapshot, remove)
	return root
}
