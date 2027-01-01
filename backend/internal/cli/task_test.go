package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAssignedTaskStartStrictReceipt(t *testing.T) {
	for _, tc := range []struct {
		name                string
		loseFirst, conflict bool
		extra               []string
		wantPosts, wantCode int
	}{{name: "receipt", wantPosts: 1}, {name: "lost reply", loseFirst: true, wantPosts: 2}, {name: "conflict", conflict: true, wantPosts: 1, wantCode: 1}, {name: "unsupported base", extra: []string{"--base", "feature"}, wantCode: 2}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			posts := 0
			var first taskDelegateRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/telemetry/cli-invoked" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/orchestrators/delegate" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				posts++
				var req taskDelegateRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if req.ProjectID != "p" || req.ClientRequestID != "assignment-1" || req.Brief != "work" {
					t.Errorf("request: %+v", req)
				}
				if posts == 1 {
					first = req
				} else if req != first {
					t.Errorf("retry changed request: %+v != %+v", req, first)
				}
				if tc.loseFirst && posts == 1 {
					h := w.(http.Hijacker)
					conn, _, err := h.Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.conflict {
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"code":"CLIENT_REQUEST_CONFLICT","message":"private-daemon-path"}`)
					return
				}
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"ok":true,"workerId":"worker-1"}`)
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			args := append([]string{"task", "start", "work", "--worker", "--project", "p", "--request-id", "assignment-1", "--json"}, tc.extra...)
			out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
			if strings.Contains(out, "private-daemon-path") || (err != nil && strings.Contains(err.Error(), "private-daemon-path")) {
				t.Fatal("raw daemon error leaked")
			}
			if posts != tc.wantPosts || ExitCode(err) != tc.wantCode {
				t.Fatalf("posts=%d code=%d err=%v out=%s", posts, ExitCode(err), err, out)
			}
			if tc.wantCode == 0 {
				var result taskResult
				if e := json.Unmarshal([]byte(out), &result); e != nil || result.TaskID != "worker-1" || result.Status != "starting" || result.SuperAO.VerifiedReady || result.SuperAO.AssignmentID != "assignment-1" {
					t.Fatalf("receipt %+v err=%v", result, e)
				}
			}
		})
	}
}

func TestAssignedTaskStatusNoFalseReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, activity, report, expected string
		code                             int
	}{{"idle without report", "idle", "", "starting", 0}, {"active", "active", "", "running", 0}, {"blocked", "blocked", "", "needs_input", 3}, {"pending done", "idle", "pending", "starting", 0}, {"acknowledged done", "idle", "acknowledged", "done", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/telemetry/cli-invoked" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method != http.MethodGet {
					t.Errorf("unexpected write: %s", r.Method)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/sessions/worker-1":
					fmt.Fprintf(w, `{"session":{"id":"worker-1","projectId":"p","kind":"worker","status":"idle","statusReadiness":"ready","outputType":"artifact","activity":{"state":%q}}}`, tc.activity)
				case "/api/v1/reports":
					if tc.report == "" {
						fmt.Fprint(w, `{"reports":[]}`)
					} else {
						fmt.Fprintf(w, `{"reports":[{"sessionId":"worker-1","projectId":"p","createdAt":"2026-12-31T12:00:00Z","state":"done","deliveryState":%q,"outputs":[{"kind":"artifact","reference":"artifact-1"}]}]}`, tc.report)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "task", "status", "worker-1", "--json")
			var result taskResult
			if e := json.Unmarshal([]byte(out), &result); e != nil || result.Status != tc.expected || result.SuperAO.VerifiedReady || ExitCode(err) != tc.code {
				t.Fatalf("result=%+v decode=%v err=%v out=%s", result, e, err, out)
			}
		})
	}
}

func TestAssignedTaskWaitUsesObservationOnly(t *testing.T) {
	cfg := setConfigEnv(t)
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sessions/worker-1" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		reads++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"session":{"id":"worker-1","kind":"worker","statusReadiness":"ready","activity":{"state":"active"}}}`)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	for _, tc := range []struct {
		until string
		code  int
	}{{"started", 0}, {"done", 4}} {
		before := reads
		out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "task", "wait", "worker-1", "--until", tc.until, "--timeout", map[string]string{"started": "7s", "done": "100ms"}[tc.until], "--json")
		var result taskResult
		if e := json.Unmarshal([]byte(out), &result); e != nil || result.Status != "running" || result.SuperAO.VerifiedReady || ExitCode(err) != tc.code || reads <= before {
			t.Fatalf("until=%s result=%+v err=%v read=%d decode=%v", tc.until, result, err, reads, e)
		}
	}
}

func TestAssignedTaskRejectsUnconfirmedReceipts(t *testing.T) {
	type reply struct {
		code int
		body string
	}
	for _, tc := range []struct {
		name    string
		replies []reply
	}{
		{"false ok", []reply{{202, `{"ok":false,"workerId":"worker-1"}`}}},
		{"missing ok", []reply{{202, `{"workerId":"worker-1"}`}}},
		{"no worker id", []reply{{202, `{"ok":true}`}}},
		{"invalid worker id", []reply{{202, `{"ok":true,"workerId":"../other"}`}}},
		{"empty response", []reply{{204, ""}}},
		{"partial response then empty", []reply{{202, `{"ok":true,"workerId":"worker-1","workerId":42}`}, {204, ""}}},
		{"partial response then empty object", []reply{{202, `{"ok":true,"workerId":"worker-1","workerId":42}`}, {202, `{}`}}},
		{"ambiguous post-commit failure", []reply{{500, `{"code":"SPAWN_INTERNAL","message":"error reading committed session"}`}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			posts := 0
			var first taskDelegateRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/telemetry/cli-invoked" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/orchestrators/delegate" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				var req taskDelegateRequest
				if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
					t.Error(e)
				}
				if posts == 0 {
					first = req
				} else if req != first {
					t.Errorf("changed retry %+v != %+v", req, first)
				}
				if posts >= len(tc.replies) {
					t.Error("unexpected retry")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				resp := tc.replies[posts]
				posts++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.code)
				fmt.Fprint(w, resp.body)
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "task", "start", "work", "--worker", "--project", "p", "--request-id", "assignment-1", "--json")
			var result taskResult
			if e := json.Unmarshal([]byte(out), &result); e != nil || result.TaskID != "" || len(result.SessionIDs) != 0 || result.SuperAO.AssignmentID != "assignment-1" || result.SuperAO.VerifiedReady || ExitCode(err) != 4 || posts != len(tc.replies) {
				t.Fatalf("receipt %+v err=%v decode=%v posts=%d", result, err, e, posts)
			}
		})
	}
}

func TestAssignedTaskInvalidIDNoGet(t *testing.T) {
	cfg := setConfigEnv(t)
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		reads++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	for _, name := range []string{"status", "wait"} {
		for _, id := range []string{".", "..", "a/b", " a", "a ", ""} {
			_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "task", name, id, "--json")
			if ExitCode(err) != 2 || reads != 0 {
				t.Fatalf("%s %q code=%d reads=%d", name, id, ExitCode(err), reads)
			}
		}
	}
}

func TestAssignedTaskInterruptedAfterSubmission(t *testing.T) {
	cfg := setConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/orchestrators/delegate" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		posts++
		var req taskDelegateRequest
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil || req.ClientRequestID != "assignment-1" {
			t.Errorf("request %+v err=%v", req, e)
		}
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	var out, stderr bytes.Buffer
	root := NewRootCommand(Deps{Out: &out, Err: &stderr, ProcessAlive: func(int) bool { return true }})
	root.SetContext(ctx)
	root.SetArgs([]string{"task", "start", "work", "--worker", "--project", "p", "--request-id", "assignment-1", "--json"})
	err := root.Execute()
	var result taskResult
	if e := json.Unmarshal(out.Bytes(), &result); e != nil || result.TaskID != "" || result.SuperAO.AssignmentID != "assignment-1" || ExitCode(err) != 4 || posts != 1 {
		t.Fatalf("interrupted receipt %+v err=%v decode=%v posts=%d", result, err, e, posts)
	}
}
