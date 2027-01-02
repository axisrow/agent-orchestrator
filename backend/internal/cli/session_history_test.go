package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const historySecretFixture = "DO_NOT_PRINT_SYNTHETIC_SECRET"

func TestSessionHistoryMetadataCLI(t *testing.T) {
	const sessionOK = `{"session":{"id":"worker-1","projectId":"project-1","mode":"chat","createdAt":"2027-01-02T03:00:00Z","metadata":{"secret":"DO_NOT_PRINT_SYNTHETIC_SECRET"}}}`
	const conversationOK = `{"sessionId":"worker-1","conversationId":"private-native-id","mode":"chat","controller":"busy","latestSequence":8,"oldestSequence":3,"hasMoreBefore":true,
		"turns":[{"state":"running","errorMessage":"DO_NOT_PRINT_SYNTHETIC_SECRET"},{"state":"DO_NOT_PRINT_SYNTHETIC_SECRET"}],
		"messages":[{"sequence":4,"role":"assistant","streaming":true,"text":"DO_NOT_PRINT_SYNTHETIC_SECRET","createdAt":"2027-01-02T03:04:05Z","content":[{"type":"resource","text":"DO_NOT_PRINT_SYNTHETIC_SECRET"}]}],
		"activities":[{"sequence":3,"activityKind":"approval","status":"pending","detail":{"arguments":"DO_NOT_PRINT_SYNTHETIC_SECRET"}},{"sequence":5,"activityKind":"DO_NOT_PRINT_SYNTHETIC_SECRET","status":"DO_NOT_PRINT_SYNTHETIC_SECRET"}],
		"account":{"email":"DO_NOT_PRINT_SYNTHETIC_SECRET"},"settings":{"apiKey":"DO_NOT_PRINT_SYNTHETIC_SECRET"}}`
	const emptyConversation = `{"sessionId":"worker-1","mode":"chat","controller":"stopped","latestSequence":0,"oldestSequence":0,"hasMoreBefore":false,"turns":[],"messages":[],"activities":[]}`
	for _, tc := range []struct {
		name, session, conversation string
		conversationStatus          int
		sessionAfter                string
		sessionAfterStatus          int
		args                        []string
		wantRequests                []string
		wantError                   bool
		wantEmpty                   bool
	}{
		{name: "exact scoped sorted page", session: sessionOK, conversation: conversationOK, args: []string{"-p", "project-1", "--before", "7", "--limit", "3", "--json"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?beforeSequence=7&limit=3", "GET /api/v1/sessions/worker-1"}},
		{name: "human output", session: sessionOK, conversation: conversationOK, args: []string{"-p", "project-1", "--limit", "3"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=3", "GET /api/v1/sessions/worker-1"}},
		{name: "no durable conversation", session: sessionOK, conversation: emptyConversation, args: []string{"-p", "project-1", "--json"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20", "GET /api/v1/sessions/worker-1"}, wantEmpty: true},
		{name: "missing explicit project", session: sessionOK, args: []string{"--json"}, wantError: true},
		{name: "invalid bound", session: sessionOK, args: []string{"-p", "project-1", "--limit", "101"}, wantError: true},
		{name: "invalid explicit before", session: sessionOK, args: []string{"-p", "project-1", "--before", "0"}, wantError: true},
		{name: "foreign project", session: strings.ReplaceAll(sessionOK, "project-1", "foreign"), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "wrong session", session: strings.ReplaceAll(sessionOK, "worker-1", "other"), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "TUI unsupported", session: strings.ReplaceAll(sessionOK, `"chat"`, `"tui"`), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "unknown mode", session: strings.ReplaceAll(sessionOK, `"chat"`, `"future-mode"`), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "foreign snapshot", session: sessionOK, conversation: strings.ReplaceAll(conversationOK, "worker-1", "other"), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20"}, wantError: true},
		{name: "duplicate sequence", session: sessionOK, conversation: strings.ReplaceAll(conversationOK, `"sequence":5`, `"sequence":4`), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20"}, wantError: true},
		{name: "old daemon oversized page", session: sessionOK, conversation: conversationOK, args: []string{"-p", "project-1", "--limit", "2"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=2"}, wantError: true},
		{name: "stale before", session: sessionOK, conversation: conversationOK, args: []string{"-p", "project-1", "--before", "5"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?beforeSequence=5&limit=20"}, wantError: true},
		{name: "bad older cursor", session: sessionOK, conversation: strings.ReplaceAll(conversationOK, `"oldestSequence":3`, `"oldestSequence":2`), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20"}, wantError: true},
		{name: "missing birth", session: strings.ReplaceAll(sessionOK, `"createdAt":"2027-01-02T03:00:00Z",`, ""), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "same session id replacement birth", session: sessionOK, sessionAfter: strings.ReplaceAll(sessionOK, "03:00:00Z", "03:01:00Z"), conversation: conversationOK, args: []string{"-p", "project-1", "--json"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20", "GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "scope changed after snapshot", session: sessionOK, sessionAfter: strings.ReplaceAll(sessionOK, "project-1", "foreign"), conversation: conversationOK, args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20", "GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "mode changed after snapshot", session: sessionOK, sessionAfter: strings.ReplaceAll(sessionOK, `"chat"`, `"tui"`), conversation: conversationOK, args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20", "GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "readback private error", session: sessionOK, sessionAfter: `{"message":"DO_NOT_PRINT_SYNTHETIC_SECRET"}`, sessionAfterStatus: 403, conversation: conversationOK, args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20", "GET /api/v1/sessions/worker-1"}, wantError: true},
		{name: "too many global active turns", session: sessionOK, conversation: strings.ReplaceAll(conversationOK, `{"state":"running","errorMessage":"DO_NOT_PRINT_SYNTHETIC_SECRET"},`, strings.Repeat(`{"state":"running"},`, sessionHistoryTurnLimitMax+1)), args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20"}, wantError: true},
		{name: "private error response", session: sessionOK, conversation: `{"message":"DO_NOT_PRINT_SYNTHETIC_SECRET","details":{"token":"DO_NOT_PRINT_SYNTHETIC_SECRET"}}`, conversationStatus: 403, args: []string{"-p", "project-1"}, wantRequests: []string{"GET /api/v1/sessions/worker-1", "GET /api/v1/sessions/worker-1/conversation?limit=20"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			log := &sessionRequestLog{}
			var sessionReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.append(r)
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case cliInvokedRequest:
					w.WriteHeader(http.StatusNoContent)
				case "GET /api/v1/sessions/worker-1":
					if sessionReads.Add(1) > 1 && tc.sessionAfter != "" {
						if tc.sessionAfterStatus != 0 {
							w.WriteHeader(tc.sessionAfterStatus)
						}
						_, _ = io.WriteString(w, tc.sessionAfter)
					} else {
						_, _ = io.WriteString(w, tc.session)
					}
				case "GET /api/v1/sessions/worker-1/conversation":
					if tc.conversationStatus != 0 {
						w.WriteHeader(tc.conversationStatus)
					}
					_, _ = io.WriteString(w, tc.conversation)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			args := append([]string{"session", "history", "worker-1"}, tc.args...)
			out, errOut, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
			if (err != nil) != tc.wantError {
				t.Fatalf("error=%v stderr=%s", err, errOut)
			}
			if strings.Contains(out+errOut, historySecretFixture) || (err != nil && strings.Contains(err.Error(), historySecretFixture)) || strings.Contains(out, "private-native-id") {
				t.Fatal("private payload leaked")
			}
			if got := log.all(); !reflect.DeepEqual(got, tc.wantRequests) {
				t.Fatalf("requests=%#v want=%#v", got, tc.wantRequests)
			}
			if tc.wantError {
				if out != "" {
					t.Fatalf("unverified output: %q", out)
				}
				return
			}
			if tc.name == "human output" {
				for _, want := range []string{"may include queued/running turns outside this page", "turns running: 1", "approval pending", "Older entries: --before 3"} {
					if !strings.Contains(out, want) {
						t.Fatalf("missing %q in %q", want, out)
					}
				}
				return
			}
			var got sessionHistoryMetadata
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			if tc.wantEmpty {
				if got.HasConversation || len(got.Entries) != 0 || got.NextBefore != 0 {
					t.Fatalf("empty metadata=%+v", got)
				}
				return
			}
			if got.Source != "ao_conversation_metadata" || got.TurnStateScope != "returned_turns_including_active_outside_page" || got.Controller != "busy" || !got.HasConversation || got.NextBefore != 3 || len(got.Entries) != 3 ||
				got.Entries[0].Sequence != 3 || got.Entries[0].Status != "pending" || got.Entries[1].Sequence != 4 || !got.Entries[1].Streaming ||
				got.Entries[2].Sequence != 5 || got.Entries[2].ActivityKind != "unknown" || got.Entries[2].Status != "unknown" || got.TurnStates["running"] != 1 || got.TurnStates["unknown"] != 1 {
				t.Fatalf("unexpected metadata: %+v", got)
			}
		})
	}
}
