package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type sendWaitSnapshot struct {
	SupportsRequireIdle bool   `json:"supportsRequireIdle"`
	Mode                string `json:"mode"`
	Controller          string `json:"controller"`
	Turns               []struct {
		ID           string `json:"id"`
		State        string `json:"state"`
		RolledBack   bool   `json:"rolledBack"`
		ErrorMessage string `json:"errorMessage"`
	} `json:"turns"`
	Messages []struct {
		TurnID    string `json:"turnId"`
		Role      string `json:"role"`
		Text      string `json:"text"`
		Streaming bool   `json:"streaming"`
	} `json:"messages"`
}

type sendWaitAPIRequest struct {
	Text            string `json:"text"`
	ClientMessageID string `json:"clientMessageId"`
	RequireIdle     bool   `json:"requireIdle"`
	SenderSessionID string `json:"senderSessionId,omitempty"`
}

type sendWaitResult struct {
	SessionID string `json:"sessionId"`
	TurnID    string `json:"turnId"`
	Reply     string `json:"reply"`
}

// The fork has durable turn IDs in Chat mode but has no session history endpoint
// for terminal mode. Do not send to a target when the reply cannot be tracked.
func (c *commandContext) sendAndWait(cmd *cobra.Command, opts sendOptions, timeout time.Duration, asJSON bool) error {
	session := strings.TrimSpace(opts.session)
	if session == "" || strings.TrimSpace(opts.message) == "" || timeout <= 0 {
		return usageError{errors.New("usage: --wait needs --session, --message and a positive timeout")}
	}
	if opts.steer || opts.recoverOnly || strings.TrimSpace(opts.clientMessageID) != "" {
		return usageError{errors.New("usage: --wait cannot be combined with steering or recovery flags")}
	}
	path := "sessions/" + url.PathEscape(session) + "/conversation"
	// A failed or unsupported preflight never falls back to terminal injection.
	ctx := cmd.Context()
	var before sendWaitSnapshot
	if err := c.getJSON(ctx, path+"?limit=1", &before); err != nil {
		return fmt.Errorf("cannot verify a Chat reply is available; message was not sent: %w", err)
	}
	if before.Mode != "chat" || before.Controller != "ready" || !before.SupportsRequireIdle {
		return errors.New("a ready Chat-mode session on a compatible daemon is required; message was not sent")
	}
	for _, turn := range before.Turns {
		if turn.State == "running" || turn.State == "queued" {
			return errors.New("Chat session already has work; message was not sent")
		}
	}
	message := opts.message
	sender := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	if sender != "" {
		message = "[from " + sender + "] " + message
	}
	id := uuid.NewString()
	var receipt steerOrSendAPIResponse
	if err := c.postJSON(ctx, path+"/messages", sendWaitAPIRequest{Text: message, ClientMessageID: id, RequireIdle: true, SenderSessionID: sender}, &receipt); err != nil {
		var refused apiResponseError
		if errors.As(err, &refused) && refused.ErrorBody.Code == "CHAT_SEND_BUSY" {
			return err
		}
		return fmt.Errorf("no send receipt; do not resend automatically (message ID %s): %w", id, err)
	}
	if receipt.TurnID == "" || receipt.Duplicate {
		return fmt.Errorf("no new turn in send receipt; do not resend automatically (message ID %s)", id)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("message sent in turn %s; waiting stopped, do not resend: %w", receipt.TurnID, ctx.Err())
		case <-timer.C:
		}
		var snapshot sendWaitSnapshot
		if err := c.getJSON(ctx, path+"?limit=200", &snapshot); err != nil {
			return fmt.Errorf("message sent in turn %s; could not read reply, do not resend: %w", receipt.TurnID, err)
		}
		for _, turn := range snapshot.Turns {
			if turn.ID != receipt.TurnID {
				continue
			}
			if turn.RolledBack {
				return fmt.Errorf("turn %s was rolled back", turn.ID)
			}
			switch turn.State {
			case "failed", "cancelled", "interrupted":
				return fmt.Errorf("turn %s ended as %s without a confirmed reply", turn.ID, turn.State)
			case "completed", "recovered":
				if turn.ErrorMessage != "" {
					return fmt.Errorf("turn %s reported an error without a confirmed reply", turn.ID)
				}
				var parts []string
				for _, m := range snapshot.Messages {
					if m.TurnID == turn.ID && m.Role == "assistant" && !m.Streaming && strings.TrimSpace(m.Text) != "" {
						parts = append(parts, m.Text)
					}
				}
				if len(parts) == 0 {
					return fmt.Errorf("turn %s ended without a recorded reply", turn.ID)
				}
				reply := strings.Join(parts, "\n\n")
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), sendWaitResult{SessionID: session, TurnID: turn.ID, Reply: reply})
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), reply)
				return err
			}
		}
		timer.Reset(time.Second)
	}
}
