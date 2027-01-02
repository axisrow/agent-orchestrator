package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProjectSetReviewerModelExactPatch(t *testing.T) {
	cfg := setConfigEnv(t)
	var methods []string
	rev := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" && r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		methods = append(methods, r.Method)
		if r.URL.Path != "/api/v1/projects/demo/reviewer-model" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": rev, "reviewers": []any{map[string]string{"harness": "claude-code", "model": "old"}}})
		case http.MethodPatch:
			var got map[string]string
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != 3 || got["harness"] != "claude-code" || got["model"] != "glm-5.3-flash" || got["expectedRevision"] != rev {
				t.Errorf("unexpected narrow mutation: %v %v", got, err)
			}
			json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": strings.Repeat("b", 64), "reviewers": []any{map[string]string{"harness": "claude-code", "model": "glm-5.3-flash"}}})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	_, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "project", "set-reviewer-model", "demo", "--reviewer", "claude-code", "--model", "glm-5.3-flash", "--json")
	if err != nil {
		t.Fatalf("command: %v %s", err, stderr)
	}
	if strings.Join(methods, ",") != "GET,PATCH" {
		t.Fatalf("unexpected requests: %v", methods)
	}
}

func TestProjectSetReviewerModelRefusesUnknownInherited(t *testing.T) {
	cfg := setConfigEnv(t)
	var gets, patches int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet {
			gets++
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": strings.Repeat("a", 64), "reviewers": []any{}})
			return
		}
		patches++
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "project", "set-reviewer-model", "demo", "--reviewer", "claude-code", "--model", "glm-5.3-flash")
	if err == nil || !strings.Contains(err.Error(), "inherited reviewer") || gets != 1 || patches != 0 {
		t.Fatalf("expected inherited refusal before PATCH; got %v GET=%d PATCH=%d", err, gets, patches)
	}
}

func TestProjectSetReviewerModelInherited(t *testing.T) {
	for _, tc := range []struct {
		name, initialModel, finalModel string
		clear                          bool
		flagArgs                       []string
	}{
		{"set", "old", "glm-5.3-flash", false, []string{"--model", "glm-5.3-flash"}},
		{"clear", "glm-5.3-flash", "", true, []string{"--clear"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			var gets, patches int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/telemetry/cli-invoked" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				override := tc.clear
				model := tc.initialModel
				rev := strings.Repeat("a", 64)
				switch r.Method {
				case http.MethodGet:
					gets++
				case http.MethodPatch:
					patches++
					override = !tc.clear
					model = tc.finalModel
					rev = strings.Repeat("b", 64)
					var got map[string]any
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != 3 || got["harness"] != "claude-code" || got["expectedRevision"] != strings.Repeat("a", 64) {
						t.Errorf("bad narrow mutation %v %v", got, err)
					}
					if tc.clear {
						if got["clear"] != true {
							t.Errorf("missing clear: %v", got)
						}
					} else if got["model"] != model {
						t.Errorf("missing model: %v", got)
					}
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": rev, "reviewers": []any{}, "inheritedReviewer": map[string]string{"harness": "claude-code", "model": model}, "inheritedOverride": override})
			}))
			defer srv.Close()
			writeRunFileFor(t, cfg, srv)
			args := append([]string{"project", "set-reviewer-model", "demo", "--reviewer", "claude-code"}, tc.flagArgs...)
			_, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
			if err != nil || gets != 1 || patches != 1 {
				t.Fatalf("inherited command %v %s GET=%d PATCH=%d", err, stderr, gets, patches)
			}
		})
	}
}
