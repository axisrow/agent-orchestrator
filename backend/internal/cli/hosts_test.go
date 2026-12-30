package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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

type fakeHostCall struct{ method, path, expectedHost string }

// fakeHost answers like a daemon's loopback listener at the local end of a
// tunnel: the identity probe is open, nothing carries a credential, and every
// other route must name this host as the one the caller expects.
type fakeHost struct {
	id          string
	srv         *httptest.Server
	mu          sync.Mutex
	calls       []fakeHostCall
	probes      atomic.Int32
	identity    atomic.Value
	apiVer      atomic.Int32
	probeStatus atomic.Int32
	refuse      atomic.Bool
	misdirect   atomic.Bool
}

func newFakeHost(t *testing.T, id string) *fakeHost {
	t.Helper()
	h := &fakeHost{id: id}
	h.identity.Store(id)
	h.apiVer.Store(1)
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("%s: a credential reached the machine", id)
		}
		if r.Method+" "+r.URL.Path == "GET /api/v1/identity" {
			h.probes.Add(1)
			if status := int(h.probeStatus.Load()); status != 0 {
				w.WriteHeader(status)
				return
			}
			_, _ = fmt.Fprintf(w, `{"hostId":%q,"apiVersion":%d}`, h.identity.Load(), h.apiVer.Load())
			return
		}
		h.mu.Lock()
		h.calls = append(h.calls, fakeHostCall{r.Method, r.URL.Path, r.Header.Get("X-AO-Expected-Host-ID")})
		h.mu.Unlock()
		switch {
		case h.misdirect.Load() || r.Header.Get("X-AO-Expected-Host-ID") != h.id:
			w.WriteHeader(http.StatusMisdirectedRequest)
		case h.refuse.Load():
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method+" "+r.URL.Path == "GET /api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":"p-1","name":"demo"}]}`)
		case r.Method+" "+r.URL.Path == "GET /api/v1/sessions":
			_, _ = fmt.Fprintf(w, `{"sessions":[{"id":"s-1","displayName":"worker on %s","projectId":"p-1"}]}`, h.id)
		case r.Method+" "+r.URL.Path == "GET /api/v1/sessions/s-1":
			_, _ = fmt.Fprintf(w, `{"session":{"id":"s-1","displayName":"worker on %s","projectId":"p-1"}}`, h.id)
		case r.Method+" "+r.URL.Path == "GET /api/v1/projects/p-1":
			_, _ = io.WriteString(w, `{"project":{"id":"p-1","name":"demo"}}`)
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
	return knownHost{HostID: h.id, Label: label, URL: h.srv.URL}
}

// fakeDirectory serves a stale list first and the current one on refresh,
// the way a saved entry lags behind what its source lists.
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
	a := newFakeHost(t, "h_a")
	b := newFakeHost(t, "h_b")
	c := newFakeHost(t, "h_c")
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

func writeHostsFile(t *testing.T, cfg testConfig, body string) string {
	t.Helper()
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.dataDir, "cli-hosts.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHostFlagReadsFromTheNamedMachine(t *testing.T) {
	d, a, b, c := threeHosts(t)

	_, _, err := executeCLI(t, hostDeps(d), "session", "get", "s-1", "--host", "build", "--json")
	if err == nil || !strings.Contains(err.Error(), `2 machines share that name; pass its ID`) {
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
			want := fakeHostCall{"GET", "/api/v1/sessions/s-1", tc.target.id}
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
	if got := c.apiCalls(); got[len(got)-1] != (fakeHostCall{"GET", "/api/v1/projects", "h_c"}) {
		t.Fatalf("last call on h_c = %+v", got[len(got)-1])
	}
	out, _, err = executeCLI(t, hostDeps(d), "project", "get", "p-1", "--host", "h_a", "--json")
	if err != nil || !strings.Contains(out, `"name": "demo"`) {
		t.Fatalf("project get: output %q, err = %v", out, err)
	}
	if got := a.apiCalls(); len(got) != 1 || got[0] != (fakeHostCall{"GET", "/api/v1/projects/p-1", "h_a"}) {
		t.Fatalf("calls on h_a = %+v", got)
	}
}

func TestHostFlagHealsAStaleEntryOnce(t *testing.T) {
	setConfigEnv(t)
	b := newFakeHost(t, "h_b")
	other := newFakeHost(t, "h_other")
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	current := b.entry("box")
	for name, stale := range map[string]knownHost{
		"another machine answers": {HostID: "h_b", Label: "box", URL: other.srv.URL},
		"address stopped working": {HostID: "h_b", Label: "box", URL: gone.URL},
	} {
		t.Run(name, func(t *testing.T) {
			b.forget()
			d := &fakeDirectory{stale: []knownHost{stale}, fresh: []knownHost{current}}
			out, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "box", "--json")
			if err != nil || !strings.Contains(out, `"id": "p-1"`) {
				t.Fatalf("output %q, err = %v", out, err)
			}
			if got := b.apiCalls(); len(got) != 1 || got[0] != (fakeHostCall{"GET", "/api/v1/projects", "h_b"}) {
				t.Fatalf("calls = %+v, want exactly one read on the expected machine", got)
			}
			if n := len(other.apiCalls()); n != 0 {
				t.Fatalf("another machine received %d calls", n)
			}
		})
	}
}

func TestHostFlagStaysOnTheMachineTheNameFirstMatched(t *testing.T) {
	setConfigEnv(t)
	moved := newFakeHost(t, "h_a")
	moved.misdirect.Store(true)
	other := newFakeHost(t, "h_b")
	d := &fakeDirectory{stale: []knownHost{moved.entry("build")}, fresh: []knownHost{other.entry("build")}}
	_, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "build", "--json")
	if err == nil || len(other.apiCalls()) != 0 {
		t.Fatalf("err = %v, calls to the other machine = %d; want an error and none", err, len(other.apiCalls()))
	}
}

func TestHostFlagChecksTheMachineBeforeEveryCall(t *testing.T) {
	h := newFakeHost(t, "h_b")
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
	b := newFakeHost(t, "h_b")
	c := &commandContext{deps: hostDeps(&fakeDirectory{fresh: []knownHost{b.entry("h_a")}}), host: "build", hostID: "h_a"}
	if host, err := c.resolveHost(false); err == nil {
		t.Fatalf("resolved %s by its label, want only the pinned h_a", host.HostID)
	}
}

func TestHostFlagNamesOneMachine(t *testing.T) {
	setConfigEnv(t)
	offline := newFakeHost(t, "h_1")
	offline.probeStatus.Store(530)
	for _, tc := range []struct {
		name  string
		hosts []knownHost
		host  string
		want  string
	}{
		{"two with the name", []knownHost{{HostID: "h_1", Label: "box", URL: "http://127.0.0.1:1"}, {HostID: "h_2", Label: "Box", URL: "http://127.0.0.1:2"}}, "box", `2 machines share that name; pass its ID`},
		{"no such machine", []knownHost{{HostID: "h_1", Label: "box", URL: "http://127.0.0.1:1"}}, "desk", `no machine has that name or ID`},
		{"no address yet", []knownHost{{HostID: "h_1", Label: "box"}}, "box", "that machine has no address yet"},
		{"machine offline", []knownHost{offline.entry("box")}, "box", "that machine is offline"},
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
	if err == nil || !strings.Contains(err.Error(), `no machine has that name or ID`) {
		t.Fatalf("with no host list: err = %v, want the unknown-machine error", err)
	}
}

func TestHostFlagNamesAnUnansweredAddress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int32
		apiVer int32
		want   string
	}{
		{"bad gateway", http.StatusBadGateway, 1, "cannot reach that machine: the address did not answer; nothing was sent"},
		{"service unavailable", http.StatusServiceUnavailable, 1, "cannot reach that machine: the address did not answer; nothing was sent"},
		{"tunnel reports it down", 530, 1, "that machine is offline"},
		{"other API version", 0, 2, "that machine runs an AO version this ao cannot talk to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t, "h_1")
			h.probeStatus.Store(tc.status)
			h.apiVer.Store(tc.apiVer)
			setConfigEnv(t)
			_, _, err := executeCLI(t, hostDeps(&fakeDirectory{fresh: []knownHost{h.entry("box")}}), "project", "ls", "--host", "box", "--json")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "another machine") {
				t.Fatalf("err = %v, want %q and never the other-machine error", err, tc.want)
			}
			if len(h.apiCalls()) != 0 {
				t.Fatalf("calls = %+v, want none", h.apiCalls())
			}
		})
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
		t.Fatalf("host list reads = %d, want the first read and one refresh", reads)
	}
}

func TestHostFlagFailsClosedOnAStaleEntry(t *testing.T) {
	setConfigEnv(t)
	impostor := newFakeHost(t, "h_other")
	a := newFakeHost(t, "h_a")
	d := &fakeDirectory{fresh: []knownHost{{HostID: "h_b", Label: "box", URL: impostor.srv.URL}, a.entry("build")}}
	_, _, err := executeCLI(t, hostDeps(d), "project", "ls", "--host", "box", "--json")
	if err == nil || !strings.Contains(err.Error(), "that machine's address now reaches another machine") {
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
		if call.method != "GET" || call.expectedHost != "h_b" {
			t.Fatalf("call = %+v, want a read naming this machine", call)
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
	online := newFakeHost(t, "h_a")
	offline := newFakeHost(t, "h_b")
	offline.probeStatus.Store(530)
	nameless := newFakeHost(t, "h_c")
	incompatible := newFakeHost(t, "h_d")
	incompatible.apiVer.Store(2)
	moved := newFakeHost(t, "h_other")
	d := &fakeDirectory{fresh: []knownHost{
		online.entry("build"), offline.entry("mac"), nameless.entry(""), {HostID: "h_e", Label: "vm"},
		incompatible.entry("dev"), {HostID: "h_f", Label: "stale", URL: moved.srv.URL},
	}}
	out, _, err := executeCLI(t, hostDeps(d), "hosts")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		for _, id := range []string{"h_a", "h_b", "h_c", "h_d", "h_e", "h_f"} {
			if strings.Contains(line, id) {
				rows[id] = line
			}
		}
	}
	for id, want := range map[string]string{"h_a": "online", "h_b": "offline", "h_d": "incompatible", "h_e": "no address", "h_f": "other machine"} {
		if !strings.Contains(rows[id], want) {
			t.Fatalf("row %s = %q, want status %q in:\n%s", id, rows[id], want, out)
		}
	}
	if !strings.HasPrefix(rows["h_c"], "h_c") {
		t.Fatalf("a machine without a label prints an empty name: %q", rows["h_c"])
	}

	out, _, err = executeCLI(t, hostDeps(d), "hosts", "--json")
	for _, want := range []string{`"name": "build"`, `"hostId": "h_a"`, `"online": true`, `"online": false`, `"url": ""`} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("json output %q missing %q (err = %v)", out, want, err)
		}
	}
}

func TestHostsFileListsMachines(t *testing.T) {
	cfg := setConfigEnv(t)
	a := newFakeHost(t, "h_a")
	b := newFakeHost(t, "h_b")
	writeHostsFile(t, cfg, `{"hosts":[{"hostId":"h_a","label":"build","url":"`+a.srv.URL+`"},{"hostId":"h_b","label":"Build","url":"`+b.srv.URL+`"}]}`)

	out, _, err := executeCLI(t, offlineDeps(), "session", "get", "s-1", "--host", "h_b", "--json")
	if err != nil || !strings.Contains(out, "worker on h_b") {
		t.Fatalf("output %q, err = %v", out, err)
	}
	if got := b.apiCalls(); len(got) != 1 || got[0] != (fakeHostCall{"GET", "/api/v1/sessions/s-1", "h_b"}) {
		t.Fatalf("calls on h_b = %+v, want one read naming the host", got)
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
	for _, tc := range []struct{ name, body, want string }{
		{"not JSON", `{`, "cli-hosts.json"},
		{"a token", `{"hosts":[{"hostId":"h_a","token":"t"}]}`, "an unknown field"},
		{"unknown field", `{"hosts":[{"hostId":"h_a","tokn":"x"}]}`, "an unknown field"},
		{"data after the list", `{"hosts":[]} {}`, "after the host list"},
		{"no host id", `{"hosts":[{"label":"build"}]}`, "needs a hostId"},
		{"repeated host id", `{"hosts":[{"hostId":"h_a"},{"hostId":"h_a"}]}`, "repeats an earlier hostId"},
		{"plain HTTP beyond loopback", `{"hosts":[{"hostId":"h_a","url":"http://192.168.1.10:3001"}]}`, "the local end of a tunnel you already run"},
		{"https", `{"hosts":[{"hostId":"h_a","url":"https://example.com"}]}`, "the local end of a tunnel you already run"},
		{"credentials in the URL", `{"hosts":[{"hostId":"h_a","url":"http://user:pw@127.0.0.1:3001"}]}`, "the local end of a tunnel you already run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeHostsFile(t, cfg, tc.body)
			if _, err := hosts(false); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name the file and mention %q", err, tc.want)
			}
		})
	}

	writeHostsFile(t, cfg, `{"hosts":[`)
	_, _, err := executeCLI(t, offlineDeps(), "project", "ls", "--host", "h_a", "--json")
	if err == nil || !strings.Contains(err.Error(), "cli-hosts.json") {
		t.Fatalf("read with a bad host list: err = %v, want it refused before any call", err)
	}
	_, _, err = executeCLI(t, offlineDeps(), "hosts")
	if err == nil || !strings.Contains(err.Error(), "cli-hosts.json") {
		t.Fatalf("ao hosts with a bad host list: err = %v, want it refused", err)
	}

	writeHostsFile(t, cfg, `{"hosts":[{"hostId":"h_a","url":"http://[::1]:3001"},{"hostId":"h_b","label":"vm","url":"http://localhost:3001"}]}`)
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
			if err == nil || !strings.Contains(err.Error(), "hostId is listed twice") {
				t.Fatalf("err = %v, want duplicate host ID error", err)
			}
			assertNoContact(t, a, b, c)
		})
	}
}

// Neither the host list nor --host is validated as display text, so no
// diagnostic may echo either.
func TestDiagnosticsDoNotEchoInput(t *testing.T) {
	const sentinel = "Zz7-sentinel-not-for-output-9qX"
	cfg := setConfigEnv(t)
	for name, body := range map[string]string{
		"rejected address": `{"hosts":[{"hostId":"h_a","url":"http://10.0.0.1:3001/` + sentinel + `"}]}`,
		"unknown field":    `{"hosts":[{"hostId":"h_a","` + sentinel + `":"x"}]}`,
		"repeated host id": `{"hosts":[{"hostId":"` + sentinel + `"},{"hostId":"` + sentinel + `"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			writeHostsFile(t, cfg, body)
			out, errOut, err := executeCLI(t, offlineDeps(), "hosts")
			assertNoEcho(t, sentinel, err, out, errOut)
		})
	}

	offline := newFakeHost(t, "h_1")
	offline.probeStatus.Store(530)
	incompatible := newFakeHost(t, "h_2")
	incompatible.apiVer.Store(2)
	impostor := newFakeHost(t, "h_other")
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-AO-Expected-Host-ID") == "" {
			_, _ = fmt.Fprintf(w, `{"hostId":"h_5","apiVersion":1}`)
			return
		}
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	t.Cleanup(drop.Close)

	for name, entry := range map[string]knownHost{
		"offline":                offline.entry(sentinel),
		"incompatible":           incompatible.entry(sentinel),
		"another machine":        {HostID: "h_3", Label: sentinel, URL: impostor.srv.URL},
		"address did not answer": {HostID: "h_4", Label: sentinel, URL: gone.URL + "/x?" + sentinel},
		"read was dropped":       {HostID: "h_5", Label: sentinel, URL: drop.URL + "/x?" + sentinel},
	} {
		t.Run(name, func(t *testing.T) {
			out, errOut, err := executeCLI(t, hostDeps(&fakeDirectory{fresh: []knownHost{entry}}), "project", "ls", "--host", sentinel, "--json")
			assertNoEcho(t, sentinel, err, out, errOut)
		})
	}

	twice := &fakeDirectory{fresh: []knownHost{{HostID: "h_1", Label: sentinel}, {HostID: "h_2", Label: sentinel}}}
	out, errOut, err := executeCLI(t, hostDeps(twice), "project", "ls", "--host", sentinel, "--json")
	assertNoEcho(t, sentinel, err, out, errOut)

	_, a, b, c := threeHosts(t)
	out, errOut, err = executeCLI(t, hostDeps(&fakeDirectory{fresh: []knownHost{a.entry("build"), b.entry("Build"), c.entry("mac")}}), "project", "ls", "--host", sentinel, "--json")
	assertNoEcho(t, sentinel, err, out, errOut)
	assertNoContact(t, a, b, c)
}

func assertNoEcho(t *testing.T, sentinel string, err error, outs ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error")
	}
	for _, text := range append([]string{err.Error()}, outs...) {
		if strings.Contains(text, sentinel) {
			t.Fatal("a diagnostic echoes its input")
		}
	}
}
