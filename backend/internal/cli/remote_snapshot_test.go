package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestLocalSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, identity, projects, sessions string
		mismatchAt                         int
		ok                                 bool
	}{
		{"ok", `{"hostId":"A","apiVersion":1}`, `{"projects":[{"id":"p","name":"P","secret":"private"}]}`, `{"sessions":[{"id":"s","projectId":"p","prompt":"private"}]}`, 0, true},
		{"empty", `{"hostId":"A","apiVersion":1}`, `{"projects":[]}`, `{"sessions":[]}`, 0, true},
		{"wrong", `{"hostId":"B","apiVersion":1}`, "", "", 1, false},
		{"unsupported", `{"hostId":"A","apiVersion":2}`, "", "", 1, false},
		{"restart", `{"hostId":"A","apiVersion":1}`, `{"projects":[]}`, `{"sessions":[]}`, 3, false},
		{"missing", `{"hostId":"A","apiVersion":1}`, `{}`, `{"sessions":[]}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes, reads := 0, 0
			result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, method, path string, body, out any, headers map[string]string) error {
				if method != http.MethodGet || body != nil {
					t.Fatal("unexpected mutation")
				}
				if path == "/api/v1/identity" {
					probes++
					if tc.mismatchAt == 3 && probes == 3 {
						return json.Unmarshal([]byte(`{"hostId":"B","apiVersion":1}`), out)
					}
					return json.Unmarshal([]byte(tc.identity), out)
				}
				reads++
				if headers["X-AO-Expected-Host-ID"] != "A" || probes != reads {
					t.Fatal("unqualified read")
				}
				switch path {
				case "/api/v1/projects":
					return json.Unmarshal([]byte(tc.projects), out)
				case "/api/v1/sessions?active=true":
					return json.Unmarshal([]byte(tc.sessions), out)
				default:
					t.Fatalf("unexpected path %s", path)
					return nil
				}
			})
			if (err == nil) != tc.ok || (result != nil) != tc.ok || (tc.mismatchAt == 1 && reads != 0) {
				t.Fatalf("reads=%d err=%v", reads, err)
			}
			if tc.ok {
				b, e := json.Marshal(result)
				if e != nil || reads != 2 || probes != 3 || strings.Contains(string(b), "private") {
					t.Fatal("invalid snapshot")
				}
			}
		})
	}
}
