package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
)

const remoteEndpointAgent = "claude-code"

var errRemoteEndpoint = errors.New("host endpoint settings unavailable")

type endpointReply struct {
	HostID    string                  `json:"hostId"`
	AgentID   string                  `json:"agentId"`
	Endpoint  *harnessendpoint.Status `json:"endpoint,omitempty"`
	Models    []string                `json:"models"`
	Code      string                  `json:"code,omitempty"`
	RequestID string                  `json:"requestId,omitempty"`
}

// This fixed command needs its own forced-command permission. Neither
// snapshot access nor a manual terminal grants account administration.
func newRemoteEndpointCommand(c *commandContext) *cobra.Command {
	return &cobra.Command{Use: "endpoint", Short: "Manage one explicitly enabled harness through a pinned SSH connection", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Getenv("AO_SSH_ENDPOINT_AGENT") != remoteEndpointAgent {
				return errRemoteEndpoint
			}
			deps := c.deps
			client := *c.deps.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			deps.HTTPClient = &client
			local := &commandContext{deps: deps}
			return relayEndpoint(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), local.doJSONPathWithHeaders)
		}}
}

func relayEndpoint(ctx context.Context, in io.Reader, out io.Writer, call localRead) error {
	reader := bufio.NewReaderSize(in, 64<<10)
	read := func(v any) bool {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return false
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		return dec.Decode(v) == nil && dec.Decode(new(any)) == io.EOF
	}
	var target struct{ ExpectHost, AgentID, Action string }
	if !read(&target) || target.ExpectHost == "" || target.AgentID != remoteEndpointAgent {
		return errRemoteEndpoint
	}
	method, path := http.MethodGet, "/api/v1/agents/"+remoteEndpointAgent+"/endpoint"
	switch target.Action {
	case "get":
	case "save":
		method = http.MethodPut
	case "models":
		method = http.MethodPost
	case "clear":
		method = http.MethodDelete
	default:
		return errRemoteEndpoint
	}
	headers := map[string]string{"X-AO-Expected-Host-ID": target.ExpectHost}
	var id localIdentity
	if err := call(ctx, http.MethodGet, "/api/v1/identity", nil, &id, nil); err != nil || id.APIVersion != 1 || id.HostID != target.ExpectHost {
		return errRemoteEndpoint
	}
	encoder := json.NewEncoder(out)
	reply := func(method, path string, body any) error {
		var result endpointReply
		if err := call(ctx, method, path, body, &result, headers); err != nil {
			var api apiResponseError
			if !errors.As(err, &api) {
				return errRemoteEndpoint
			}
			result = endpointReply{HostID: id.HostID, AgentID: target.AgentID, Code: api.ErrorBody.Code, RequestID: api.ErrorBody.RequestID}
		}
		if result.HostID != id.HostID || result.AgentID != target.AgentID {
			return errRemoteEndpoint
		}
		return encoder.Encode(result)
	}
	if method == http.MethodGet {
		return reply(method, path, nil)
	}
	// Check the installed harness as well as the daemon before Desktop sends
	// a credential. A disabled or old command must not receive the second line.
	var current endpointReply
	if err := call(ctx, http.MethodGet, path, nil, &current, headers); err != nil || current.HostID != id.HostID || current.AgentID != target.AgentID || current.Endpoint == nil {
		return errRemoteEndpoint
	}
	if err := encoder.Encode(struct {
		HostID  string `json:"hostId"`
		AgentID string `json:"agentId"`
		Ready   bool   `json:"ready"`
	}{id.HostID, target.AgentID, true}); err != nil {
		return err
	}
	var input harnessendpoint.Input
	if !read(&input) {
		return errRemoteEndpoint
	}
	if method == http.MethodDelete {
		return reply(method, path, nil)
	}
	if method == http.MethodPost {
		path += "/models"
	}
	return reply(method, path, input)
}
