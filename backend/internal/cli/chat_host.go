package cli

import (
	"errors"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/envfilter"
)

func newChatHostCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "chat-host",
		Short:              "Run a persistent Chat provider host (internal)",
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			protocol := persistenthost.ProtocolRaw
			fingerprint := ""
			separator := 3
			if len(args) > 3 && (args[3] == string(persistenthost.ProtocolACP) || args[3] == string(persistenthost.ProtocolCodexPool)) {
				protocol = persistenthost.Protocol(args[3])
				if len(args) > 4 {
					fingerprint = strings.TrimSpace(args[4])
				}
				separator = 5
			}
			if len(args) < separator+2 || args[separator] != "--" || (protocol != persistenthost.ProtocolRaw && fingerprint == "") {
				return usageError{errors.New("chat-host requires <session> <data-dir> <workdir> [acp|codex-pool <fingerprint>] -- <provider> [args...]")}
			}
			return persistenthost.Run(cmd.Context(), persistenthost.Config{
				SessionID:            strings.TrimSpace(args[0]),
				DataDir:              args[1],
				Workdir:              args[2],
				Env:                  envfilter.StripGitIdentity(os.Environ()),
				Argv:                 args[separator+1:],
				Protocol:             protocol,
				OwnershipFingerprint: fingerprint,
			})
		},
	}
}
