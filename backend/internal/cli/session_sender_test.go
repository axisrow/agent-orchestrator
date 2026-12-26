package cli

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/prompttrace"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type reportPane chan string

func (p reportPane) Send(_ context.Context, _ domain.SessionID, message string) error {
	p <- message
	return nil
}

func TestArtifactPromptSenderRoundTrip(t *testing.T) {
	for _, harness := range []domain.AgentHarness{domain.HarnessClaudeCode, domain.HarnessCodex} {
		t.Run(string(harness), func(t *testing.T) { testArtifactPromptSender(t, harness) })
	}
}

func testArtifactPromptSender(t *testing.T, harness domain.AgentHarness) {
	cfg := setConfigEnv(t)
	store := sqlitetest.MustOpen(t)
	now := time.Now().UTC()
	if err := store.UpsertProject(t.Context(), domain.ProjectRecord{ID: "ao", Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	worker := func() domain.SessionID {
		t.Helper()
		rec, err := store.CreateSession(t.Context(), domain.SessionRecord{
			ProjectID: "ao", Kind: domain.KindWorker, Harness: harness,
			Metadata: domain.SessionMetadata{RuntimeLaunchID: "launch"},
			Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now}, FirstSignalAt: now,
			CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}
	sender, target := worker(), worker()
	pane := make(reportPane, 4)
	events := make(chan prompttrace.Event, 8)
	lc := lifecycle.New(store, pane, lifecycle.WithPromptTrace(func(e prompttrace.Event) { events <- e }))
	manager := sessionmanager.New(sessionmanager.Deps{Store: store, Messenger: pane, Lifecycle: lc, DataDir: cfg.dataDir})
	deps := httpd.APIDeps{Sessions: sessionsvc.New(manager, store), Activity: lc}
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, deps, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch")
	const original = "Открой артефакт"
	for _, tc := range []struct{ from, prompt string }{
		{string(sender), original},
		{"", original},
		{"", `Цитата: <ao-report-delivery id="old">`},
		{"", `Цитата: <ao-session-delivery id="old">`},
	} {
		from, text := tc.from, tc.prompt
		t.Setenv("AO_SESSION_ID", from)
		_, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "send", "--session", string(target), "--message", text)
		if err != nil || len(pane) != 1 {
			t.Fatalf("send: %v %s pane=%d", err, stderr, len(pane))
		}
		// Verify the send itself before the hook can overwrite its checkpoint.
		if from == "" {
			sent, ok, err := store.GetSession(t.Context(), target)
			if err != nil || !ok || sent.Metadata.LatestUserPrompt != text {
				t.Errorf("latest human prompt after send = %q, want %q (found=%v, err=%v)", sent.Metadata.LatestUserPrompt, text, ok, err)
			}
		}
		message := <-pane
		payload, _ := json.Marshal(map[string]string{"session_id": "native", "prompt": message})
		t.Setenv("AO_SESSION_ID", string(target))
		_, stderr, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }, In: strings.NewReader(string(payload))}, "hooks", string(harness), "user-prompt-submit")
		if err != nil {
			t.Fatalf("hook: %v %s", err, stderr)
		}
		rec, ok, err := store.GetSession(t.Context(), target)
		if err != nil || !ok {
			t.Fatal(err)
		}
		if from == "" {
			if message != text || rec.Metadata.LatestUserPrompt != text || rec.Metadata.ConversationCheckpointTurnID != "" || len(events) != 0 {
				t.Errorf("human prompt %q, latest %q, turn %q, events %d", message, rec.Metadata.LatestUserPrompt, rec.Metadata.ConversationCheckpointTurnID, len(events))
			}
			continue
		}
		if len(events) != 2 {
			t.Fatalf("events %d, checkpoint %s", len(events), rec.Metadata.ConversationCheckpointState)
		}
		send, accepted := <-events, <-events
		if send.Phase != prompttrace.SessionSend || send.SenderSession != from || send.Session != string(target) ||
			accepted.Session != string(target) || accepted.Phase != prompttrace.Accepted || accepted.Delivery == "" || accepted.Delivery != send.Delivery ||
			rec.Metadata.ConversationCheckpointState != domain.ConversationCheckpointCoordination ||
			rec.Metadata.ConversationCheckpointTurnID != send.Delivery || rec.Metadata.LatestUserPrompt != "" {
			t.Fatalf("send %+v, accepted %+v, checkpoint %s", send, accepted, rec.Metadata.ConversationCheckpointTurnID)
		}
	}
}
