// Package reviewgateway is the outbound-only, mTLS daemon transport.
package reviewgateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// Config identifies the gateway endpoint, trust root and daemon client certificate.
type Config struct{ Endpoint, ServerCA, ClientCert, ClientKey string }

// Client sends typed review operations to a single gateway.
type Client struct {
	endpoint string
	client   *http.Client
}

// New validates the HTTPS endpoint and constructs an mTLS client that refuses redirects.
func New(c Config) (*Client, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "/review/v1" || u.RawQuery != "" || u.Fragment != "" {
		return nil, bot.ErrDenied
	}
	ca, err := os.ReadFile(c.ServerCA)
	if err != nil {
		return nil, bot.ErrDenied
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, bot.ErrDenied
	}
	pair, err := tls.LoadX509KeyPair(c.ClientCert, c.ClientKey)
	if err != nil {
		return nil, bot.ErrDenied
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, IdleConnTimeout: time.Minute}
	return &Client{c.Endpoint, &http.Client{Transport: tr, Timeout: 50 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Call bounds both payloads and exposes only known gateway errors.
func (c *Client) Call(ctx context.Context, q bot.Request) (bot.Response, error) {
	var empty bot.Response
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > 128<<10 {
		return empty, bot.ErrDenied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(raw))
	if err != nil {
		return empty, bot.ErrDenied
	}
	req.Header.Set("Content-Type", "application/json")
	r, err := c.client.Do(req)
	if err != nil {
		return empty, bot.ErrUnavailable
	}
	defer func() { _ = r.Body.Close() }()
	if r.StatusCode == http.StatusForbidden || r.StatusCode == http.StatusBadRequest {
		return empty, bot.ErrDenied
	}
	if r.StatusCode != http.StatusOK {
		return empty, bot.ErrUnavailable
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, (2<<20)+1))
	var out bot.Response
	if err != nil || len(b) > 2<<20 || json.Unmarshal(b, &out) != nil {
		return empty, bot.ErrUnavailable
	}
	if out.Error != "" {
		for _, e := range []error{bot.ErrDenied, bot.ErrStale, bot.ErrIncomplete, bot.ErrRate, bot.ErrRejected} {
			if out.Error == e.Error() {
				return empty, e
			}
		}
		return empty, bot.ErrUnavailable
	}
	return out, nil
}
