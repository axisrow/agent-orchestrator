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
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case "GET":
			json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": rev, "reviewers": []any{map[string]string{"harness": "claude-code", "model": "old"}}})
		case "PATCH":
			var got map[string]string
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != 3 || got["harness"] != "claude-code" || got["model"] != "glm-5.3-flash" || got["expectedRevision"] != rev {
				t.Errorf("unexpected narrow mutation: %v %v", got, err)
			}
			json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": strings.Repeat("b", 64), "reviewers": []any{map[string]string{"harness": "claude-code", "model": "glm-5.3-flash"}}})
		default:
			w.WriteHeader(405)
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
		w.WriteHeader(405)
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "project", "set-reviewer-model", "demo", "--reviewer", "claude-code", "--model", "glm-5.3-flash")
	if err == nil || !strings.Contains(err.Error(), "inherited reviewer") || gets != 1 || patches != 0 {
		t.Fatalf("expected inherited refusal before PATCH; got %v GET=%d PATCH=%d", err, gets, patches)
	}
}

func TestProjectSetReviewerModelInherited(t *testing.T) {
	cfg := setConfigEnv(t)
	var gets, patches int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mode := "old"
		rev := strings.Repeat("a", 64)
		if r.Method == http.MethodGet {
			gets++
		} else if r.Method == http.MethodPatch {
			patches++
			mode = "glm-5.3-flash"
			rev = strings.Repeat("b", 64)
			var got map[string]string
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != 3 || got["harness"] != "claude-code" || got["model"] != mode || got["expectedRevision"] != strings.Repeat("a", 64) {
				t.Errorf("bad narrow mutation %v %v", got, err)
			}
		} else {
			w.WriteHeader(405)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"projectId": "demo", "revision": rev, "reviewers": []any{}, "inheritedReviewer": map[string]string{"harness": "claude-code", "model": mode}})
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	_, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "project", "set-reviewer-model", "demo", "--reviewer", "claude-code", "--model", "glm-5.3-flash")
	if err != nil || gets != 1 || patches != 1 {
		t.Fatalf("inherited command %v %s GET=%d PATCH=%d", err, stderr, gets, patches)
	}
}
