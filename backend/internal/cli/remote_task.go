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
)

var errRemoteTask = errors.New("manual task unavailable on selected host")

type remoteTaskRequest struct {
	ExpectHost string `json:"expectHost"`
	ProjectID  string `json:"projectId"`
	RequestID  string `json:"requestId"`
}

type remoteTaskReply struct {
	HostID    string `json:"hostId"`
	ProjectID string `json:"projectId"`
	SessionID string `json:"sessionId,omitempty"`
	Code      string `json:"code,omitempty"`
}

func newRemoteTaskCommand(c *commandContext) *cobra.Command {
	return &cobra.Command{Use: "task", Short: "Start a manual Claude Code task in the allowed QA project", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			local := *c
			client := *c.deps.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			local.deps.HTTPClient = &client
			return relayRemoteTask(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), local.doJSONPathWithHeaders)
		}}
}

func relayRemoteTask(ctx context.Context, in io.Reader, out io.Writer, call localRead) error {
	allowed := os.Getenv("AO_QA_CLAUDE_PROJECT")
	if allowed == "" {
		return errRemoteTask
	}
	line, err := bufio.NewReaderSize(in, 4096).ReadSlice('\n')
	var req remoteTaskRequest
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.ExpectHost == "" || req.ProjectID != allowed || !validTerminalSession(req.RequestID) || len(req.RequestID) > 100 {
		return errRemoteTask
	}
	var id localIdentity
	if err := call(ctx, http.MethodGet, "/api/v1/identity", nil, &id, nil); err != nil || id.HostID != req.ExpectHost || id.APIVersion != 1 {
		return errRemoteTask
	}
	var reply remoteTaskReply
	if err := call(ctx, http.MethodPost, "/internal/manual-claude/spawn", map[string]string{"projectId": req.ProjectID, "requestId": req.RequestID}, &reply, map[string]string{"X-AO-Expected-Host-ID": id.HostID}); err != nil {
		var api apiResponseError
		if !errors.As(err, &api) {
			return errRemoteTask
		}
		reply = remoteTaskReply{HostID: id.HostID, ProjectID: req.ProjectID, Code: api.ErrorBody.Code}
	}
	if reply.HostID != id.HostID || reply.ProjectID != req.ProjectID || (reply.Code == "" && !validTerminalSession(reply.SessionID)) {
		return errRemoteTask
	}
	return json.NewEncoder(out).Encode(reply)
}
