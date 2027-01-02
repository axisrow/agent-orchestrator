package cli

import (
	"encoding/json"
	"errors"

	"github.com/spf13/cobra"
)

func newBatchCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "batch",
		Short: "Submit and inspect durable batch plans (queued, not a launch receipt)",
	}
	batchCtx := *ctx
	batchCtx.deps.HTTPClient = batchNoRedirectClient(ctx.deps.HTTPClient)
	client := batchClient{post: batchCtx.postJSON, get: batchCtx.getJSON}
	submit := &cobra.Command{
		Use:   "submit",
		Short: "Submit one existing daemon batch plan as JSON on stdin",
		Long: "Submit the existing /batches API JSON plan on stdin. Each item must supply a stable spawnClientRequestId. " +
			"The daemon owns admission and launch; the reply returns durable queued/item IDs immediately. " +
			"On an uncertain result, retry the identical plan with the same IDs. Name, model and effort are not supported by this API.",
		Example: "  ao batch submit < plan.json",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			plan, err := readBatchPlan(cmd.InOrStdin())
			if err != nil {
				return usageError{err}
			}
			report, err := client.submit(cmd.Context(), plan)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	var all bool
	status := &cobra.Command{
		Use:   "status <batch-id>",
		Short: "Show durable batch counts and exceptions (linked sessions are not proof of live progress)",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !batchPathID(args[0]) {
				return usageError{errors.New("invalid batch ID")}
			}
			report, err := client.status(cmd.Context(), args[0], all)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	status.Flags().BoolVar(&all, "all", false, "Include every durable item ID, not only exceptions")
	cmd.AddCommand(submit, status)
	return cmd
}
