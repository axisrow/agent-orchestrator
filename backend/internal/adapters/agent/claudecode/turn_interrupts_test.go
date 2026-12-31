package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Records written by Claude Code 2.1.287 (fields AO does not read trimmed):
// a prompt, Esc while the reply streamed, and Esc while a Bash tool ran or
// waited at its permission prompt (the rejected tool result, then the marker).
// transcriptCompleted mirrors a real 2.1.316 record: the turn's final
// assistant message carries the API stop_reason end_turn.
const (
	transcriptPrompt      = `{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"SLOW please"},"uuid":"c777b312-76d9-4292-b9d2-b81f4db98933","timestamp":"2026-10-19T04:32:29.535Z","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6","version":"2.1.287"}`
	transcriptAssistant   = `{"parentUuid":"c777b312-76d9-4292-b9d2-b81f4db98933","isSidechain":false,"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"tick 0 tick 1 "}]},"timestamp":"2026-10-19T04:32:34.621Z"}`
	transcriptCompleted   = `{"parentUuid":"c777b312-76d9-4292-b9d2-b81f4db98933","isSidechain":false,"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"},"timestamp":"2026-10-19T04:32:34.621Z","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6","version":"2.1.316"}`
	transcriptToolCall    = `{"parentUuid":"c777b312-76d9-4292-b9d2-b81f4db98933","isSidechain":false,"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"Bash"}],"stop_reason":"tool_use"},"timestamp":"2026-10-19T04:32:31.000Z","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6","version":"2.1.316"}`
	transcriptInterrupted = `{"parentUuid":"b5d9c73e-c819-4980-a46c-334b77a7cab1","isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"uuid":"140d42fd-27d5-4865-9f20-9ae37b260d48","timestamp":"2026-10-19T04:32:34.624Z","interruptedMessageId":"msg_1792384349623","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6","version":"2.1.287"}`
	transcriptRejected    = `{"parentUuid":"77e5d0c8-074e-4243-a7fc-5869fed37198","isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"The user doesn't want to proceed with this tool use.","is_error":true,"tool_use_id":"toolu_1792384368818"}]},"timestamp":"2026-10-19T04:33:02.854Z","toolUseResult":"User rejected tool use"}`
	transcriptToolStopped = `{"parentUuid":"4b4c6e72-bddc-48d9-9c82-3e26e0a8ff09","isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]},"uuid":"65bdc24b-8d9d-4610-849b-a8ff5cc6dc9a","timestamp":"2026-10-19T04:33:02.854Z","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6","version":"2.1.287"}`
	transcriptLastPrompt  = `{"type":"last-prompt","lastPrompt":"TOOL now","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6"}`
	transcriptMode        = `{"type":"permission-mode","permissionMode":"default","sessionId":"511e68be-f634-4b26-b7c7-7f4d258144c6"}`
)

func writeTranscript(t *testing.T, records ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "projects", "-home-me-repo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "511e68be-f634-4b26-b7c7-7f4d258144c6.jsonl")
	content := ""
	if len(records) > 0 {
		content = strings.Join(records, "\n") + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLastTurnEndReportsAnEscInterrupt(t *testing.T) {
	cases := map[string]struct {
		records []string
		at      time.Time
	}{
		"while streaming": {
			[]string{transcriptPrompt, transcriptAssistant, transcriptInterrupted, transcriptLastPrompt, transcriptMode},
			time.Date(2026, 10, 19, 4, 32, 34, 624_000_000, time.UTC),
		},
		"while a tool ran or awaited permission": {
			[]string{transcriptPrompt, transcriptAssistant, transcriptRejected, transcriptToolStopped, transcriptLastPrompt},
			time.Date(2026, 10, 19, 4, 33, 2, 854_000_000, time.UTC),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			end, ok, err := New().LastTurnEnd(context.Background(), writeTranscript(t, tc.records...))
			if err != nil || !ok || !end.Interrupted {
				t.Fatalf("LastTurnEnd = %#v ok %v err %v, want the interrupt", end, ok, err)
			}
			if !end.At.Equal(tc.at) {
				t.Fatalf("interrupt At = %v, want the marker's own timestamp %v", end.At, tc.at)
			}
		})
	}
}

// The turn's final assistant message carries stop_reason end_turn: the
// completed turn its Stop hook reports when that hook reaches the daemon at
// all (#235).
func TestLastTurnEndReportsACompletedTurn(t *testing.T) {
	at := time.Date(2026, 10, 19, 4, 32, 34, 621_000_000, time.UTC)
	end, ok, err := New().LastTurnEnd(context.Background(), writeTranscript(t,
		transcriptPrompt, transcriptToolCall, transcriptCompleted, transcriptLastPrompt, transcriptMode))
	if err != nil || !ok || !end.Completed || end.Interrupted {
		t.Fatalf("LastTurnEnd = %#v ok %v err %v, want the completion", end, ok, err)
	}
	if !end.At.Equal(at) {
		t.Fatalf("completion At = %v, want the assistant record's own timestamp %v", end.At, at)
	}
}

func TestLastTurnEndIgnoresTurnsThatHaveNotEnded(t *testing.T) {
	cases := map[string][]string{
		"turn running":                  {transcriptPrompt, transcriptAssistant},
		"tool call, no result yet":      {transcriptPrompt, transcriptToolCall},
		"completed, then a tool result": {transcriptPrompt, transcriptCompleted, transcriptRejected},
		"tool result after a reply":     {transcriptPrompt, transcriptInterrupted, transcriptRejected},
		"completed, then a prompt":      {transcriptPrompt, transcriptCompleted, transcriptPrompt},
		"interrupt, then a prompt":      {transcriptPrompt, transcriptInterrupted, transcriptPrompt, transcriptAssistant},
		"marker quoted in a prompt":     {strings.Replace(transcriptPrompt, `"SLOW please"`, `"what does [Request interrupted by user] mean?"`, 1)},
		// A typed prompt is recorded as a string, however it reads.
		"prompt that is the marker": {transcriptPrompt, transcriptInterrupted,
			strings.Replace(transcriptPrompt, `"SLOW please"`, `"[Request interrupted by user]"`, 1)},
		"prompt that is the tool use marker": {transcriptPrompt, transcriptInterrupted,
			strings.Replace(transcriptPrompt, `"SLOW please"`, `"[Request interrupted by user for tool use]"`, 1)},
		"marker beside another block": {transcriptPrompt, strings.Replace(transcriptInterrupted, `"text":"[Request interrupted by user]"}]`,
			`"text":"[Request interrupted by user]"},{"type":"text","text":"more"}]`, 1)},
		// A subagent's turn end is not the conversation's turn end.
		"subagent interrupt": {transcriptPrompt, strings.Replace(transcriptInterrupted, `"isSidechain":false`, `"isSidechain":true`, 1)},
		"subagent completion": {transcriptPrompt,
			strings.Replace(transcriptCompleted, `"isSidechain":false`, `"isSidechain":true`, 1)},
		"marker without a timestamp": {transcriptPrompt,
			strings.Replace(transcriptInterrupted, `"timestamp":"2026-10-19T04:32:34.624Z",`, ``, 1)},
		"completion without a timestamp": {transcriptPrompt,
			strings.Replace(transcriptCompleted, `"timestamp":"2026-10-19T04:32:34.621Z",`, ``, 1)},
		"no main-conversation records": {transcriptLastPrompt},
		"empty":                        nil,
	}
	for name, records := range cases {
		t.Run(name, func(t *testing.T) {
			if end, ok, err := New().LastTurnEnd(context.Background(), writeTranscript(t, records...)); ok || err != nil {
				t.Fatalf("LastTurnEnd = %#v ok %v err %v, want none", end, ok, err)
			}
		})
	}
}

func TestLastTurnEndReadsOnlyTranscripts(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(other, []byte(transcriptInterrupted+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, "relative.jsonl", filepath.Join(dir, "missing.jsonl"), dir, ""} {
		if _, ok, err := New().LastTurnEnd(context.Background(), path); ok || err != nil {
			t.Fatalf("LastTurnEnd(%q) = ok %v err %v, want none", path, ok, err)
		}
	}
}

func TestTypedPromptOnlyStripsCommandRecords(t *testing.T) {
	for input, want := range map[string]string{
		"<command-name>/review</command-name>\n<command-message>review</command-message>\n<command-args>PR 12</command-args>": "/review PR 12",
		"<command-message>review</command-message>\n<command-name>/review</command-name>":                                     "/review",
	} {
		if got, command := TypedPrompt(input); got != want || !command {
			t.Errorf("TypedPrompt(%q) = %q, %v", input, got, command)
		}
	}
	for _, quoted := range []string{
		"why does my log show <command-name>/model</command-name> here?",
		"<command-name>/model</command-name> why is this in my log?",
		"<local-command-stdout>ok</local-command-stdout> what did that print?",
	} {
		if got, command := TypedPrompt(quoted); got != quoted || command {
			t.Errorf("a prompt quoting command tags became %q, %v", got, command)
		}
	}
}

func TestIsLocalCommandMetadata(t *testing.T) {
	for text, want := range map[string]bool{
		"<command-name>/compact</command-name>\n<command-message>compact</command-message>\n<command-args></command-args>": true,
		"<local-command-stdout>Compacted </local-command-stdout>":                                                          true,
		"<local-command-stderr>failed</local-command-stderr>":                                                              true,
		"<command-name>/review</command-name> please look at auth":                                                         false,
		"<command-name>unclosed":         false,
		"what does <command-name> mean?": false,
		"plain prompt":                   false,
		"":                               false,
	} {
		if got := IsLocalCommandMetadata(text); got != want {
			t.Errorf("IsLocalCommandMetadata(%q) = %v", text, got)
		}
	}
}

func TestClaudeRefusalRequiresCurrentAPIError(t *testing.T) {
	const banner = "API Error: Request rejected (429) · [1302][Rate limit reached for requests]"
	quoted := strings.Replace(transcriptCompleted, "done", banner, 1)
	end, ok := lastClaudeTurnEnd([]byte(quoted))
	if !ok || !end.Completed || end.Message != "" {
		t.Fatalf("quoted banner must remain a completed reply: %+v", end)
	}
	refused := `{"type":"assistant","isApiErrorMessage":true,"timestamp":"2026-12-25T05:00:00Z","message":{"stop_reason":"stop_sequence","content":[{"type":"text","text":"` + banner + `"}]}}`
	for name, record := range map[string]string{
		"later prompt":   refused + "\n" + transcriptPrompt,
		"sidechain":      strings.Replace(refused, `"type":"assistant"`, `"type":"assistant","isSidechain":true`, 1),
		"unbracketed ID": strings.Replace(refused, "(429)", "(500) · request-id: masked-429-id", 1),
		"numeric ID":     strings.Replace(refused, "(429)", "(500) · request-id: 429", 1),
		"colon ID":       strings.Replace(refused, "(429)", "(500) · request-id: masked:429", 1),
		"non-429":        strings.Replace(refused, "(429)", "(500) [masked-429-id]", 1),
		"no timestamp":   strings.Replace(refused, "2026-12-25T05:00:00Z", "", 1),
	} {
		if end, ok := lastClaudeTurnEnd([]byte(record)); ok {
			t.Errorf("%s: unexpected boundary %+v", name, end)
		}
	}
}

func TestClaudeDNSBoundaryRequiresExactMarkedError(t *testing.T) {
	const banner = "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"
	record := `{"type":"assistant","isApiErrorMessage":true,"error":"api_error","timestamp":"2026-12-25T05:00:00Z","message":{"stop_reason":"end_turn","content":[{"type":"text","text":"` + banner + `"}]}}`
	for _, positive := range []string{record, strings.Replace(record, `"error":"api_error",`, "", 1), strings.Replace(record, "end_turn", "stop_sequence", 1)} {
		end, ok := lastClaudeTurnEnd([]byte(positive))
		if !ok || end.Completed || end.Interrupted || end.FailureClass != "enotfound" || end.Message != "" {
			t.Fatalf("boundary not diagnosed safely: %+v", end)
		}
	}
	for name, negative := range map[string]string{
		"ordinary quotation": strings.Replace(record, `"isApiErrorMessage":true`, `"isApiErrorMessage":false`, 1),
		"wrong class":        strings.Replace(record, `"api_error"`, `"invalid_model"`, 1),
		"bad class":          strings.Replace(record, `"api_error"`, `{}`, 1),
		"prefix":             strings.Replace(record, banner, "quoted: "+banner, 1),
		"suffix":             strings.Replace(record, banner, banner+" [id]", 1),
		"multi-block":        strings.Replace(record, `}]}`, `},{"type":"text","text":"more"}]}`, 1),
		"sidechain":          strings.Replace(record, `"type":"assistant"`, `"type":"assistant","isSidechain":true`, 1),
		"later user":         record + "\n" + transcriptPrompt,
	} {
		end, _ := lastClaudeTurnEnd([]byte(negative))
		if end.FailureClass != "" {
			t.Errorf("%s: false diagnosis %+v", name, end)
		}
	}
}
