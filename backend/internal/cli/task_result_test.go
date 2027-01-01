package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAssignedTaskDurableResult(t *testing.T) {
	const privateRef = "/private/opaque/path"
	const reportAt = "2026-12-31T12:00:00Z"
	done := func(id, session, project, delivery, lastError string) map[string]any {
		return map[string]any{"id": id, "sessionId": session, "projectId": project, "createdAt": reportAt, "state": "done", "deliveryState": delivery, "lastError": lastError,
			"note": "private worker note", "outputs": []map[string]string{{"kind": "pr_created", "reference": "https://private.example/pr"}, {"kind": "artifact", "reference": privateRef}}}
	}
	pending := func() map[string]any {
		return done("rpt_test", "worker-1", "p", "pending", "project has no active orchestrator")
	}
	for _, tc := range []struct {
		name, status, latestPrompt string
		reports                    []map[string]any
		wantResult                 bool
		delivery                   string
		missing                    bool
	}{
		{name: "recipientless", status: "starting", reports: []map[string]any{pending()}, wantResult: true, delivery: "pending", missing: true},
		{name: "legacy acknowledged", status: "done", reports: []map[string]any{done("rpt_test", "worker-1", "p", "acknowledged", "")}, wantResult: true, delivery: "acknowledged"},
		{name: "claimed", status: "starting", reports: []map[string]any{done("rpt_test", "worker-1", "p", "claimed", "")}, wantResult: true, delivery: "claimed"},
		{name: "stale delivery not superseded", status: "starting", reports: []map[string]any{done("rpt_test", "worker-1", "p", "stale", "private raw error")}, wantResult: true, delivery: "stale"},
		{name: "superseded", status: "starting", reports: []map[string]any{done("rpt_test", "worker-1", "p", "stale", "superseded by a newer prompt to this session")}},
		{name: "newer prompt", status: "starting", latestPrompt: "2026-12-31T12:01:00Z", reports: []map[string]any{pending()}},
		{name: "newer checkpoint", status: "starting", reports: []map[string]any{pending(), {"id": "rpt_new", "sessionId": "worker-1", "projectId": "p", "createdAt": "2026-12-31T12:01:00Z", "state": "checkpoint", "deliveryState": "pending"}}},
		{name: "other session or project", status: "starting", reports: []map[string]any{done("rpt_other", "worker-2", "p", "pending", ""), done("rpt_other2", "worker-1", "q", "pending", "")}},
		{name: "other session not superseding", status: "starting", reports: []map[string]any{pending(), done("rpt_other", "worker-2", "p", "pending", "")}, wantResult: true, delivery: "pending", missing: true},
		{name: "missing report identity", status: "starting", reports: []map[string]any{done("", "worker-1", "p", "pending", "")}},
		{name: "unsafe report identity", status: "starting", reports: []map[string]any{done("../secret", "worker-1", "p", "pending", "")}},
		{name: "unknown delivery", status: "starting", reports: []map[string]any{done("rpt_test", "worker-1", "p", "bogus", "")}},
		{name: "missing report", status: "starting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			reportReads := 0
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
					s := map[string]any{"id": "worker-1", "projectId": "p", "kind": "worker", "status": "idle", "statusReadiness": "ready", "outputType": "artifact", "activity": map[string]string{"state": "idle"}}
					if tc.latestPrompt != "" {
						s["lastUserMessageAt"] = tc.latestPrompt
					}
					json.NewEncoder(w).Encode(map[string]any{"session": s})
				case "/api/v1/reports":
					if r.URL.Query().Get("projectId") != "p" {
						t.Errorf("wrong project %s", r.URL.RawQuery)
					}
					reportReads++
					json.NewEncoder(w).Encode(map[string]any{"reports": tc.reports})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "task", "status", "worker-1", "--json")
			var got taskResult
			if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.Status != tc.status || got.SuperAO.VerifiedReady || reportReads != 1 {
				t.Fatalf("status=%s reads=%d err=%v out=%s", got.Status, reportReads, err, out)
			}
			for _, secret := range []string{privateRef, "private worker note", "private raw error", "https://private.example/pr", "../secret"} {
				if strings.Contains(out, secret) {
					t.Fatalf("raw untrusted value leaked: %s", secret)
				}
			}
			result := got.SuperAO.Result
			if (result != nil) != tc.wantResult {
				t.Fatalf("result presence=%v want=%v", result != nil, tc.wantResult)
			}
			if result != nil {
				if result.ReportID != "rpt_test" || result.ReportedAt.IsZero() || result.State != "reported_done" || string(result.DeliveryState) != tc.delivery || result.RecipientMissing != tc.missing || len(result.ArtifactOutputs) != 1 || result.ArtifactOutputs[0].OutputIndex != 1 || result.ArtifactOutputs[0].ReferenceSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(privateRef))) {
					t.Fatalf("invalid result: %+v", result)
				}
			}
		})
	}
}
