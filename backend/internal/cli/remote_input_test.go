package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestRemoteInputSnapshotExactGeneration(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "exact", true: "stale"}[mismatch], func(t *testing.T) {
			result, err := readLocalSnapshot(t.Context(), "A", func(_ context.Context, method, path string, body, out any, h map[string]string) error {
				if method != http.MethodGet || body != nil {
					t.Fatal("mutating snapshot")
				}
				switch path {
				case "/api/v1/identity":
					return json.Unmarshal([]byte(`{"hostId":"A","apiVersion":1}`), out)
				case "/api/v1/projects":
					return json.Unmarshal([]byte(`{"projects":[{"id":"p","name":"P"}]}`), out)
				case "/api/v1/sessions?active=true":
					return json.Unmarshal([]byte(`{"sessions":[{"id":"worker","projectId":"p","kind":"worker","mode":"tui","terminalGeneration":"g1","isTerminated":false,"activity":{"state":"active"}},{"id":"other","projectId":"p","kind":"worker","mode":"tui","terminalGeneration":"g1","isTerminated":false,"activity":{"state":"active"}}]}`), out)
				case "/internal/ssh-input":
					if h["X-AO-Expected-Host-ID"] != "A" {
						t.Fatal("unfenced grant read")
					}
					gen := "g1"
					if mismatch {
						gen = "old"
					}
					b, _ := json.Marshal(remoteInputTarget{Session: "worker", Generation: gen, GrantID: "grant1", ExpiresAt: time.Now().Add(time.Minute)})
					return json.Unmarshal(b, out)
				default:
					t.Fatalf("unexpected %s", path)
					return nil
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if (result.Sessions[0].Interactive != nil) == mismatch || result.Sessions[1].Interactive != nil {
				t.Fatal("incorrect grant projection")
			}
		})
	}
}

func TestRemoteInputRelayRequiresOpenedBoundSession(t *testing.T) {
	data := []byte(`{"ch":"terminal","id":"worker","type":"data","data":"bg=="}`)
	opened := false
	if f, _ := relayClientFrame(data, "worker", "worker", &opened, false); f != nil {
		t.Fatal("default forwarded input")
	}
	if f, _ := relayClientFrame(data, "worker", "worker", &opened, true); f != nil {
		t.Fatal("input before open")
	}
	if f, _ := relayClientFrame([]byte(`{"ch":"terminal","id":"worker","type":"open"}`), "worker", "worker", &opened, true); f == nil {
		t.Fatal("open refused")
	}
	if f, _ := relayClientFrame(data, "worker", "worker", &opened, true); f == nil || f.Data != "bg==" || f.ID != "worker" {
		t.Fatal("bound input lost")
	}
	if f, _ := relayClientFrame([]byte(`{"ch":"terminal","id":"other","type":"data","data":"eQ=="}`), "worker", "worker", &opened, true); f != nil {
		t.Fatal("foreign input")
	}
}
