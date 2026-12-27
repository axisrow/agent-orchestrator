package reviewgateway

import (
	"io"
	"net/http"
	"strings"
	"testing"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type reply string

func (r reply) RoundTrip(q *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(r))), Request: q}, nil
}

func TestReviewBotGatewayFailsClosed(t *testing.T) {
	for _, endpoint := range []string{"http://test/review/v1", "https://user:test@test/review/v1", "https://test/review/v1?token=value", "https://test/", "https://test/review/v1"} {
		if _, err := New(Config{Endpoint: endpoint}); err != bot.ErrDenied {
			t.Fatal("missing certificate accepted")
		}
	}
	for raw, want := range map[string]error{`{"Error":"raw-tokens-are-private"}`: bot.ErrUnavailable, `{"Error":"review bot: access denied"}`: bot.ErrDenied, `{"Error":"review bot: revision or policy changed"}`: bot.ErrStale, `{}` + strings.Repeat(" ", 2<<20): bot.ErrUnavailable} {
		c := Client{endpoint: "https://test/review/v1", client: &http.Client{Transport: reply(raw)}}
		if _, err := c.Call(t.Context(), bot.Request{Op: "next"}); err != want {
			t.Fatal(err)
		}
	}
}
