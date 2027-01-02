package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestSSHShellInputSnapshotAndRelayExactLifetime(t *testing.T) {
	const handle = "shellterm-1234567890abcdef"
	t.Setenv("AO_QA_SHELL_HANDLE", handle)
	gen := domain.StandaloneShellInputGeneration(handle, "run", time.Unix(100, 0))
	current := gen
	read := func(_ context.Context, method, path string, body, out any, h map[string]string) error {
		if method != http.MethodGet || body != nil || path != "/internal/ssh-shell" || h["X-AO-Expected-Host-ID"] != "A" || h["X-AO-QA-Shell-Handle"] != handle {
			t.Fatalf("unexpected probe %s %s", method, path)
		}
		b, _ := json.Marshal(map[string]any{"available": true, "inputGeneration": current, "private": handle})
		return json.Unmarshal(b, out)
	}
	alias := sshShellAlias("A")
	snap := sshShellSnapshot(t.Context(), "A", read)
	if snap == nil || snap.ID != alias || snap.InputGeneration != gen {
		t.Fatal("verified input capability missing")
	}
	raw, _ := json.Marshal(snap)
	if strings.Contains(string(raw), handle) {
		t.Fatal("raw handle leaked")
	}
	req := remoteTerminalRequest{ExpectHost: "A", Session: alias, ShellInput: &remoteShellInputTarget{Shell: alias, Generation: gen}}
	if got, err := terminalHandle(t.Context(), req, read); err != nil || got != handle {
		t.Fatalf("exact selection refused: %v", err)
	}
	bad := req
	bad.ExpectHost = "B"
	if _, err := terminalHandle(t.Context(), bad, read); err == nil {
		t.Fatal("foreign host followed same alias")
	}
	bad = req
	bad.Shell = alias
	if _, err := terminalHandle(t.Context(), bad, read); err == nil {
		t.Fatal("read-only and input modes mixed")
	}
	current = domain.StandaloneShellInputGeneration(handle, "other", time.Unix(100, 0))
	if _, err := terminalHandle(t.Context(), req, read); err == nil {
		t.Fatal("stale lifetime followed replacement")
	}
	current = ""
	if snap := sshShellSnapshot(t.Context(), "A", read); snap == nil || snap.InputGeneration != "" {
		t.Fatal("legacy shell not read-only")
	}
}

func TestSSHShellInputRelayOnlyExactOpenedAliasFrames(t *testing.T) {
	const alias = "qa-shell-test"
	const handle = "shellterm-1234567890abcdef"
	conn := newFakeMuxConn()
	lines := strings.Join([]string{
		`{"ch":"terminal","id":"` + alias + `","type":"data","data":"eQ=="}`,
		`{"ch":"terminal","id":"` + alias + `","type":"open","cols":100,"rows":40,"force":true}`,
		`{"ch":"terminal","id":"other","type":"data","data":"eQ=="}`,
		`{"ch":"terminal","id":"` + alias + `","type":"resize","cols":100,"rows":40,"force":true}`,
		`{"ch":"terminal","id":"` + alias + `","type":"data","data":"invalid!!"}`,
		`{"ch":"terminal","id":"` + alias + `","type":"data","data":"eA=="}`,
		`{"ch":"terminal","id":"` + alias + `","type":"close"}`,
	}, "\n")
	if err := sendTerminalFramesWithPolicy(t.Context(), strings.NewReader(lines), conn, alias, handle, true, true); err != nil {
		t.Fatal(err)
	}
	frames := conn.received()
	if len(frames) != 3 || frames[0].Type != "open" || frames[0].ID != handle || frames[0].Cols != 0 || frames[0].Rows != 0 || frames[0].Force || frames[1].Type != "data" || frames[1].Data != "eA==" || frames[2].Type != "close" {
		t.Fatalf("unexpected allowed frame set: %+v", frames)
	}
}
