package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeHostCall struct{ method, path, auth, expectedHost string }

// fakeHost answers like the daemon behind a tunnel: the identity probe is
// open, every other route needs the expected host ID, and the token when the
// host has one (a loopback listener behind SSH has none).
type fakeHost struct {
	id, token string
	srv       *httptest.Server
	mu        sync.Mutex
	calls     []fakeHostCall
	probes    atomic.Int32
	identity  atomic.Value
	apiVer    atomic.Int32
	offline   atomic.Bool
	refuse    atomic.Bool
	misdirect atomic.Bool
}

func newFakeHost(t *testing.T, id, token string) *fakeHost {
	t.Helper()
	h := &fakeHost{id: id, token: token}
	h.identity.Store(id)
	h.apiVer.Store(1)
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path == "GET /api/v1/identity" {
			h.probes.Add(1)
			if h.offline.Load() {
				w.WriteHeader(530)
				return
			}
			if r.Header.Get("Authorization") != "" {
				t.Errorf("%s: the identity probe carried a credential", id)
			}
			_, _ = fmt.Fprintf(w, `{"hostId":%q,"apiVersion":%d}`, h.identity.Load(), h.apiVer.Load())
			return
		}
		h.mu.Lock()
		h.calls = append(h.calls, fakeHostCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-AO-Expected-Host-ID")})
		h.mu.Unlock()
		auth := r.Header.Get("Authorization")
		switch {
		case h.misdirect.Load() || r.Header.Get("X-AO-Expected-Host-ID") != h.id:
			w.WriteHeader(http.StatusMisdirectedRequest)
		case h.refuse.Load() || (h.token == "") != (auth == "") || (auth != "" && auth != "Bearer "+h.token):
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method+" "+r.URL.Path == "GET /api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id": "p-1","name": "demo"}]}`)
		case r.Method+" "+r.URL.Path == "GET /api/v1/projects/p-1":
			_, _ = io.WriteString(w, `{"project":{"id": "p-1","name": "demo"}}`)
		case r.Method+" "+r.URL.Path == "GET /api/v1/sessions":
			_, _ = fmt.Fprintf(w, `{"sessions":[{"id":"s-1","displayName":"worker on %s","projectId":"p-1"}]}`, h.id)
		case r.Method+" "+r.URL.Path == "GET /api/v1/sessions/s-1":
			_, _ = fmt.Fprintf(w, `{"session":{"id":"s-1","displayName":"worker on %s","projectId":"p-1"}}`, h.id)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHost) apiCalls() []fakeHostCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]fakeHostCall{}, h.calls...)
}

func (h *fakeHost) forget() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = nil
}

func (h *fakeHost) entry(label string) knownHost {
	return knownHost{HostID: h.id, Label: label, URL: h.srv.URL, Token: h.token}
}

// fakeDirectory serves a stale list first and the current one on refresh,
// the way a saved directory entry lags behind what its source lists.
type fakeDirectory struct {
	mu    sync.Mutex
	stale []knownHost
	fresh []knownHost
	reads int
}

func (d *fakeDirectory) hosts(refresh bool) ([]knownHost, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	if !refresh && d.stale != nil {
		return d.stale, nil
	}
	return d.fresh, nil
}

func hostDeps(d *fakeDirectory) Deps {
	deps := offlineDeps()
	deps.KnownHosts = d.hosts
	return deps
}

// threeHosts registers three machines whose names collide ("build" and
// "Build") and that each hold the same local project p-1 and session s-1.
func threeHosts(t *testing.T) (*fakeDirectory, *fakeHost, *fakeHost, *fakeHost) {
	t.Helper()
	setConfigEnv(t)
	a := newFakeHost(t, "h_a", "tok-a")
	b := newFakeHost(t, "h_b", "tok-b")
	c := newFakeHost(t, "h_c", "tok-c")
	return &fakeDirectory{fresh: []knownHost{a.entry("build"), b.entry("Build"), c.entry("mac")}}, a, b, c
}

func assertNoContact(t *testing.T, hosts ...*fakeHost) {
	t.Helper()
	for _, h := range hosts {
		if h.probes.Load() != 0 || len(h.apiCalls()) != 0 {
			t.Fatalf("%s was contacted: %d identity probes, calls %+v", h.id, h.probes.Load(), h.apiCalls())
		}
	}
}

func TestHostFlagReadsFromTheNamedMachine(t *testing.T) {
	d, a, b, c := threeHosts(t)

	_, _, err := executeCLI(t, hostDeps(d), "session", "get", "s-1", "--host", "build", "--json")
	if err == nil || !strings.Contains(err.Error(), `2 machines are named "build"; pass its ID`) {
		t.Fatalf("err = %v, want the ambiguous-name error", err)
	}
	assertNoContact(t, a, b, c)

	for _, tc := range []struct {
		name, host string
		target     *fakeHost
		others     []*fakeHost
	}{
		{"by ID", "h_b", b, []*fakeHost{a, c}},
		{"by name", "mac", c, []*fakeHost{a, b}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, h := range []*fakeHost{a, b, c} {
				h.forget()
			}
			out, _, err := executeCLI(t, hostDeps(d), "session", "get", "s-1", "--host", tc.host, "--json")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, `"displayName": "worker on `+tc.target.id+`"`) {
				t.Fatalf("output %q is not the session held by %s", out, tc.target.id)
			}
			want := fakeHostCall{"GET", "/api/v1/sessions/s-1", "Bearer " + tc.target.token, tc.target.id}
			if got := tc.target.apiCalls(); len(got) != 1 || got[0] != want {
				t.Fatalf("calls on %s = %+v, want exactly %+v", tc.target.id, got, want)
			}
			for _, other := range tc.others {
				if n := len(other.apiCalls()); n != 0 {
					t.Fatalf("%s received %d calls", other.id, n)
				}
			}
		})
	}

	out, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "h_c", "--json")
	if err != nil || !strings.Contains(out, `"id": "p-1"`) {
		t.Fatalf("project ls: output %q, err = %v", out, err)
	}
	if got := c.apiCalls(); got[len(got)-1] != (fakeHostCall{"GET", "/api/v1/projects", "Bearer tok-c", "h_c"}) {
		t.Fatalf("last call on h_c = %+v", got[len(got)-1])
	}
	out, _, err = executeCLI(t, hostDeps(d), "project", "get", "p-1", "--host", "h_a", "--json")
	if err != nil || !strings.Contains(out, `"name": "demo"`) {
		t.Fatalf("project get: output %q, err = %v", out, err)
	}
	if got := a.apiCalls(); len(got) != 1 || got[0] != (fakeHostCall{"GET", "/api/v1/projects/p-1", "Bearer tok-a", "h_a"}) {
		t.Fatalf("calls on h_a = %+v", got)
	}
}

func TestHostFlagHealsAStaleDirectoryEntryOnce(t *testing.T) {
	setConfigEnv(t)
	b := newFakeHost(t, "h_b", "tok-new")
	other := newFakeHost(t, "h_other", "tok-new")
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	current := b.entry("box")
	for name, stale := range map[string]knownHost{
		"token rotated":           {HostID: "h_b", Label: "box", URL: b.srv.URL, Token: "tok-old"},
		"another machine answers": {HostID: "h_b", Label: "box", URL: other.srv.URL, Token: "tok-new"},
		"address stopped working": {HostID: "h_b", Label: "box", URL: gone.URL, Token: "tok-new"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &fakeDirectory{stale: []knownHost{stale}, fresh: []knownHost{current}}
			out, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "box", "--json")
			if err != nil || !strings.Contains(out, `"id": "p-1"`) {
				t.Fatalf("output %q, err = %v", out, err)
			}
			if got := b.apiCalls(); got[len(got)-1] != (fakeHostCall{"GET", "/api/v1/projects", "Bearer tok-new", "h_b"}) {
				t.Fatalf("last call = %+v, want the listed token on the expected machine", got[len(got)-1])
			}
			if n := len(other.apiCalls()); n != 0 {
				t.Fatalf("another machine received %d calls", n)
			}
		})
	}
}

func TestHostFlagStaysOnTheMachineTheNameFirstMatched(t *testing.T) {
	setConfigEnv(t)
	moved := newFakeHost(t, "h_a", "tok-a")
	moved.misdirect.Store(true)
	other := newFakeHost(t, "h_b", "tok-b")
	d := &fakeDirectory{stale: []knownHost{moved.entry("build")}, fresh: []knownHost{other.entry("build")}}
	_, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "build", "--json")
	if err == nil || len(other.apiCalls()) != 0 {
		t.Fatalf("err = %v, calls to the other machine = %d; want an error and none", err, len(other.apiCalls()))
	}
}

func TestHostFlagChecksTheMachineBeforeEveryCall(t *testing.T) {
	h := newFakeHost(t, "h_b", "tok")
	c := &commandContext{deps: offlineDeps().withDefaults()}
	host := h.entry("box")
	resp, err := c.callHost(context.Background(), host, http.MethodGet, "/api/v1/projects", nil, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	h.identity.Store("h_other")
	if _, err := c.callHost(context.Background(), host, http.MethodGet, "/api/v1/projects", nil, nil, time.Second); err == nil || len(h.apiCalls()) != 1 {
		t.Fatalf("err = %v, calls after the address moved = %d; want an error and no new one", err, len(h.apiCalls()))
	}
}

func TestHostFlagMatchesOnlyThePinnedMachineAfterward(t *testing.T) {
	b := newFakeHost(t, "h_b", "tok-b")
	c := &commandContext{deps: hostDeps(&fakeDirectory{fresh: []knownHost{b.entry("h_a")}}), host: "build", hostID: "h_a"}
	if host, err := c.resolveHost(false); err == nil {
		t.Fatalf("resolved %s by its label, want only the pinned h_a", host.HostID)
	}
}

func TestHostFlagNamesOneMachine(t *testing.T) {
	setConfigEnv(t)
	offline := newFakeHost(t, "h_1", "tok")
	offline.offline.Store(true)
	for _, tc := range []struct {
		name  string
		hosts []knownHost
		host  string
		want  string
	}{
		{"two with the name", []knownHost{{HostID: "h_1", Label: "box", URL: "https://a"}, {HostID: "h_2", Label: "Box", URL: "https://b"}}, "box", `2 machines are named "box"; pass its ID`},
		{"no such machine", []knownHost{{HostID: "h_1", Label: "box", URL: "https://a"}}, "desk", `no machine named "desk"`},
		{"no address yet", []knownHost{{HostID: "h_1", Label: "box"}}, "box", "box has no address yet"},
		{"machine offline", []knownHost{offline.entry("box")}, "box", "box is offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := executeCLI(t, hostDeps(&fakeDirectory{fresh: tc.hosts}), "project", "ls", "--host", tc.host, "--json")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if offline.probes.Load() != 1 || len(offline.apiCalls()) != 0 {
		t.Fatalf("offline machine: %d identity probes, calls %+v; want one probe, no call and no retry", offline.probes.Load(), offline.apiCalls())
	}
	_, _, err := executeCLI(t, offlineDeps(), "project", "ls", "--host", "box", "--json")
	if err == nil || !strings.Contains(err.Error(), `no machine named "box"`) {
		t.Fatalf("with no directory: err = %v, want the unknown-machine error", err)
	}
}

func TestHostFlagMustNameAMachine(t *testing.T) {
	_, a, b, c := threeHosts(t)
	_, _, err := executeCLI(t, offlineDeps(), "project", "ls", "--host", " ")
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--host is empty") {
		t.Fatalf("err = %v (exit %d), want the empty --host usage error", err, ExitCode(err))
	}
	assertNoContact(t, a, b, c)
}

func TestHostFlagFailsClosedWhenUnauthorized(t *testing.T) {
	d, a, b, c := threeHosts(t)
	b.refuse.Store(true)
	_, _, err := executeCLI(t, hostDeps(d), "session", "get", "s-1", "--host", "h_b", "--json")
	var responseErr apiResponseError
	if !errors.As(err, &responseErr) || responseErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v, want the daemon's 401", err)
	}
	if got := b.apiCalls(); len(got) != 1 {
		t.Fatalf("calls = %+v, want exactly one: a refused read is not repeated", got)
	}
	if n := len(a.apiCalls()) + len(c.apiCalls()); n != 0 {
		t.Fatalf("%d calls reached another machine", n)
	}
	if reads := d.reads; reads != 2 {
		t.Fatalf("directory reads = %d, want the first read and one refresh", reads)
	}
}

func TestHostFlagFailsClosedOnAStaleEntry(t *testing.T) {
	setConfigEnv(t)
	impostor := newFakeHost(t, "h_other", "tok-b")
	a := newFakeHost(t, "h_a", "tok-a")
	d := &fakeDirectory{fresh: []knownHost{{HostID: "h_b", Label: "box", URL: impostor.srv.URL, Token: "tok-b"}, a.entry("build")}}
	_, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "box", "--json")
	if err == nil || !strings.Contains(err.Error(), "box's address now reaches another machine") {
		t.Fatalf("err = %v, want the other-machine error", err)
	}
	if n := len(impostor.apiCalls()); n != 0 {
		t.Fatalf("the address reached by mistake received %d calls", n)
	}
	if n := len(a.apiCalls()); n != 0 {
		t.Fatalf("%d calls fell back to another machine", n)
	}
}

func TestHostFlagIsNotAvailableOnChangingCommands(t *testing.T) {
	_, a, b, c := threeHosts(t)
	for _, args := range [][]string{
		{"send", "--session", "s-1", "--message", "hi", "--host", "h_b"},
		{"spawn", "--name", "w", "--prompt", "fix it", "--host", "h_b"},
		{"session", "kill", "s-1", "--host", "h_b"},
		{"session", "rename", "s-1", "x", "--host", "h_b"},
		{"project", "rm", "p-1", "--host", "h_b"},
		{"remote-host", "disable", "--host", "h_b"},
	} {
		_, _, err := executeCLI(t, offlineDeps(), args...)
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), "unknown flag: --host") {
			t.Fatalf("%v: err = %v (exit %d), want the usage error", args, err, ExitCode(err))
		}
	}
	assertNoContact(t, a, b, c)

	routing := &commandContext{deps: offlineDeps().withDefaults(), host: "h_b"}
	if err := routing.doJSON(context.Background(), http.MethodPost, "sessions/s-1/kill", struct{}{}, nil); !errors.Is(err, errHostReadOnly) {
		t.Fatalf("err = %v, want %v", err, errHostReadOnly)
	}
	assertNoContact(t, a, b, c)
}

func TestReadsWithoutHostStayLocal(t *testing.T) {
	d, a, b, c := threeHosts(t)
	cfg := setConfigEnv(t)
	var localAPICalls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			localAPICalls.Add(1)
		}
		if r.URL.Path == "/api/v1/projects" {
			_, _ = io.WriteString(w, `{"projects":[{"id":"local-1","name":"local only"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(local.Close)
	writeRunFileFor(t, cfg, local)

	out, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--json")
	if err != nil || !strings.Contains(out, "local only") || localAPICalls.Load() != 1 {
		t.Fatalf("local read: output %q, err = %v, local API calls = %d", out, err, localAPICalls.Load())
	}
	assertNoContact(t, a, b, c)

	localAPICalls.Store(0)
	out, _, err = executeCLI(t, hostDeps(d), "project", "ls", "--host", "h_b", "--json")
	if err != nil || !strings.Contains(out, `"id": "p-1"`) || strings.Contains(out, "local only") || localAPICalls.Load() != 0 {
		t.Fatalf("host read: output %q, err = %v, local API calls = %d", out, err, localAPICalls.Load())
	}
	if got := b.apiCalls(); len(got) != 1 {
		t.Fatalf("calls on h_b = %+v, want exactly one", got)
	}
}

func TestHostFlagKeepsEveryReadOfACommandOnTheMachine(t *testing.T) {
	d, a, b, c := threeHosts(t)
	out, _, err := executeCLI(t, hostDeps(d), "session", "ls", "--host", "h_b", "--json")
	if err != nil || !strings.Contains(out, `"id": "s-1"`) {
		t.Fatalf("output %q, err = %v", out, err)
	}
	calls := b.apiCalls()
	if len(calls) < 2 {
		t.Fatalf("calls on h_b = %+v, want the session list and its follow-up reads", calls)
	}
	for _, call := range calls {
		if call.method != "GET" || call.auth != "Bearer tok-b" || call.expectedHost != "h_b" {
			t.Fatalf("call = %+v, want a read with this machine's token and ID", call)
		}
	}
	if b.probes.Load() != int32(len(calls)) {
		t.Fatalf("%d identity probes for %d calls; want the machine checked before every call", b.probes.Load(), len(calls))
	}
	if n := len(a.apiCalls()) + len(c.apiCalls()); n != 0 {
		t.Fatalf("%d calls reached another machine", n)
	}
}

func TestHostsListsMachines(t *testing.T) {
	setConfigEnv(t)
	online := newFakeHost(t, "h_a", "tok-a")
	offline := newFakeHost(t, "h_b", "tok-b")
	offline.offline.Store(true)
	d := &fakeDirectory{fresh: []knownHost{online.entry("build"), offline.entry("mac"), {HostID: "h_c", Label: "vm"}}}
	out, _, err := executeCLI(t, hostDeps(d), "hosts")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"build", "h_a", "online", "mac", "h_b", "offline", "vm", "h_c"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q missing %q", out, want)
		}
	}
	out, _, err = executeCLI(t, hostDeps(d), "hosts", "--json")
	for _, want := range []string{`"name": "build"`, `"hostId": "h_a"`, `"online": true`, `"online": false`, `"url": ""`} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("json output %q missing %q (err = %v)", out, want, err)
		}
	}
	if strings.Contains(out, "tok-") {
		t.Fatalf("output %q prints a token", out)
	}
}

func writeHostsFile(t *testing.T, cfg testConfig, body string, mode fs.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.dataDir, "cli-hosts.json")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// loopbackOnly refuses any request that would leave this machine.
type loopbackOnly struct{ http.RoundTripper }

func (l loopbackOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	ip := net.ParseIP(r.URL.Hostname())
	if r.URL.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("test request would leave this machine: %s", r.URL)
	}
	return l.RoundTripper.RoundTrip(r)
}

func offlineDeps() Deps {
	return Deps{HTTPClient: &http.Client{Transport: loopbackOnly{http.DefaultTransport}}}
}

func TestHostsFileIsTheDirectory(t *testing.T) {
	cfg := setConfigEnv(t)
	a := newFakeHost(t, "h_a", "")
	b := newFakeHost(t, "h_b", "")
	writeHostsFile(t, cfg, `{"hosts":[{"hostId":"h_a","label":"build","url":"`+a.srv.URL+`"},{"hostId":"h_b","label":"Build","url":"`+b.srv.URL+`"}]}`, 0o600)

	out, _, err := executeCLI(t, offlineDeps(), "session", "get", "s-1", "--host", "h_b", "--json")
	if err != nil || !strings.Contains(out, "worker on h_b") {
		t.Fatalf("output %q, err = %v", out, err)
	}
	if got := b.apiCalls(); len(got) != 1 || got[0] != (fakeHostCall{"GET", "/api/v1/sessions/s-1", "", "h_b"}) {
		t.Fatalf("calls on h_b = %+v, want one read naming the host and carrying no credential", got)
	}
	if n := len(a.apiCalls()); n != 0 {
		t.Fatalf("%d calls reached another machine", n)
	}
	out, _, err = executeCLI(t, offlineDeps(), "hosts")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"build", "h_a", "Build", "h_b", "online"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q missing %q", out, want)
		}
	}
}

func TestHostsFileFailsClosed(t *testing.T) {
	cfg := setConfigEnv(t)
	hosts := offlineDeps().withDefaults().KnownHosts
	if got, err := hosts(false); err != nil || len(got) != 0 {
		t.Fatalf("without a file: hosts = %+v, err = %v; want none and no error", got, err)
	}
	for _, tc := range []struct {
		name string
		body string
		mode fs.FileMode
		want string
	}{
		{"not JSON", `{`, 0o600, "cli-hosts.json"},
		{"unknown field", `{"hosts":[{"hostId":"h_a","tokn":"x"}]}`, 0o600, "tokn"},
		{"data after the list", `{"hosts":[]} {}`, 0o600, "after the host list"},
		{"no host id", `{"hosts":[{"label":"build"}]}`, 0o600, "needs a hostId"},
		{"repeated host id", `{"hosts":[{"hostId":"h_a"},{"hostId":"h_a"}]}`, 0o600, `repeats hostId "h_a"`},
		{"plain HTTP beyond loopback", `{"hosts":[{"hostId":"h_a","url":"http://192.168.1.10:3001"}]}`, 0o600, "unusable url"},
		{"credentials in the URL", `{"hosts":[{"hostId":"h_a","url":"https://user:pw@example.com"}]}`, 0o600, "unusable url"},
		{"token other users can read", `{"hosts":[{"hostId":"h_a","url":"https://example.com","token":"t"}]}`, 0o644, "chmod 600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeHostsFile(t, cfg, tc.body, tc.mode)
			if _, err := hosts(false); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name the file and mention %q", err, tc.want)
			}
		})
	}

	writeHostsFile(t, cfg, `{"hosts":[`, 0o600)
	_, _, err := executeCLI(t, offlineDeps(), "project", "ls", "--host", "h_a", "--json")
	if err == nil || !strings.Contains(err.Error(), "cli-hosts.json") {
		t.Fatalf("read with a bad directory: err = %v, want it refused before any call", err)
	}
	_, _, err = executeCLI(t, offlineDeps(), "hosts")
	if err == nil || !strings.Contains(err.Error(), "cli-hosts.json") {
		t.Fatalf("ao hosts with a bad directory: err = %v, want it refused", err)
	}

	writeHostsFile(t, cfg, `{"hosts":[{"hostId":"h_a","url":"https://example.com","token":"t"},{"hostId":"h_b","label":"vm","url":"http://[::1]:3001"}]}`, 0o600)
	if got, err := hosts(false); err != nil || len(got) != 2 {
		t.Fatalf("valid file: hosts = %+v, err = %v", got, err)
	}
}

func TestHostFlagPinsAddresslessMachineBeforeRefresh(t *testing.T) {
	d, a, b, c := threeHosts(t)
	first := a.entry("build")
	first.URL = ""
	d.stale = []knownHost{first}
	d.fresh = []knownHost{b.entry("build")}

	_, _, err := executeCLI(t, hostDeps(d), "session", "get", "s-1", "--host", "build", "--json")
	if err == nil || d.reads != 2 {
		t.Fatalf("err = %v, directory reads = %d; want rejection after one refresh", err, d.reads)
	}
	assertNoContact(t, a, b, c)
}

func TestHostFlagRejectsDuplicateMachineIDs(t *testing.T) {
	for _, selector := range []string{"h_a", "box"} {
		t.Run(selector, func(t *testing.T) {
			d, a, b, c := threeHosts(t)
			duplicate := b.entry("other")
			duplicate.HostID = a.id
			d.fresh = []knownHost{a.entry("box"), duplicate, c.entry("mac")}

			_, _, err := executeCLI(t, hostDeps(d), "session", "get", "s-1", "--host", selector, "--json")
			if err == nil || !strings.Contains(err.Error(), "duplicate host ID") {
				t.Fatalf("err = %v, want duplicate host ID error", err)
			}
			assertNoContact(t, a, b, c)
		})
	}
}
