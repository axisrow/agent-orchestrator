package cli

import (
	"fmt"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/stateaudit"
)

func newQuotaCommand(c *commandContext) *cobra.Command {
	root := &cobra.Command{Use: "quota", Short: "Inspect provider refusals"}
	var jsonOutput bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List current Claude Code refusals from session facts and terminal screens (read-only)",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			src, err := c.auditSources()
			if err != nil {
				return err
			}
			rows, err := stateaudit.QuotaList(cmd.Context(), src)
			if err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"rows": rows})
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(w, "SESSION\tTERMINAL\tREASON\tHTTP\tPROVIDER"); err != nil {
				return err
			}
			for _, r := range rows {
				if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.SessionID, r.Terminal, r.Reason, quotaCode(r.HTTPStatus), quotaCode(r.ProviderCode)); err != nil {
					return err
				}
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&jsonOutput, "json", false, "Output sanitized inventory as JSON")
	root.AddCommand(list)
	return root
}

func quotaCode(n int) string {
	if n == 0 {
		return "-"
	}
	return strconv.Itoa(n)
}
