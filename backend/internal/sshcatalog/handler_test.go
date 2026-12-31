package sshcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
		return Identity{id, 1}, nil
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
