package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	scmgithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	scmgitlab "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/gitlab"
	scmmulti "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/multi"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	scmobserve "github.com/aoagents/agent-orchestrator/backend/internal/observe/scm"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// readinessFailuresBinder late-binds the SCM observer's readiness-failure
// tracker into the session service. *sessionsvc.Service satisfies it
// structurally — same pattern as scmProxySource.
type readinessFailuresBinder interface {
	SetReadinessFailures(p sessionsvc.ReadinessFailuresProvider)
}

// scmHTTPTimeout matches the providers' own default client timeout: an injected
// *http.Client is taken verbatim, so the wiring owns the deadline.
const scmHTTPTimeout = 30 * time.Second

// Fast-fail dial budgets for the shared SCM client (issue #368): GitHub
// unreachable through a broken route must cost seconds, not the default
// transport's 30s dial plus an unbounded header wait. The 30s client timeout
// stays the hard cap for slow response bodies (job logs).
//
// The TLS handshake gets twice the dial budget (issue #425): through the
// socks tunnel a handshake includes the RTT to the remote node and about 5%
// of fresh handshakes run past 5s; a POST is not retried on a handshake
// timeout, so the old 5s budget cost those requests. (The mass EOFs of
// issue #425 were the ALPN-less HTTP/1 pin, not this budget — see
// newSCMHTTPClient.) 10s still fails fast on a dead route and changes
// nothing through a healthy channel.
const (
	scmDialTimeout           = 5 * time.Second
	scmTLSHandshakeTimeout   = 10 * time.Second
	scmResponseHeaderTimeout = 15 * time.Second
	// scmMaxIdleConnsPerHost keeps keep-alive connections warm for the
	// observer's parallel per-repo guards and batched PR fetches; the
	// default of 2 would thrash connections under that concurrency.
	scmMaxIdleConnsPerHost = 8
	// scmRetryAttempts bounds transport-error retries; scmRetryBackoff holds
	// the delay before each retry attempt.
	scmRetryAttempts = 2
)

// scmDialer fast-fails unreachable routes; the wiring shares it so tests can
// assert the budgets.
var scmDialer = &net.Dialer{Timeout: scmDialTimeout, KeepAlive: 30 * time.Second}

// scmRetryBackoff delays before retry attempt i (0-based).
func scmRetryBackoff(i int) time.Duration {
	switch i {
	case 0:
		return 300 * time.Millisecond
	default:
		return 900 * time.Millisecond
	}
}

// scmRetryTransport retries transient transport failures with a short
// backoff. Dial-level failures are retried for every method — a connect that
// never completed means the server never saw the request, so a retry cannot
// duplicate a side effect (a review POST through a dead proxy, the lost
// publication of #373/#374). Other transport errors (a reset after the
// request was sent) are retried only for body-free GET/HEAD, whose replay
// cannot double an effect; a response that already started is abandoned, not
// duplicated. The request context cancels pending retries.
type scmRetryTransport struct {
	base       http.RoundTripper
	maxRetries int
	sleep      func(time.Duration)
}

func newSCMRetryTransport(base http.RoundTripper) *scmRetryTransport {
	return &scmRetryTransport{base: base, maxRetries: scmRetryAttempts, sleep: time.Sleep}
}

func (t *scmRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err == nil || attempt >= t.maxRetries || !scmRetryable(req, err) {
			return resp, err
		}
		timer := time.NewTimer(scmRetryBackoff(attempt))
		select {
		case <-req.Context().Done():
			timer.Stop()
			return resp, err
		case <-timer.C:
		}
		if req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return resp, err
			}
			req.Body = body
		}
	}
}

// scmRetryable reports whether a failed attempt may be retried.
func scmRetryable(req *http.Request, err error) bool {
	if req.Context().Err() != nil {
		return false
	}
	// A request body the transport may have partially consumed must be
	// replayable; otherwise retrying could send a truncated payload. NoBody
	// is stateless and always replayable.
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		return false
	}
	if isSCMDialFailure(err) {
		return true
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		return true
	}
	return false
}

// isSCMDialFailure reports whether the transport error happened while
// establishing the connection — before any request bytes could reach the
// server, which is what makes a retry side-effect-free.
func isSCMDialFailure(err error) bool {
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}
	return opErr.Op == "dial"
}

// newSCMHTTPClient builds the shared outbound client for both SCM providers.
// The proxy decision is deferred to dial time (scmProxyFunc), so the client and
// the providers constructed from it can stay singletons for the daemon's life.
// The transport fast-fails unreachable GitHub routes and retries transient
// transport errors with a short backoff.
//
// The transport is pinned to HTTP/1.1 (issue #412, second round). An h2
// connection multiplexes every SCM call onto one pooled conn that
// http.Transport gives no way to evict: a stream that times out awaiting
// headers only aborts the stream, and a degraded tunnel (half-dead upstream,
// frames still flowing through the local proxy) keeps answering h2 pings, so
// neither the idle-ping health check nor any error path ever retires the
// wedged conn — under steady traffic every call then wedges until its budget,
// forever. HTTP/1 connections cannot wedge like that: the transport closes a
// persistConn on a response-header or body timeout, so each failed request
// takes its conn down with it and the next request dials a fresh one. The
// daemon's SCM load is effectively sequential, so losing h2 multiplexing
// costs nothing.
//
// The pin alone leaves the ClientHello without ALPN: Go fills the TLS
// protocol list only while configuring HTTP/2, which the pin switches off.
// api.github.com answers a handshake that offered no ALPN by dropping the
// conn after the first request — the handshake completes, the request is
// swallowed, and the caller gets EOF (the issue #425 outage). Offering
// exactly http/1.1 keeps the pin, since a server cannot pick an h2 it was
// not offered, while the ClientHello stays one GitHub serves. The config is
// set whole rather than cloned from http.DefaultTransport, whose list may
// already carry h2.
func newSCMHTTPClient(src scmProxySource, logger *slog.Logger) *http.Client {
	return newSCMHTTPClientWithProxy(scmProxyFunc(src, logger))
}

func newSCMHTTPClientWithProxy(proxy func(*http.Request) (*url.URL, error)) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // DefaultTransport is always a *http.Transport; the assertion cannot fail
	transport.Proxy = proxy
	transport.DialContext = scmDialer.DialContext
	transport.TLSHandshakeTimeout = scmTLSHandshakeTimeout
	transport.ResponseHeaderTimeout = scmResponseHeaderTimeout
	transport.MaxIdleConnsPerHost = scmMaxIdleConnsPerHost
	var protos http.Protocols
	protos.SetHTTP1(true)
	transport.Protocols = &protos
	transport.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	return &http.Client{Transport: newSCMRetryTransport(transport), Timeout: scmHTTPTimeout}
}

// scmProxySource supplies the user's explicit SCM proxy URL ("" = environment
// default). *settingssvc.Service satisfies it structurally.
type scmProxySource interface {
	ScmProxyURL(ctx context.Context) string
}

// scmProxyFunc resolves the outbound proxy on every dial, so a setting change
// applies without rebuilding the providers. An explicit setting wins over the
// environment; an empty — or unreadable — setting keeps the standard
// ProxyFromEnvironment behavior. A malformed stored value is logged once and
// treated as unset: the transport must keep working rather than fail every SCM
// request.
func scmProxyFunc(src scmProxySource, logger *slog.Logger) func(*http.Request) (*url.URL, error) {
	var warned atomic.Bool
	return func(req *http.Request) (*url.URL, error) {
		raw := ""
		if src != nil {
			raw = strings.TrimSpace(src.ScmProxyURL(req.Context()))
		}
		if raw == "" {
			return http.ProxyFromEnvironment(req)
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" {
			if warned.CompareAndSwap(false, true) {
				logger.Warn("scm proxy setting is invalid; using environment default", "err", err)
			}
			return http.ProxyFromEnvironment(req)
		}
		return parsed, nil
	}
}

// startSCMObserver wires the provider-neutral SCM observer with both GitHub
// and GitLab providers via a multi Provider dispatcher. Missing credentials
// for one provider do not prevent the other from starting; the observer is
// disabled only when no provider has usable credentials. A nil httpClient
// leaves both providers on their default clients. kick, when non-nil, is bound
// to the running observer so a worker push can wake the poll loop immediately.
func startSCMObserver(ctx context.Context, store *sqlite.Store, lcm *lifecycle.Manager, gitlabCfg config.GitLabConfig, logger *slog.Logger, httpClient *http.Client, kick *scmPollKick, readiness readinessFailuresBinder) <-chan struct{} {
	var named []scmmulti.NamedProvider

	ghProvider, ghErr := newGitHubSCMProvider(logger, httpClient)
	if ghErr != nil {
		logSCMProviderDisabled(logger, "github", ghErr)
	} else {
		named = append(named, scmmulti.NamedProvider{Key: "github", Provider: ghProvider})
	}

	glProvider, glErr := newGitLabSCMProvider(gitlabCfg, logger, httpClient)
	if glErr != nil {
		logSCMProviderDisabled(logger, "gitlab", glErr)
	} else {
		named = append(named, scmmulti.NamedProvider{Key: "gitlab", Provider: glProvider})
	}

	if len(named) == 0 {
		logger.Warn("scm observer disabled: no usable SCM provider")
		return closedDone()
	}
	provider := scmmulti.New(named...)
	observer := scmobserve.New(provider, store, lcm, scmobserve.Config{Logger: logger, ScopedIdentityResolver: provider})
	if kick != nil {
		kick.bind(observer)
	}
	if readiness != nil {
		readiness.SetReadinessFailures(observer)
	}
	return observer.Start(ctx)
}

// scmPollKick hands push events to the SCM observer once it is running.
// Before then, or without any SCM provider, a kick is dropped and the observer
// never starts — the push-driven review trigger does not depend on either.
type scmPollKick struct {
	observer atomic.Pointer[scmobserve.Observer]
}

func (k *scmPollKick) bind(o *scmobserve.Observer) {
	if k != nil {
		k.observer.Store(o)
	}
}

func (k *scmPollKick) request() {
	if k != nil {
		if o := k.observer.Load(); o != nil {
			o.RequestPoll()
		}
	}
}

// RequestSessionRefresh forwards a session-targeted early refresh to the bound
// observer: a finished agent command probably changed the session's pull
// request on the provider (`gh pr merge`, `git push`). Implements the API's
// PRRefresher interface.
func (k *scmPollKick) RequestSessionRefresh(id domain.SessionID) {
	if k != nil {
		if o := k.observer.Load(); o != nil {
			o.RequestSessionRefresh(id)
		}
	}
}

func newGitHubSCMProvider(logger *slog.Logger, httpClient *http.Client) (*scmgithub.Provider, error) {
	return scmgithub.NewProvider(scmgithub.ProviderOptions{Token: githubTokens(), SkipTokenPreflight: true, Logger: logger, HTTPClient: httpClient})
}

func githubTokens() scmgithub.TokenSource {
	return scmgithub.FallbackTokenSource{
		scmgithub.EnvTokenSource{EnvVars: []string{"AO_GITHUB_TOKEN"}},
		&scmgithub.GHTokenSource{},
	}
}

// A credential-bearing standalone review never falls back from an invalid
// explicit SCM route; an unset preference keeps the standard environment/direct route.
func scmCheckoutProxy(src scmProxySource) func(*http.Request) (*url.URL, error) {
	return scmCheckoutProxyWithEnvironment(src, http.ProxyFromEnvironment)
}

func scmCheckoutProxyWithEnvironment(src scmProxySource, environment func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		raw := ""
		if src != nil {
			raw = strings.TrimSpace(src.ScmProxyURL(req.Context()))
		}
		if raw == "" {
			// Preserve the existing deliberate environment/direct semantics.
			return environment(req)
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
			return nil, errors.New("SCM checkout route invalid")
		}
		switch parsed.Scheme {
		case "http", "https", "socks5", "socks5h":
			return parsed, nil
		default:
			return nil, errors.New("SCM checkout route invalid")
		}
	}
}

// newGitHubRepoResolver returns the resolver that follows github.com repository
// renames and transfers, sharing AO's GitHub auth and SCM HTTP client. It
// returns a nil interface (not a typed nil) when the provider cannot be built,
// so callers degrade to exact origin matching.
func newGitHubRepoResolver(logger *slog.Logger, httpClient *http.Client) ports.GitHubRepositoryResolver {
	gh, err := newGitHubSCMProvider(logger, httpClient)
	if err != nil {
		return nil
	}
	return scmgithub.NewRepoResolver(gh)
}

func newGitLabSCMProvider(gitlabCfg config.GitLabConfig, logger *slog.Logger, httpClient *http.Client) (*scmgitlab.Provider, error) {
	tokens := scmgitlab.FallbackTokenSource{
		scmgitlab.EnvTokenSource{EnvVars: []string{"AO_GITLAB_TOKEN"}},
		&scmgitlab.GLabTokenSource{},
	}
	hostTokens := make(map[string]scmgitlab.TokenSource, len(gitlabCfg.HostTokens))
	for host, token := range gitlabCfg.HostTokens {
		hostTokens[host] = scmgitlab.StaticTokenSource(token)
	}
	return scmgitlab.NewProvider(scmgitlab.ProviderOptions{
		Token:              tokens,
		SkipTokenPreflight: true,
		Logger:             logger,
		AllowedHosts:       gitlabCfg.AllowedHosts,
		HostTokens:         hostTokens,
		HTTPClient:         httpClient,
	})
}

func logSCMProviderDisabled(logger *slog.Logger, provider string, err error) {
	if errors.Is(err, scmgithub.ErrNoToken) || errors.Is(err, scmgithub.ErrAuthFailed) ||
		errors.Is(err, scmgitlab.ErrNoToken) || errors.Is(err, scmgitlab.ErrAuthFailed) {
		logger.Warn("scm provider disabled: no usable token", "provider", provider, "err", err)
	} else {
		logger.Warn("scm provider disabled: setup failed", "provider", provider, "err", err)
	}
}

// newMultiSCMProvider builds a multi-provider for use outside the polling
// observer (e.g. session service PR claiming). Returns nil when no provider
// has usable credentials — callers must tolerate a nil SCM. A nil httpClient
// leaves both providers on their default clients.
func newMultiSCMProvider(gitlabCfg config.GitLabConfig, logger *slog.Logger, httpClient *http.Client) *scmmulti.Provider {
	var named []scmmulti.NamedProvider
	if gh, err := newGitHubSCMProvider(logger, httpClient); err == nil {
		named = append(named, scmmulti.NamedProvider{Key: "github", Provider: gh})
	}
	if gl, err := newGitLabSCMProvider(gitlabCfg, logger, httpClient); err == nil {
		named = append(named, scmmulti.NamedProvider{Key: "gitlab", Provider: gl})
	}
	if len(named) == 0 {
		return nil
	}
	return scmmulti.New(named...)
}

// newMultiSCMMerger builds a multi-merger for PR merge actions, registering
// both GitHub and GitLab providers. When one provider is unavailable (missing
// token), the multi-merger still routes to the healthy one — same
// degrade-gracefully pattern as newMultiSCMProvider. Returns nil when no
// provider has usable credentials. A nil httpClient leaves both providers on
// their default clients.
func newMultiSCMMerger(gitlabCfg config.GitLabConfig, logger *slog.Logger, httpClient *http.Client) *scmmulti.Merger {
	var named []scmmulti.NamedMerger
	if gh, err := newGitHubSCMProvider(logger, httpClient); err == nil {
		named = append(named, scmmulti.NamedMerger{Key: "github", Merger: gh})
	}
	if gl, err := newGitLabSCMProvider(gitlabCfg, logger, httpClient); err == nil {
		named = append(named, scmmulti.NamedMerger{Key: "gitlab", Merger: gl})
	}
	if len(named) == 0 {
		return nil
	}
	return scmmulti.NewMerger(named...)
}

func closedDone() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}
