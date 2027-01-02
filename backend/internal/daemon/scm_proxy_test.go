package daemon

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeScmProxySource serves a canned ScmProxyURL value.
type fakeScmProxySource struct{ url string }

func (f fakeScmProxySource) ScmProxyURL(context.Context) string { return f.url }

// clearProxyEnv removes proxy variables so ProxyFromEnvironment resolves to
// direct dialing regardless of the machine the suite runs on.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

// An explicit SCM proxy setting routes the request through that proxy: the
// proxy host sees the request, the target never does directly.
func TestSCMHTTPClient_ExplicitSettingDialsThroughProxy(t *testing.T) {
	clearProxyEnv(t)

	var proxyGot string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyGot = r.Host
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "via-proxy")
	}))
	defer proxy.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("target must not be contacted directly when a proxy is set")
		w.WriteHeader(http.StatusTeapot)
	}))
	defer target.Close()

	client := newSCMHTTPClient(fakeScmProxySource{url: proxy.URL}, slog.Default())
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("request through proxy: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "via-proxy" {
		t.Fatalf("status=%d body=%q, want 200 via-proxy", resp.StatusCode, body)
	}
	if proxyGot == "" || !strings.HasPrefix(proxyGot, "127.0.0.1") {
		t.Fatalf("proxy handler saw Host=%q, want the target host routed through the proxy", proxyGot)
	}
}

// An empty setting keeps the standard behavior: direct dialing (with a clean
// environment) and no proxy round-trip.
func TestSCMHTTPClient_EmptySettingDialsDirect(t *testing.T) {
	clearProxyEnv(t)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("proxy must not be consulted when the setting is empty")
		w.WriteHeader(http.StatusTeapot)
	}))
	defer proxy.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("direct request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}
}

// mutableScmProxySource lets a test flip the setting under a live client, the
// way a settings write does in the running daemon.
type mutableScmProxySource struct {
	mu  sync.Mutex
	url string
}

func (m *mutableScmProxySource) ScmProxyURL(context.Context) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.url
}

func (m *mutableScmProxySource) set(url string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.url = url
}

// The daemon builds the SCM client once for its whole life, so a settings
// change must re-route the next dial on that same client — hot-apply, no
// daemon restart.
func TestSCMHTTPClient_SettingChangeAppliesWithoutRestart(t *testing.T) {
	clearProxyEnv(t)

	var proxyGot, directGot int
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyGot++
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directGot++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	src := &mutableScmProxySource{}
	client := newSCMHTTPClient(src, slog.Default())

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("unset phase: %v", err)
	}
	resp.Body.Close()
	if directGot != 1 || proxyGot != 0 {
		t.Fatalf("unset phase: direct=%d proxy=%d, want direct dialing", directGot, proxyGot)
	}

	src.set(proxy.URL)
	resp, err = client.Get(target.URL)
	if err != nil {
		t.Fatalf("set phase: %v", err)
	}
	resp.Body.Close()
	if proxyGot != 1 {
		t.Fatalf("set phase: direct=%d proxy=%d, want the request through the proxy", directGot, proxyGot)
	}

	src.set("")
	resp, err = client.Get(target.URL)
	if err != nil {
		t.Fatalf("cleared phase: %v", err)
	}
	resp.Body.Close()
	if directGot != 2 || proxyGot != 1 {
		t.Fatalf("cleared phase: direct=%d proxy=%d, want direct dialing again", directGot, proxyGot)
	}
}

// The client built for the SCM providers always carries the 30s timeout the
// providers' default branches would have applied: an injected client is taken
// verbatim, so the wiring owns the deadline.
func TestSCMHTTPClient_CarriesProviderTimeout(t *testing.T) {
	clearProxyEnv(t)
	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	if client.Timeout != scmHTTPTimeout {
		t.Fatalf("timeout=%v, want %v", client.Timeout, scmHTTPTimeout)
	}
}

// fakeRoundTripper answers each attempt with the canned errors in order,
// repeating the last one; a nil entry means success.
type fakeRoundTripper struct {
	mu       sync.Mutex
	attempts int
	results  []error
}

func (f *fakeRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.attempts
	f.attempts++
	if i < len(f.results) && f.results[i] != nil {
		return nil, f.results[i]
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func (f *fakeRoundTripper) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

func scmDialErr() error {
	return &net.OpError{Op: "dial", Err: errors.New("connect: connection refused")}
}

func scmResetErr() error {
	return &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}
}

func scmRetryRequest(t *testing.T, method string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, "https://api.github.com/x", body)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	return req
}

// A dial-level failure means the server never saw the request, so a mutating
// request must be retried with its body replayed.
func TestSCMRetryTransport_DialFailureRetriesMutations(t *testing.T) {
	rt := &fakeRoundTripper{results: []error{scmDialErr(), scmDialErr(), nil}}
	tr := &scmRetryTransport{base: rt, maxRetries: 2, sleep: func(time.Duration) {}}
	req := scmRetryRequest(t, http.MethodPost, strings.NewReader("payload"))
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("POST after dial failures: %v", err)
	}
	resp.Body.Close()
	if rt.count() != 3 {
		t.Fatalf("attempts = %d, want 3 (initial + 2 retries)", rt.count())
	}
}

// A reset after the request was sent leaves the mutation's outcome unknown:
// retrying could duplicate a side effect (a second review), so a POST is
// never retried on a non-dial transport error.
func TestSCMRetryTransport_NoMutationRetryAfterConnectionReset(t *testing.T) {
	rt := &fakeRoundTripper{results: []error{scmResetErr()}}
	tr := &scmRetryTransport{base: rt, maxRetries: 2, sleep: func(time.Duration) {}}
	req := scmRetryRequest(t, http.MethodPost, strings.NewReader("payload"))
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("POST reset must surface as an error")
	}
	if rt.count() != 1 {
		t.Fatalf("attempts = %d, want 1 (no retry after the request was sent)", rt.count())
	}
}

// GETs are idempotent and their NoBody is replayable, so a reset mid-flight
// is retried.
func TestSCMRetryTransport_RetriesGETOnConnectionReset(t *testing.T) {
	rt := &fakeRoundTripper{results: []error{scmResetErr(), nil}}
	tr := &scmRetryTransport{base: rt, maxRetries: 2, sleep: func(time.Duration) {}}
	// The SCM client builds GETs with http.NoBody, which carries GetBody == nil.
	req := scmRetryRequest(t, http.MethodGet, http.NoBody)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("GET after reset: %v", err)
	}
	resp.Body.Close()
	if rt.count() != 2 {
		t.Fatalf("attempts = %d, want 2", rt.count())
	}
}

// A body that cannot be replayed must never be retried — a retry would send
// an empty or truncated payload.
func TestSCMRetryTransport_NoRetryWithoutReplayableBody(t *testing.T) {
	rt := &fakeRoundTripper{results: []error{scmResetErr(), nil}}
	tr := &scmRetryTransport{base: rt, maxRetries: 2, sleep: func(time.Duration) {}}
	req := scmRetryRequest(t, http.MethodPost, struct{ io.Reader }{strings.NewReader("opaque")})
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("request must fail without a replayable body")
	}
	if rt.count() != 1 {
		t.Fatalf("attempts = %d, want 1", rt.count())
	}
}

// A canceled context stops the retry loop.
func TestSCMRetryTransport_StopsOnCanceledContext(t *testing.T) {
	rt := &fakeRoundTripper{results: []error{scmDialErr()}}
	tr := &scmRetryTransport{base: rt, maxRetries: 2, sleep: func(time.Duration) {}}
	ctx, cancel := context.WithCancel(context.Background())
	req := scmRetryRequest(t, http.MethodGet, nil)
	req = req.WithContext(ctx)
	cancel()
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("canceled request must surface as an error")
	}
	if rt.count() != 1 {
		t.Fatalf("attempts = %d, want 1 after cancellation", rt.count())
	}
}

// The wiring builds the transport with the fast-fail budgets: a dead route
// must cost seconds at dial/TLS/header time, not the legacy 30s dial plus an
// unbounded header wait.
func TestSCMHTTPClient_CarriesFastFailTimeouts(t *testing.T) {
	clearProxyEnv(t)
	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	tr, ok := client.Transport.(*scmRetryTransport)
	if !ok {
		t.Fatalf("transport = %T, want *scmRetryTransport", client.Transport)
	}
	base, ok := tr.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport = %T, want *http.Transport", tr.base)
	}
	if base.DialContext == nil {
		t.Fatal("DialContext must be set on the transport")
	}
	if scmDialer.Timeout != scmDialTimeout {
		t.Fatalf("dial timeout = %v, want %v", scmDialer.Timeout, scmDialTimeout)
	}
	if base.TLSHandshakeTimeout != scmTLSHandshakeTimeout {
		t.Fatalf("TLS handshake timeout = %v, want %v", base.TLSHandshakeTimeout, scmTLSHandshakeTimeout)
	}
	if base.ResponseHeaderTimeout != scmResponseHeaderTimeout {
		t.Fatalf("response header timeout = %v, want %v", base.ResponseHeaderTimeout, scmResponseHeaderTimeout)
	}
	if base.MaxIdleConnsPerHost != scmMaxIdleConnsPerHost {
		t.Fatalf("max idle conns per host = %d, want %d", base.MaxIdleConnsPerHost, scmMaxIdleConnsPerHost)
	}
}

// scmSlowHelloListener stretches each accepted connection's first read, which
// on a tls.Listener delays the server's ServerHello and so drags the client's
// TLS handshake out to the stretch duration.
type scmSlowHelloListener struct {
	inner   net.Listener
	stretch time.Duration
}

func (l *scmSlowHelloListener) Accept() (net.Conn, error) {
	c, err := l.inner.Accept()
	if err != nil {
		return nil, err
	}
	return &scmSlowHelloConn{Conn: c, stretch: l.stretch}, nil
}

func (l *scmSlowHelloListener) Addr() net.Addr { return l.inner.Addr() }

func (l *scmSlowHelloListener) Close() error { return l.inner.Close() }

// scmSlowHelloConn stalls before the first read — the server's read of the
// ClientHello — and passes everything else through.
type scmSlowHelloConn struct {
	net.Conn
	stretch time.Duration
	stalled bool
	stallMu sync.Mutex
}

func (c *scmSlowHelloConn) Read(p []byte) (int, error) {
	c.stallMu.Lock()
	stall := !c.stalled
	c.stalled = true
	c.stallMu.Unlock()
	if stall {
		time.Sleep(c.stretch)
	}
	return c.Conn.Read(p)
}

// trustSCMTestServer teaches the wired client the httptest server's
// self-signed certificate without replacing its TLS config: the ALPN offer
// under test lives there.
func trustSCMTestServer(t *testing.T, client *http.Client, srv *httptest.Server) {
	t.Helper()
	tr, ok := client.Transport.(*scmRetryTransport)
	if !ok {
		t.Fatalf("transport = %T, want *scmRetryTransport", client.Transport)
	}
	base, ok := tr.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport = %T, want *http.Transport", tr.base)
	}
	if base.TLSClientConfig == nil {
		base.TLSClientConfig = &tls.Config{}
	}
	if base.TLSClientConfig.RootCAs == nil {
		base.TLSClientConfig.RootCAs = x509.NewCertPool()
	}
	base.TLSClientConfig.RootCAs.AddCert(srv.Certificate())
}

// A degraded socks tunnel turns the TLS handshake into a multi-second wait:
// about 5% of fresh handshakes run past the old 5s budget. Hold the server's
// side of the handshake for a duration between the old 5s and the new 10s
// budget: the old budget must fail this request, the new one must carry it.
// (The mass EOFs of issue #425 were the ALPN-less pin, not this budget — see
// TestSCMHTTPClient_OffersHTTP1InALPN.)
func TestSCMHTTPClient_TLSHandshakeSurvivesDegradedTunnel(t *testing.T) {
	if testing.Short() {
		t.Skip("holds a real TLS handshake for seconds")
	}
	clearProxyEnv(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.Listener = &scmSlowHelloListener{inner: ln, stretch: 7 * time.Second}
	srv.StartTLS()
	defer srv.Close()

	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	trustSCMTestServer(t, client, srv)

	started := time.Now()
	resp, err := client.Get(srv.URL + "/ok")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("request through a stretched TLS handshake failed after %v: %v", elapsed, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "ok" {
		t.Fatalf("body = %q, err = %v, want \"ok\"", body, err)
	}
	if elapsed < 6*time.Second {
		t.Fatalf("request returned in %v — the handshake stretch did not engage, the test proves nothing", elapsed)
	}
}

// The wired client retries a GET whose connection was reset mid-flight and
// then succeeds: a transient reset must not cost the request.
func TestSCMHTTPClient_RetriesGETAcrossResetConnection(t *testing.T) {
	clearProxyEnv(t)
	var attempts atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("handler does not support hijack")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("GET after reset: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("status=%d body=%q, want 200 ok", resp.StatusCode, body)
	}
	if attempts.Load() != 2 {
		t.Fatalf("server attempts = %d, want 2 (reset then success)", attempts.Load())
	}
}

// poisonTLSCert builds a throwaway self-signed certificate for the silent
// tunnel server.
func poisonTLSCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("self-signed cert: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// newSilentTunnelServer accepts TLS connections, completes the handshake,
// then never writes another byte — reads and discards frames forever. It
// reproduces the failure of issue #412: a socks tunnel that dies
// silently after being established. From the client's side the TCP conn stays
// healthy (the local proxy ACKs keepalives), but no HTTP frame ever arrives,
// so the pooled conn looks alive and gets reused forever.
func newSilentTunnelServer(t *testing.T) string {
	t.Helper()
	cert := poisonTLSCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				tc := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
				if err := tc.HandshakeContext(context.Background()); err != nil {
					_ = raw.Close()
					return
				}
				_, _ = io.Copy(io.Discard, tc)
			}(raw)
		}
	}()
	return ln.Addr().String()
}

// dialSCMThrough overrides the transport's TLS dialing so the first dial lands
// on the silent tunnel and every later dial on the healthy server — mirroring
// a daemon whose tunnel went bad after its first successful facts. Returns the
// dial counter.
func dialSCMThrough(t *testing.T, client *http.Client, silentAddr, healthyURL string) *atomic.Int32 {
	t.Helper()
	tr, ok := client.Transport.(*scmRetryTransport)
	if !ok {
		t.Fatalf("client transport is %T, want *scmRetryTransport", client.Transport)
	}
	base, ok := tr.base.(*http.Transport)
	if !ok {
		t.Fatalf("retry base is %T, want *http.Transport", tr.base)
	}
	cfg := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}} //nolint:gosec // test peers use self-signed certs
	healthyHost := strings.TrimPrefix(healthyURL, "https://")
	dials := &atomic.Int32{}
	base.DialTLSContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		target := healthyHost
		if dials.Add(1) == 1 {
			target = silentAddr
		}
		raw, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", target)
		if err != nil {
			return nil, err
		}
		tc := tls.Client(raw, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return tc, nil
	}
	return dials
}

// The SCM transport must stay pinned to HTTP/1.1: an h2 connection
// multiplexes every call onto one pooled conn that http.Transport cannot
// evict, so a wedged conn — silently dead or half-degraded with frames still
// flowing — gets reused forever (issue #412). HTTP/1 conns die with their
// failed request instead.
func TestSCMHTTPClient_HTTP1Pinned(t *testing.T) {
	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	tr, ok := client.Transport.(*scmRetryTransport)
	if !ok {
		t.Fatalf("client transport is %T, want *scmRetryTransport", client.Transport)
	}
	base, ok := tr.base.(*http.Transport)
	if !ok {
		t.Fatalf("retry base is %T, want *http.Transport", tr.base)
	}
	if base.Protocols == nil {
		t.Fatal("Protocols not set; the transport falls back to auto-negotiation and can pick HTTP/2")
	}
	if base.Protocols.HTTP2() {
		t.Fatal("HTTP/2 must be disabled on the SCM transport")
	}
	if !base.Protocols.HTTP1() {
		t.Fatal("HTTP/1 must stay enabled on the SCM transport")
	}
	// A missing offer is dropped by GitHub, an h2 offer reopens the wedge
	// (see TestSCMHTTPClient_OffersHTTP1InALPN).
	var offered []string
	if base.TLSClientConfig != nil {
		offered = base.TLSClientConfig.NextProtos
	}
	if len(offered) != 1 || offered[0] != "http/1.1" {
		t.Fatalf("ALPN offer = %v, want exactly [http/1.1]", offered)
	}
}

// The HTTP/1 pin alone sends a ClientHello with no ALPN: Go fills the TLS
// protocol list only while configuring HTTP/2, which the pin switches off.
// api.github.com answers a handshake that offered no ALPN by dropping the
// connection after the first request (the issue #425 outage, misread as a
// TLS handshake budget that was too short). The wired client must keep
// offering http/1.1 — and only http/1.1.
func TestSCMHTTPClient_OffersHTTP1InALPN(t *testing.T) {
	clearProxyEnv(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server speaks http/1.1 over ALPN, so an empty negotiation means
		// the ClientHello offered nothing.
		if r.TLS.NegotiatedProtocol != "http/1.1" {
			// What GitHub does to an ALPN-less handshake: read the request,
			// close the connection, answer nothing.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("handler does not support hijack")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	srv.StartTLS()
	defer srv.Close()

	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	trustSCMTestServer(t, client, srv)

	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("request whose ClientHello offered no ALPN was dropped: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "ok" {
		t.Fatalf("body = %q, err = %v, want \"ok\"", body, err)
	}
	if resp.Proto != "HTTP/1.1" {
		t.Fatalf("protocol = %s, want HTTP/1.1: the ALPN offer must not reopen HTTP/2", resp.Proto)
	}
}

// Issue #412 regression: a tunnel that dies silently must not wedge the
// pooled conn. Under HTTP/1 the wedged request dies at the header timeout
// and its conn dies with it; the retry wrapper then dials a healthy conn and
// the call completes.
func TestSCMHTTPClient_SilentlyDeadTunnelIsRedialed(t *testing.T) {
	silentAddr := newSilentTunnelServer(t)

	healthy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	healthy.EnableHTTP2 = true
	healthy.StartTLS()
	defer healthy.Close()

	// Scaled budgets: the request wedges on the dead conn for 400ms, the
	// header timeout closes that conn, and the retry wrapper re-dials a
	// healthy connection.
	good := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	dials := dialSCMThrough(t, good, silentAddr, healthy.URL)
	tr := good.Transport.(*scmRetryTransport).base.(*http.Transport)
	tr.ResponseHeaderTimeout = 400 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthy.URL, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := good.Do(req)
	if err != nil {
		t.Fatalf("request through a silently dead tunnel did not recover: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("status=%d body=%q, want 200 ok", resp.StatusCode, body)
	}
	if dials.Load() != 2 {
		t.Fatalf("dials=%d, want 2 (dead tunnel, then healthy redial)", dials.Load())
	}
}

// newWedgeAfterFirstRequestServer returns an HTTPS server (h2-capable) that
// answers only the first request it ever receives and stalls every later
// request on that same connection until the client gives up — while the
// connection itself stays alive: the server's h2 stack keeps answering PINGs
// and SETTINGS regardless of the blocked handler. That reproduces the
// steady-traffic state of issue #412's second round: a degraded tunnel whose
// pooled connection still receives frames (idle-ping health checks pass) but
// whose every new stream waits forever. Connections opened after the first
// one serve unlimited responses.
func newWedgeAfterFirstRequestServer(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var firstConn string
	var firstSeen int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if firstConn == "" {
			firstConn = r.RemoteAddr
		}
		isFirst := r.RemoteAddr == firstConn
		if isFirst {
			firstSeen++
		}
		seen := firstSeen
		mu.Unlock()
		if isFirst && seen > 1 {
			// The wedge: hold the stream open without responding until the
			// client abandons it. Conn-level frames keep flowing.
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// Issue #412 regression, steady-traffic variant: a tunnel that degrades
// without dying wedges the pooled conn differently from the silent-death case
// — frames still arrive, so the idle-ping health check never closes the conn,
// and under steady traffic the pool keeps reusing it: every call wedges until
// its budget, forever. The transport must recover under steady traffic: a
// request that times out awaiting headers must take its connection down with
// it, so the next request dials a fresh conn instead of reusing the wedged
// one. A request every ~100ms keeps the pool from ever seeing the long idle
// window that would let a health check fire.
func TestSCMHTTPClient_SteadyTrafficRecoversFromWedgedConn(t *testing.T) {
	clearProxyEnv(t)
	srv := newWedgeAfterFirstRequestServer(t)

	client := newSCMHTTPClient(fakeScmProxySource{}, slog.Default())
	tr, ok := client.Transport.(*scmRetryTransport)
	if !ok {
		t.Fatalf("client transport = %T, want *scmRetryTransport", client.Transport)
	}
	base, ok := tr.base.(*http.Transport)
	if !ok {
		t.Fatalf("retry base = %T, want *http.Transport", tr.base)
	}
	base.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test peers use self-signed certs
	base.ResponseHeaderTimeout = 400 * time.Millisecond
	client.Timeout = 2 * time.Second

	const wantStreak = 4
	streak, total := 0, 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(srv.URL)
		total++
		if err != nil {
			streak = 0
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("request %d: status=%d, want 200", total, resp.StatusCode)
			}
			streak++
			if streak >= wantStreak {
				return // recovered and stayed recovered under steady traffic
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("steady traffic never recovered: %d requests, longest success streak %d (want %d consecutive successes); the wedged conn kept being reused", total, streak, wantStreak)
}

func TestSCMCheckoutProxyExplicitRouteFailsClosed(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://github.com/fork/repo.git", nil)
	const selected = "socks5h://proxy.invalid:1080"
	const environment = "http://environment.invalid:8080"
	for _, tc := range []struct {
		name      string
		source    scmProxySource
		want      string
		wantError bool
		wantEnv   bool
		direct    bool
	}{
		{name: "configured", source: fakeScmProxySource{url: selected}, want: selected},
		{name: "invalid explicit", source: fakeScmProxySource{url: "not-a-proxy"}, wantError: true},
		{name: "unsupported explicit", source: fakeScmProxySource{url: "file://proxy.invalid"}, wantError: true},
		{name: "empty setting environment", source: fakeScmProxySource{}, want: environment, wantEnv: true},
		{name: "empty setting direct", source: fakeScmProxySource{}, wantEnv: true, direct: true},
		{name: "missing source uses existing default", want: environment, wantEnv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			route := scmCheckoutProxyWithEnvironment(tc.source, func(got *http.Request) (*url.URL, error) {
				called = true
				if got != req {
					t.Fatal("wrong request")
				}
				if tc.direct {
					return nil, nil
				}
				return url.Parse(environment)
			})
			got, err := route(req)
			if called != tc.wantEnv {
				t.Fatal("wrong environment fallback")
			}
			if tc.wantError {
				if err == nil || got != nil {
					t.Fatalf("route must fail closed: %v, %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.direct {
				if got != nil {
					t.Fatal("intentional direct route not preserved")
				}
				return
			}
			if got == nil || got.String() != tc.want {
				t.Fatalf("route mismatch: %v, %v", got, err)
			}
		})
	}
}
