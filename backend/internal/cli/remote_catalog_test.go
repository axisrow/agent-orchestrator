package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/sshcatalog"
)

func TestRemoteCatalogCLIUsesSameDaemonAPI(t *testing.T) {
	const id = "h_11111111-1111-1111-1111-111111111111"
	var expected []string
	current := id
	catalog, err := sshcatalog.Open(t.TempDir(), func(_ context.Context, target sshcatalog.Target, pin string) (sshcatalog.Identity, error) {
		if target != (sshcatalog.Target{Host: "127.0.0.1", Port: 17843, User: "fixture"}) {
			t.Fatal("wrong SSH target")
		}
		expected = append(expected, pin)
		return sshcatalog.Identity{HostID: current, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h := sshcatalog.Handler(catalog)
	var paths []string
	call := func(_ context.Context, method, path string, body, out any) error {
		paths = append(paths, method+" "+path)
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "http://127.0.0.1:3001"+path, bytes.NewReader(data))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			return errors.New("catalog refused")
		}
		return json.Unmarshal(w.Body.Bytes(), out)
	}
	run := func(args ...string) (string, error) {
		cmd := newRemoteCatalogCommand(call)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	if out, err := run("register", "--port", "17843", "--user", "fixture", "--label", "QA"); err != nil || !strings.Contains(out, id) {
		t.Fatalf("register: %s %v", out, err)
	}
	if out, err := run("ls"); err != nil || !strings.Contains(out, `"label":"QA"`) {
		t.Fatalf("list: %s %v", out, err)
	}
	if _, err := run("refresh", "QA"); err != nil {
		t.Fatal(err)
	}
	current = "h_22222222-2222-2222-2222-222222222222"
	if _, err := run("refresh", id); err == nil {
		t.Fatal("mismatched identity accepted")
	}
	if _, err := run("remove", id); err != nil {
		t.Fatal(err)
	}
	if out, err := run("ls"); err != nil || !strings.Contains(out, `"hosts":[]`) {
		t.Fatal("removed host persisted")
	}
	if len(expected) != 3 || expected[0] != "" || expected[1] != id || expected[2] != id {
		t.Fatal("wrong pin/fallback")
	}
	want := []string{"POST /internal/ssh-catalog/register", "GET /internal/ssh-catalog/hosts", "POST /internal/ssh-catalog/refresh", "POST /internal/ssh-catalog/refresh", "POST /internal/ssh-catalog/remove", "GET /internal/ssh-catalog/hosts"}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected calls: %v", paths)
	}
}
