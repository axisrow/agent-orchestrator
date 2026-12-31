package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

func TestLocalSnapshotManualWorker(t *testing.T) {
	t.Setenv("AO_QA_CLAUDE_WORKER", "s1")
	result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, _, path string, _, out any, _ map[string]string) error {
		switch path {
		case "/api/v1/identity":
			return json.Unmarshal([]byte(`{"hostId":"A","apiVersion":1}`), out)
		case "/api/v1/projects":
			return json.Unmarshal([]byte(`{"projects":[]}`), out)
		default:
			return json.Unmarshal([]byte(`{"sessions":[
			{"id":"s1","projectId":"p","kind":"worker","mode":"tui","harness":"claude-code","terminalGeneration":"one","activity":{"state":"exited"}},
			{"id":"s2","projectId":"p","kind":"worker","mode":"tui","harness":"claude-code","terminalGeneration":"two","activity":{"state":"exited"}}
		]}`), out)
		}
	})
	if err != nil || len(result.Sessions) != 2 || result.Sessions[0].Manual == nil ||
		*result.Sessions[0].Manual != (manualClaudeTarget{Worker: "s1", Generation: "one", Start: true}) || result.Sessions[1].Manual != nil {
		t.Fatalf("snapshot = %+v, %v", result, err)
	}
}

func TestLocalSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, identity, projects, sessions string
		mismatchAt                         int
		ok                                 bool
	}{
		{"ok", `{"hostId":"A","apiVersion":1}`, `{"projects":[{"id":"p","name":"P","secret":"private"}]}`, `{"sessions":[{"id":"s","projectId":"p","prompt":"private"}]}`, 0, true},
		{"empty", `{"hostId":"A","apiVersion":1}`, `{"projects":[]}`, `{"sessions":[]}`, 0, true},
		{"wrong", `{"hostId":"B","apiVersion":1}`, "", "", 1, false},
		{"unsupported", `{"hostId":"A","apiVersion":2}`, "", "", 1, false},
		{"restart", `{"hostId":"A","apiVersion":1}`, `{"projects":[]}`, `{"sessions":[]}`, 3, false},
		{"missing", `{"hostId":"A","apiVersion":1}`, `{}`, `{"sessions":[]}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes, reads := 0, 0
			result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, method, path string, body, out any, headers map[string]string) error {
				if method != http.MethodGet || body != nil {
					t.Fatal("unexpected mutation")
				}
				if path == "/api/v1/identity" {
					probes++
					if tc.mismatchAt == 3 && probes == 3 {
						return json.Unmarshal([]byte(`{"hostId":"B","apiVersion":1}`), out)
					}
					return json.Unmarshal([]byte(tc.identity), out)
				}
				reads++
				if headers["X-AO-Expected-Host-ID"] != "A" || probes != reads {
					t.Fatal("unqualified read")
				}
				switch path {
				case "/api/v1/projects":
					return json.Unmarshal([]byte(tc.projects), out)
				case "/api/v1/sessions?active=true":
					return json.Unmarshal([]byte(tc.sessions), out)
				default:
					t.Fatalf("unexpected path %s", path)
					return nil
				}
			})
			if (err == nil) != tc.ok || (result != nil) != tc.ok || (tc.mismatchAt == 1 && reads != 0) {
				t.Fatalf("reads=%d err=%v", reads, err)
			}
			if tc.ok {
				b, e := json.Marshal(result)
				if family := map[string]string{"darwin": "unix", "linux": "unix", "windows": "windows"}[runtime.GOOS]; family != "" && !strings.Contains(string(b), `"osFamily":"`+family+`"`) {
					t.Fatalf("missing host OS family for %s", runtime.GOOS)
				}
				if e != nil || reads != 2 || probes != 3 || strings.Contains(string(b), "private") {
					t.Fatal("invalid snapshot")
				}
			}
		})
	}
}

func TestSSHShellSnapshotAndRelaySelection(t *testing.T) {
	const handle = "shellterm-1234567890abcdef"
	t.Setenv("AO_QA_SHELL_HANDLE", handle)
	read := func(_ context.Context, method, path string, body, out any, h map[string]string) error {
		if method != http.MethodGet || body != nil {
			t.Fatal("mutation")
		}
		switch path {
		case "/api/v1/identity":
			return json.Unmarshal([]byte(`{"hostId":"A","apiVersion":1}`), out)
		case "/api/v1/projects":
			return json.Unmarshal([]byte(`{"projects":[]}`), out)
		case "/api/v1/sessions?active=true":
			return json.Unmarshal([]byte(`{"sessions":[]}`), out)
		case "/internal/ssh-shell":
			if h["X-AO-Expected-Host-ID"] != "A" || h["X-AO-QA-Shell-Handle"] != handle {
				t.Fatal("wrong fenced handle")
			}
			return json.Unmarshal([]byte(`{"available":true,"private":"secret"}`), out)
		default:
			t.Fatalf("unexpected %s", path)
			return nil
		}
	}
	snap, err := readLocalSnapshot(t.Context(), "A", read)
	if err != nil || len(snap.Shells) != 1 || snap.Shells[0].ID != sshShellAlias("A") {
		t.Fatalf("%+v %v", snap, err)
	}
	raw, _ := json.Marshal(snap)
	if strings.Contains(string(raw), handle) || strings.Contains(string(raw), "secret") {
		t.Fatal("private fields leaked")
	}
	actual, err := terminalHandle(t.Context(), remoteTerminalRequest{Session: sshShellAlias("A"), Shell: sshShellAlias("A"), ExpectHost: "A"}, read)
	if err != nil || actual != handle {
		t.Fatalf("%q %v", actual, err)
	}
	for _, req := range []remoteTerminalRequest{
		{Session: sshShellAlias("A"), Shell: "foreign", ExpectHost: "A"},
		{Session: sshShellAlias("A"), Shell: sshShellAlias("A")},
		{Session: sshShellAlias("A"), Shell: sshShellAlias("A"), ExpectHost: "A", Manual: &manualClaudeTarget{}},
	} {
		if _, err := terminalHandle(t.Context(), req, read); err == nil {
			t.Fatal("untrusted request accepted")
		}
	}
	oldAlias := sshShellAlias("A")
	t.Setenv("AO_QA_SHELL_HANDLE", "shellterm-0000000000000000")
	if _, err := terminalHandle(t.Context(), remoteTerminalRequest{Session: oldAlias, Shell: oldAlias, ExpectHost: "A"}, read); err == nil {
		t.Fatal("old alias followed replaced fixture")
	}
	t.Setenv("AO_QA_SHELL_HANDLE", "")
	snap, err = readLocalSnapshot(t.Context(), "A", read)
	if err != nil || len(snap.Shells) != 0 {
		t.Fatal("default advertised shell")
	}
}
