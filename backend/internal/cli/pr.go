package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

type prIdentity struct {
	Number  int    `json:"number"`
	URL     string `json:"url"`
	HeadSHA string `json:"headSha"`
}

type mergePRResponse struct {
	OK       bool   `json:"ok"`
	PRNumber int    `json:"prNumber"`
	Method   string `json:"method"`
}

type resolveCommentsRequest struct {
	CommentIDs []string `json:"commentIds,omitempty"`
}

type resolveCommentsResponse struct {
	OK       bool `json:"ok"`
	Resolved int  `json:"resolved"`
}

func newPRCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pr",
		Short: "Manage pull requests",
	}
	cmd.AddCommand(newPRPassportCommand(ctx))
	cmd.AddCommand(newPRMergeCommand(ctx))
	cmd.AddCommand(newPRResolveCommentsCommand(ctx))
	return cmd
}

func newPRMergeCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:   "merge <pr-number>",
		Short: "Merge a pull request",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			prNumber, err := normalizePRNumber(args[0])
			if err != nil {
				return err
			}
			// The daemon requires the exact observed URL and head SHA on merge;
			// the thin CLI resolves them from the tracked PR first.
			var identity prIdentity
			if err := ctx.getJSON(cmd.Context(), "prs/"+url.PathEscape(prNumber), &identity); err != nil {
				return err
			}
			var res mergePRResponse
			body := struct {
				PRURL           string `json:"prUrl"`
				ExpectedHeadSHA string `json:"expectedHeadSha"`
			}{identity.URL, identity.HeadSHA}
			if err := ctx.postJSON(cmd.Context(), "prs/"+url.PathEscape(prNumber)+"/merge", body, &res); err != nil {
				return err
			}
			if method := strings.TrimSpace(res.Method); method != "" {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "merged PR #%d using %s\n", res.PRNumber, method)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "merged PR #%d\n", res.PRNumber)
			return err
		},
	}
}

func newPRResolveCommentsCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:   "resolve-comments <pr-number> [comment-id...]",
		Short: "Resolve review threads on a pull request (by comment or thread id)",
		Args:  usageArgs(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			prNumber, err := normalizePRNumber(args[0])
			if err != nil {
				return err
			}
			commentIDs := make([]string, 0, len(args)-1)
			for _, id := range args[1:] {
				id = strings.TrimSpace(id)
				if id == "" {
					return usageError{errors.New("comment id must not be blank")}
				}
				commentIDs = append(commentIDs, id)
			}
			var res resolveCommentsResponse
			if err := ctx.postJSON(
				cmd.Context(),
				"prs/"+url.PathEscape(prNumber)+"/resolve-comments",
				resolveCommentsRequest{CommentIDs: commentIDs},
				&res,
			); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "resolved %d review thread(s) on PR #%s\n", res.Resolved, prNumber)
			return err
		},
	}
}

func normalizePRNumber(raw string) (string, error) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "#")
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return "", usageError{errors.New("PR number must be a positive integer")}
	}
	return strconv.Itoa(n), nil
}

func newPRPassportCommand(ctx *commandContext) *cobra.Command {
	var compact bool
	cmd := &cobra.Command{
		Use:   "passport <pr-url>",
		Short: "Print recorded worker and review provenance as JSON (read-only)",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, owner, repo, n, err := cliParsePRURL(strings.TrimSpace(args[0]))
			if err != nil {
				return usageError{errors.New("expected a full PR or merge request URL")}
			}
			ref := cliPRURLFromParts(host, owner, repo, n)
			var report json.RawMessage
			if err := ctx.getJSON(cmd.Context(), "prs/"+strconv.Itoa(n)+"/passport?prUrl="+url.QueryEscape(ref), &report); err != nil {
				return err
			}
			if compact {
				// Limit shareable output to a head and an opaque reference to the
				// local report. Never forward provider routes, session IDs or free text.
				var p struct {
					HeadSHA      string `json:"headSha"`
					Associations []struct {
						HeadSHA string `json:"headSha"`
					} `json:"associations"`
				}
				if err := json.Unmarshal(report, &p); err != nil {
					return err
				}
				workers := 0
				for _, a := range p.Associations {
					if strings.EqualFold(a.HeadSHA, p.HeadSHA) {
						workers++
					}
				}
				return writeJSON(cmd.OutOrStdout(), struct {
					Number  int    `json:"number"`
					HeadSHA string `json:"headSha"`
					Workers int    `json:"associatedWorkers"`
					Digest  string `json:"reportSha256"`
				}{n, p.HeadSHA, workers, fmt.Sprintf("%x", sha256.Sum256(report))})
			}
			return writeJSON(cmd.OutOrStdout(), report)
		},
	}
	cmd.Flags().BoolVar(&compact, "compact", false, "Print a head-bound summary without worker identifiers")
	return cmd
}
