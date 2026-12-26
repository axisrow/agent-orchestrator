package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestReportValidation(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "worker-1")
	tests := []struct {
		name string
		args []string
	}{
		{"empty", []string{"report"}},
		{"legacy positional status", []string{"report", "working"}},
		{"state missing note", []string{"report", "--done"}},
		{"blocked missing reason", []string{"report", "--blocked"}},
		{"mutually exclusive claims", []string{"report", "--blocked", "--done", "--note", "x"}},
		{"wait too short", []string{"report", "--waiting", "--note", "x", "--condition", "merged=https://github.com/o/r/pull/42", "--for", "59s"}},
		{"wait too long", []string{"report", "--waiting", "--note", "x", "--condition", "merged=https://github.com/o/r/pull/42", "--for", "25h"}},
		{"keyed auto-spill", []string{"report", "--done", "--request-id", "key", "--note", strings.Repeat("x", 1001)}},
		{"mutually exclusive states", []string{"report", "--done", "--stuck", "--note", "x"}},
		{"free form with note", []string{"report", "hello", "--note", "x"}},
		{"free form with empty note flag", []string{"report", "hello", "--note="}},
		{"free form with state", []string{"report", "hello", "--done", "--note", "x"}},
		{"free form with output", []string{"report", "hello", "--artifact", "ref"}},
		{"note with output only", []string{"report", "--note", "x", "--artifact", "ref"}},
		{"empty artifact", []string{"report", "--artifact="}},
		{"invalid created PR", []string{"report", "--pr-created", "git://github.com/o/r/pull/1"}},
		{"invalid reviewed PR host", []string{"report", "--pr-reviewed", "https://example.com/o/r/pull/1"}},
		{"invalid PR path", []string{"report", "--pr-created", "https://github.com/o/r/issues/1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := executeCLI(t, Deps{}, tc.args...)
			if err == nil || ExitCode(err) != 2 {
				t.Fatalf("err=%v exit=%d", err, ExitCode(err))
			}
		})
	}
}

func TestReportModesAndBoundaries(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "worker-1")
	pr1 := "https://github.com/o/r/pull/12"
	pr2 := "http://github.com/o/r/pull/13"
	tests := []struct {
		name string
		args []string
		want reportAPIRequest
	}{
		{name: "free form", args: []string{"report", "hello", "world"}, want: reportAPIRequest{SessionID: "worker-1", Message: "hello world"}},
		{name: "free form boundary", args: []string{"report", strings.Repeat("界", 1000)}, want: reportAPIRequest{SessionID: "worker-1", Message: strings.Repeat("界", 1000)}},
		{name: "output only repeated", args: []string{"report", "--artifact", "one", "--artifact", "two", "--pr-created", pr1, "--pr-reviewed", pr2}, want: reportAPIRequest{SessionID: "worker-1", Outputs: []reportAPIOutput{{Kind: "artifact", Reference: "one"}, {Kind: "artifact", Reference: "two"}, {Kind: "pr_created", Reference: pr1}, {Kind: "pr_reviewed", Reference: pr2}}}},
		{name: "GitLab merge request", args: []string{"report", "--pr-created", "https://gitlab.com/team/app/-/merge_requests/4"}, want: reportAPIRequest{SessionID: "worker-1", Outputs: []reportAPIOutput{{Kind: "pr_created", Reference: "https://gitlab.com/team/app/-/merge_requests/4"}}}},
		{name: "checkpoint with output", args: []string{"report", "--checkpoint", "--note", "x", "--artifact", "opaque://anything"}, want: reportAPIRequest{SessionID: "worker-1", State: "checkpoint", Note: "x", Outputs: []reportAPIOutput{{Kind: "artifact", Reference: "opaque://anything"}}}},
		{name: "needs input", args: []string{"report", "--needs-input", "--note", "x"}, want: reportAPIRequest{SessionID: "worker-1", State: "needs_input", Note: "x"}},
		{name: "stuck", args: []string{"report", "--stuck", "--note", "x"}, want: reportAPIRequest{SessionID: "worker-1", State: "stuck", Note: "x"}},
		{name: "done without output", args: []string{"report", "--done", "--note", strings.Repeat("x", 1000)}, want: reportAPIRequest{SessionID: "worker-1", State: "done", Note: strings.Repeat("x", 1000)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			var got reportAPIRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/reports" {
					_ = json.NewDecoder(r.Body).Decode(&got)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"rpt_1"}`)
			}))
			defer srv.Close()
			writeRunFileFor(t, cfg, srv)
			_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("request=%+v want=%+v", got, tc.want)
			}
		})
	}
}

func TestSpillReportText(t *testing.T) {
	cfg := setConfigEnv(t)
	short, path, err := spillReportText("hello", "worker-1")
	if err != nil || short != "hello" || path != "" {
		t.Fatalf("short: %q %q %v", short, path, err)
	}

	long := strings.Repeat("ab\n", 500)
	inline, path, err := spillReportText(long, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, cfg.dataDir) {
		t.Fatalf("spill path %q outside data dir", path)
	}
	written, err := os.ReadFile(path)
	if err != nil || string(written) != long {
		t.Fatalf("spilled file: %v", err)
	}
	link := "\n[full report: " + path + "]"
	if !strings.HasSuffix(inline, link) {
		t.Fatal("missing link")
	}
	if n := utf8.RuneCountInString(inline); n > domain.MaxReportTextCharacters {
		t.Fatalf("inline too long: %d", n)
	}
	if body := strings.TrimSuffix(inline, link); !strings.HasSuffix(body, "\n") {
		t.Fatal("inline not cut at a line boundary")
	}

	multibyte := strings.Repeat("щ", 1001)
	inline, path, err = spillReportText(multibyte, "worker-1")
	if err != nil || path == "" || !strings.HasSuffix(inline, "\n[full report: "+path+"]") {
		t.Fatalf("multibyte: %q %q %v", inline, path, err)
	}
	written, err = os.ReadFile(path)
	if err != nil || string(written) != multibyte {
		t.Fatalf("multibyte file: %v", err)
	}
}

func TestReportSpillsLongTextToArtifact(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "worker-1")
	cfg := setConfigEnv(t)
	var mu sync.Mutex
	var got []reportAPIRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/reports" {
			var req reportAPIRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			got = append(got, req)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"rpt_1"}`)
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)

	long := strings.Repeat("ab ", 400)
	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "report", long)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 1 || got[0].State != "" || got[0].Note != "" ||
		utf8.RuneCountInString(got[0].Message) > domain.MaxReportTextCharacters ||
		!strings.Contains(got[0].Message, "[full report: ") ||
		len(got[0].Outputs) != 1 || got[0].Outputs[0].Kind != "artifact" {
		t.Fatalf("message post=%+v", got)
	}
	written, err := os.ReadFile(got[0].Outputs[0].Reference)
	if err != nil || string(written) != long {
		t.Fatalf("spilled file: %v", err)
	}
	mu.Unlock()

	got = nil
	note := strings.Repeat("line\n", 300)
	_, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "report", "--done", "--note", note, "--artifact", "ref")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].State != "done" ||
		!strings.Contains(got[0].Note, "[full report: ") ||
		utf8.RuneCountInString(got[0].Note) > domain.MaxReportTextCharacters ||
		!reflect.DeepEqual(got[0].Outputs[:1], []reportAPIOutput{{Kind: "artifact", Reference: "ref"}}) ||
		len(got[0].Outputs) != 2 {
		t.Fatalf("note post=%+v", got)
	}
	written, err = os.ReadFile(got[0].Outputs[1].Reference)
	if err != nil || string(written) != note {
		t.Fatalf("note spill file: %v", err)
	}
}

func TestReportPreservesAPIEnvelopeAsRuntimeError(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "worker-1")
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"bad report","code":"INVALID_REPORT","requestId":"req-7"}`)
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "report", "hello")
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "bad report (INVALID_REPORT) [request req-7]") {
		t.Fatalf("err=%v", err)
	}
}
