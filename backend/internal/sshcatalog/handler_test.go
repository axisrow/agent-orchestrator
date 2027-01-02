package sshcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func request(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, "http://127.0.0.1:3001"+RoutePrefix+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Content-Type", "application/json")
	return r
}
func invoke(t *testing.T, h http.Handler, r *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("unexpected status %d: %s", w.Code, w.Body.String())
	}
	return w
}
func TestLocalAPISharedCatalogRoundTrip(t *testing.T) {
	dir := t.TempDir()
	var calls []verification
	id := one
	verify := func(_ context.Context, target Target, expected string) (Identity, error) {
		calls = append(calls, verification{target, expected})
		return Identity{HostID: id, APIVersion: 1}, nil
	}
	catalog, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(catalog)
	invoke(t, h, request("GET", "/hosts", ""), 200)
	invoke(t, h, request("POST", "/register", `{"host":"127.0.0.1","port":17843,"user":"fixture","label":"QA"}`), 200)
	// Independent client and a daemon restart both see the same persisted host.
	catalog, err = Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	h = Handler(catalog)
	w := invoke(t, h, request("GET", "/hosts", ""), 200)
	var listed struct {
		Hosts []Entry `json:"hosts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Hosts) != 1 || listed.Hosts[0].HostID != one || listed.Hosts[0].Target != local {
		t.Fatal("shared list lost identity")
	}
	invoke(t, h, request("POST", "/refresh", `{"selector":"QA"}`), 200)
	id = two
	invoke(t, h, request("POST", "/refresh", `{"selector":"QA"}`), 503)
	if len(calls) != 3 || calls[0] != (verification{local, ""}) || calls[1] != (verification{local, one}) || calls[2] != (verification{local, one}) {
		t.Fatal("wrong target or fallback")
	}
	invoke(t, h, request("POST", "/remove", `{"hostId":"`+one+`"}`), 200)
	if len(catalog.List()) != 0 || len(calls) != 3 {
		t.Fatal("remove contacted remote or left host")
	}
}
func TestLocalAPIRejectsProxyBrowserAndUnexpectedInput(t *testing.T) {
	catalog, err := Open(t.TempDir(), func(context.Context, Target, string) (Identity, error) {
		t.Fatal("denied call invoked verifier")
		return Identity{}, errors.New("no")
	})
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(catalog)
	body := `{"host":"127.0.0.1","port":17843,"user":"fixture"}`
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.RemoteAddr = "192.0.2.1:1" }, func(r *http.Request) { r.Host = "evil.invalid" }, func(r *http.Request) { r.Header.Set("Origin", "app://renderer") }, func(r *http.Request) { r.Header.Set("X-Forwarded-For", "127.0.0.1") }, func(r *http.Request) { r.Header.Set("Authorization", "fixture-token") },
	} {
		r := request("POST", "/register", body)
		mutate(r)
		invoke(t, h, r, 404)
	}
	for _, bad := range []string{`{"token":"fixture"}`, `{"host":"127.0.0.1","port":17843,"user":"fixture","hostId":"` + one + `"}`, body + ` {}`, strings.Repeat("a", 4097)} {
		invoke(t, h, request("POST", "/register", bad), 400)
	}
	invoke(t, h, request("POST", "/command", body), 404)
	invoke(t, h, request("POST", "/register?token=fixture", body), 400)
	invoke(t, Handler(nil), request("GET", "/hosts", ""), 503)
	if len(catalog.List()) != 0 {
		t.Fatal("denied call changed catalog")
	}
}

func TestSnapshotAPIUsesPinnedHostAndStripsCapabilities(t *testing.T) {
	dir := t.TempDir()
	var calls []invocation
	current := one
	verifier := localSnapshotVerifier("linux", "/fixture", "/agent", func(_ context.Context, path string, args, env []string) ([]byte, error) {
		calls = append(calls, invocation{path, args, env})
		return []byte(`{"hostId":"` + current + `","apiVersion":1,"projects":[{"id":"p","name":"Fixture","path":"fixture-private-path"}],"sessions":[{"id":"s","projectId":"p","manual":{"worker":"s"},"prompt":"fixture-private-prompt"}],"endpointAgent":"claude-code","token":"fixture-not-real"}`), nil
	})
	catalog, err := Open(dir, verifier)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(catalog)
	invoke(t, h, request("POST", "/register", `{"host":"127.0.0.1","port":17843,"user":"fixture","label":"QA"}`), 200)
	before, err := os.ReadFile(filepath.Join(dir, fileName))
	if err != nil {
		t.Fatal(err)
	}
	w := invoke(t, h, request("POST", "/snapshot", `{"selector":"QA"}`), 200)
	want := `{"hostId":"` + one + `","apiVersion":1,"projects":[{"id":"p","name":"Fixture"}],"sessions":[{"id":"s","projectId":"p"}]}`
	if strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("unexpected snapshot projection: %s", w.Body.String())
	}
	if len(calls) != 4 || calls[3].args[len(calls[3].args)-1] != "ao remote-host snapshot --expect-host "+one {
		t.Fatal("snapshot not pinned to exact host")
	}
	current = two
	invoke(t, h, request("POST", "/snapshot", `{"selector":"QA"}`), 503)
	invoke(t, h, request("POST", "/snapshot", `{"selector":"unknown"}`), 404)
	if len(calls) != 6 {
		t.Fatal("refusal caused fallback or unknown host contact")
	}
	after, err := os.ReadFile(filepath.Join(dir, fileName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("read-only snapshot changed catalog")
	}
}

func TestDesktopRefreshRejectsMovedTargetBeforeVerification(t *testing.T) {
	var calls []verification
	catalog, err := Open(t.TempDir(), func(_ context.Context, target Target, expected string) (Identity, error) {
		calls = append(calls, verification{target, expected})
		return Identity{HostID: one, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(catalog)
	original := `{"host":"127.0.0.1","port":17843,"user":"fixture"}`
	refresh := `{"selector":"` + one + `","expectedTarget":` + original + `}`
	invoke(t, h, request("POST", "/register", original), 200)
	invoke(t, h, request("POST", "/refresh", refresh), 200)
	// The CLI replaces the record while Desktop still holds the old target.
	invoke(t, h, request("POST", "/remove", `{"hostId":"`+one+`"}`), 200)
	invoke(t, h, request("POST", "/register", `{"host":"127.0.0.1","port":17844,"user":"fixture"}`), 200)
	calls = nil
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request("POST", "/refresh", refresh))
	if len(calls) != 0 || w.Code != http.StatusConflict {
		t.Fatalf("stale refresh got %d, verifier calls %v", w.Code, calls)
	}
}

func TestAutoCatalogRequiresSameOSFamilyAtCommitAndRefresh(t *testing.T) {
	dir := t.TempDir()
	family := "windows"
	calls := 0
	verify := func(_ context.Context, target Target, expected string) (Identity, error) {
		calls++
		if target != other || expected != one {
			t.Fatalf("unexpected concrete verification: %+v %q", target, expected)
		}
		return Identity{HostID: one, APIVersion: 1, OSFamily: family, Projection: &SnapshotProjection{Projects: []ProjectSummary{}, Sessions: []SessionSummary{}}}, nil
	}
	catalog, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(catalog)
	register := `{"host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot","expectedHostId":"` + one + `","expectedOSFamily":"unix"}`
	refresh := `{"selector":"` + one + `","expectedTarget":{"host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot"},"expectedOSFamily":"unix"}`
	for _, observed := range []string{"windows", "", "unsupported"} {
		family = observed
		invoke(t, h, request("POST", "/register", register), 503)
		if len(catalog.List()) != 0 {
			t.Fatal("mismatched or unknown family persisted")
		}
		if _, err := os.Stat(filepath.Join(dir, fileName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("rejected Auto request created a catalog file")
		}
	}
	family = "unix"
	invoke(t, h, request("POST", "/register", register), 200)
	if got := catalog.List(); len(got) != 1 || got[0].Target != other || got[0].AutoOSFamily != "unix" {
		t.Fatal("concrete target not persisted")
	}
	path := filepath.Join(dir, fileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(before), `"autoOSFamily":"unix"`) || strings.Contains(string(before), `"profile":"auto"`) {
		t.Fatal("concrete Auto family pin was not durably recorded")
	}
	family = "windows"
	invoke(t, h, request("POST", "/refresh", refresh), 503)
	family = ""
	invoke(t, h, request("POST", "/refresh", refresh), 503)
	// Neither ordinary Desktop/CLI refresh nor re-registration can discard
	// positive Auto evidence. Restart reads the same strict entry.
	manualRefresh := `{"selector":"` + one + `","expectedTarget":{"host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot"}}`
	manualRegister := strings.Replace(register, `,"expectedOSFamily":"unix"`, "", 1)
	invoke(t, h, request("POST", "/refresh", manualRefresh), 503)
	invoke(t, h, request("POST", "/register", manualRegister), 503)
	invoke(t, h, request("POST", "/snapshot", `{"selector":"`+one+`"}`), 503)
	reopened, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	h = Handler(reopened)
	invoke(t, h, request("POST", "/refresh", manualRefresh), 503)
	family = "unix"
	invoke(t, h, request("POST", "/refresh", manualRefresh), 200)
	invoke(t, h, request("POST", "/refresh", refresh), 200)
	invoke(t, h, request("POST", "/register", manualRegister), 200)
	invoke(t, h, request("POST", "/snapshot", `{"selector":"`+one+`"}`), 200)
	if got := reopened.List(); len(got) != 1 || got[0].AutoOSFamily != "unix" {
		t.Fatal("strict Auto pin lost across normal operations")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("refresh changed durable catalog")
	}
	n := calls
	invoke(t, h, request("POST", "/register", strings.Replace(register, `"expectedOSFamily":"unix"`, `"expectedOSFamily":"windows"`, 1)), 400)
	invoke(t, h, request("POST", "/refresh", `{"selector":"`+one+`","expectedOSFamily":"unix"}`), 400)
	if calls != n {
		t.Fatal("invalid tuple or family reached verifier")
	}
}

func TestManualCatalogStaysCompatibleUntilExplicitAutoVerification(t *testing.T) {
	dir := t.TempDir()
	family := ""
	verify := func(_ context.Context, target Target, _ string) (Identity, error) {
		if target != other {
			t.Fatalf("unexpected target %+v", target)
		}
		return Identity{HostID: one, APIVersion: 1, OSFamily: family}, nil
	}
	catalog, err := Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(catalog)
	register := `{"host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot","label":"Manual"}`
	manual := `{"selector":"` + one + `","expectedTarget":{"host":"qa.example.invalid","port":2222,"user":"fixture","profile":"pilot"}}`
	auto := strings.Replace(manual, "\"expectedTarget\"", "\"expectedOSFamily\":\"unix\",\"expectedTarget\"", 1)
	invoke(t, h, request("POST", "/register", register), 200)
	invoke(t, h, request("POST", "/refresh", manual), 200)
	family = "unix"
	invoke(t, h, request("POST", "/refresh", manual), 200)
	if got := catalog.List(); len(got) != 1 || got[0].AutoOSFamily != "" || got[0].Label != "Manual" {
		t.Fatalf("manual entry silently converted: %+v", got)
	}
	// Selecting Auto explicitly strengthens the same existing record only
	// after fresh verification; an unknown family leaves it manual.
	family = ""
	invoke(t, h, request("POST", "/refresh", auto), 503)
	if catalog.List()[0].AutoOSFamily != "" {
		t.Fatal("failed Auto changed manual entry")
	}
	family = "unix"
	invoke(t, h, request("POST", "/refresh", auto), 200)
	if got := catalog.List(); len(got) != 1 || got[0].AutoOSFamily != "unix" || got[0].Label != "Manual" {
		t.Fatalf("Auto did not persist exact existing entry: %+v", got)
	}
	family = ""
	invoke(t, h, request("POST", "/refresh", manual), 503)
	family = "unix"
	invoke(t, h, request("POST", "/remove", `{"hostId":"`+one+`"}`), 200)
	invoke(t, h, request("POST", "/refresh", auto), 404)
	if len(catalog.List()) != 0 {
		t.Fatal("Auto refresh recreated forgotten entry")
	}
}
