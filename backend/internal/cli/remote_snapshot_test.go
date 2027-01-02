package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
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
			{"id":"s1","projectId":"p","kind":"worker","mode":"tui","harness":"claude-code","terminalGeneration":"one","isTerminated":false,"activity":{"state":"exited"}},
			{"id":"s2","projectId":"p","kind":"worker","mode":"tui","harness":"claude-code","terminalGeneration":"two","isTerminated":false,"activity":{"state":"exited"}}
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
		{"ok", `{"hostId":"A","apiVersion":1,"osFamily":"private"}`, `{"projects":[{"id":"p","name":"P","secret":"private"}]}`, `{"sessions":[{"id":"s","projectId":"p","prompt":"private"}]}`, 0, true},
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

func TestLocalSnapshotProjectsVerifiedWorkerState(t *testing.T) {
	t.Setenv("AO_QA_CLAUDE_WORKER", "badAuthority")
	t.Setenv("AO_QA_CLAUDE_PROJECT", "")
	t.Setenv("AO_QA_SHELL_HANDLE", "")
	t.Setenv("AO_SSH_ENDPOINT_AGENT", "")
	result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, method, path string, body, out any, headers map[string]string) error {
		switch path {
		case "/api/v1/identity":
			return json.Unmarshal([]byte(`{"hostId":"A","apiVersion":1}`), out)
		case "/api/v1/projects":
			return json.Unmarshal([]byte(`{"projects":[{"id":"p","name":"P"}]}`), out)
		case "/api/v1/sessions?active=true":
			return json.Unmarshal([]byte(`{"sessions":[
   {"id":"live","projectId":"p","statusReadiness":"ready","status":"working","provisionState":"ready","isTerminated":false,"turnStalled":true,"activity":{"state":"active","lastActivityAt":"2027-01-01T10:00:00Z","turnStalled":false,"turnToolInflightName":"PRIVATE"},"lastEventAt":"2027-01-01T10:01:00Z","prompt":"PRIVATE","turnFailure":{"message":"PRIVATE"}},
   {"id":"ended","projectId":"p","statusReadiness":"ready","status":"exited","isTerminated":false,"activity":{"state":"exited"}},
   {"id":"terminated","projectId":"p","statusReadiness":"checking","isTerminated":true},
   {"id":"old","projectId":"p"},
   {"id":"invalid","projectId":"p","statusReadiness":"PRIVATE","status":"PRIVATE","provisionState":"PRIVATE","isTerminated":"true","activity":{"state":"PRIVATE","lastActivityAt":"PRIVATE","turnStalled":"yes"},"lastEventAt":"PRIVATE"},
   {"id":"badAuthority","projectId":"p","kind":"worker","mode":"tui","harness":"claude-code","terminalGeneration":"one","isTerminated":"false","activity":{"state":"exited"},"statusReadiness":"ready"}
  ]}`), out)
		default:
			return json.Unmarshal([]byte(`{}`), out)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Sessions []map[string]any }
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 6 || strings.Contains(string(b), "PRIVATE") {
		t.Fatalf("unexpected projection %s", b)
	}
	live := got.Sessions[0]
	if live["statusReadiness"] != "ready" || live["status"] != "working" || live["provisionState"] != "ready" || live["isTerminated"] != false || live["lastEventAt"] != "2027-01-01T10:01:00Z" {
		t.Fatalf("live state missing: %s", b)
	}
	a, ok := live["activity"].(map[string]any)
	if !ok || a["state"] != "active" || a["lastActivityAt"] != "2027-01-01T10:00:00Z" || a["turnStalled"] != true {
		t.Fatalf("activity missing: %s", b)
	}
	if got.Sessions[1]["status"] != "exited" || got.Sessions[2]["isTerminated"] != true || len(got.Sessions[3]) != 2 || len(got.Sessions[4]) != 2 {
		t.Fatalf("ended/unknown state wrong: %s", b)
	}
	if got.Sessions[5]["manual"] != nil || got.Sessions[5]["interactive"] != nil || got.Sessions[5]["isTerminated"] != nil {
		t.Fatalf("malformed authority granted capability: %s", b)
	}

}

func TestLocalSnapshotRequiresExplicitCapabilityAuthority(t *testing.T) {
	t.Setenv("AO_QA_CLAUDE_WORKER", "worker")
	t.Setenv("AO_QA_CLAUDE_PROJECT", "")
	t.Setenv("AO_QA_SHELL_HANDLE", "")
	t.Setenv("AO_SSH_ENDPOINT_AGENT", "")
	for _, tc := range []struct {
		name, fields, generation string
		manual, interactive      bool
	}{
		{"missing termination", `"activity":{"state":"exited"}`, "one", false, false},
		{"null termination", `"isTerminated":null,"activity":{"state":"exited"}`, "one", false, false},
		{"missing activity", `"isTerminated":false`, domain.ManualClaudeLaunchPrefix + "one", false, false},
		{"null activity", `"isTerminated":false,"activity":null`, domain.ManualClaudeLaunchPrefix + "one", false, false},
		{"unknown activity", `"isTerminated":false,"activity":{"state":"unknown"}`, domain.ManualClaudeLaunchPrefix + "one", false, false},
		{"missing termination ordinary", `"activity":{"state":"active"}`, "one", false, false},
		{"null activity ordinary", `"isTerminated":false,"activity":null`, "one", false, false},
		{"known ended", `"isTerminated":false,"activity":{"state":"exited"}`, "one", true, false},
		{"known manual", `"isTerminated":false,"activity":{"state":"idle"}`, domain.ManualClaudeLaunchPrefix + "one", true, false},
		{"known ordinary", `"isTerminated":false,"activity":{"state":"active"}`, "one", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grantReads := 0
			result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, method, path string, body, out any, h map[string]string) error {
				if method != http.MethodGet || body != nil {
					t.Fatal("mutation")
				}
				switch path {
				case "/api/v1/identity":
					return json.Unmarshal([]byte(`{"hostId":"A","apiVersion":1}`), out)
				case "/api/v1/projects":
					return json.Unmarshal([]byte(`{"projects":[{"id":"p","name":"P"}]}`), out)
				case "/api/v1/sessions?active=true":
					return json.Unmarshal([]byte(`{"sessions":[{"id":"worker","projectId":"p","kind":"worker","mode":"tui","harness":"claude-code","terminalGeneration":"`+tc.generation+`",`+tc.fields+`}]}`), out)
				case "/internal/ssh-input":
					grantReads++
					b, _ := json.Marshal(remoteInputTarget{Session: "worker", Generation: tc.generation, GrantID: "grant", ExpiresAt: time.Now().Add(time.Minute)})
					return json.Unmarshal(b, out)
				default:
					t.Fatalf("unexpected %s", path)
					return nil
				}
			})
			if err != nil || len(result.Sessions) != 1 {
				t.Fatalf("read-only row lost: %+v %v", result, err)
			}
			row := result.Sessions[0]
			if (row.Manual != nil) != tc.manual || (row.Interactive != nil) != tc.interactive || (grantReads != 0) != tc.interactive {
				t.Fatalf("unexpected authority: row=%+v grantReads=%d", row, grantReads)
			}
		})
	}
}

func TestLocalSnapshotUsesActualDaemonTurnStalledShape(t *testing.T) {
	t.Setenv("AO_QA_CLAUDE_WORKER", "")
	t.Setenv("AO_QA_CLAUDE_PROJECT", "")
	t.Setenv("AO_QA_SHELL_HANDLE", "")
	t.Setenv("AO_SSH_ENDPOINT_AGENT", "")
	// SessionView embeds this exact domain.Session wire model. Its stall flag
	// is top-level; activity itself contains only state and lastActivityAt.
	view := domain.Session{SessionRecord: domain.SessionRecord{ID: "worker", ProjectID: "p", Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)}}, StatusReadiness: "ready", Status: domain.StatusWorking, TurnStalled: true, TurnToolInflightName: "PRIVATE", LastTurnError: "PRIVATE"}
	wire, err := json.Marshal(struct {
		Sessions []domain.Session `json:"sessions"`
	}{[]domain.Session{view}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"turnStalled":true`) || !strings.Contains(string(wire), `"turnToolInflightName":"PRIVATE"`) {
		t.Fatalf("invalid real API fixture: %s", wire)
	}
	result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, method, path string, body, out any, h map[string]string) error {
		switch path {
		case "/api/v1/identity":
			return json.Unmarshal([]byte(`{"hostId":"A","apiVersion":1}`), out)
		case "/api/v1/projects":
			return json.Unmarshal([]byte(`{"projects":[{"id":"p","name":"P"}]}`), out)
		case "/api/v1/sessions?active=true":
			return json.Unmarshal(wire, out)
		default:
			t.Fatalf("unexpected %s", path)
			return nil
		}
	})
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("snapshot: %+v %v", result, err)
	}
	row := result.Sessions[0]
	if row.Activity == nil || row.Activity.State != "active" || row.Activity.TurnStalled == nil || !*row.Activity.TurnStalled {
		t.Fatalf("actual stalled fact lost: %+v", row.Activity)
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), "turnToolInflightName") {
		t.Fatalf("private field leaked: %s", raw)
	}
}
