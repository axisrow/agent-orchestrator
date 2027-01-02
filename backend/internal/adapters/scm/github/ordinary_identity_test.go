package github

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestReadAuthenticatedIdentityBypassesCachedAccount(t *testing.T) {
	f := newFakeGH(t)
	count := 0
	f.on(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
		count++
		login := "Alice"
		if count > 1 {
			login = "Bob"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"login": login, "type": "User"})
	})
	p := newProviderForTest(t, f)
	first, err := p.AuthenticatedIdentity(ctx())
	if err != nil || first != (ports.SCMIdentity{Login: "Alice", Human: true}) {
		t.Fatalf("initial=%+v %v", first, err)
	}
	next, err := p.ReadAuthenticatedIdentity(ctx())
	if err != nil || next != (ports.SCMIdentity{Login: "Bob", Human: true}) {
		t.Fatalf("fresh=%+v %v", next, err)
	}
	cached, err := p.AuthenticatedIdentity(ctx())
	if err != nil || cached != first || f.callsTo(http.MethodGet, "/user") != 2 {
		t.Fatalf("cached=%+v %v", cached, err)
	}
}

func TestReadAuthenticatedMergeOwnerNativeID(t *testing.T) {
	for _, name := range []string{"exact", "missing", "malformed", "bot", "whitespace"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGH(t)
			user := map[string]any{"login": "Alice", "type": "User", "id": 123}
			switch name {
			case "missing":
				delete(user, "id")
			case "malformed":
				user["id"] = "123"
			case "bot":
				user["type"] = "Bot"
			case "whitespace":
				user["login"] = " Alice "
			}
			f.on(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(user) })
			p := newProviderForTest(t, f)
			// Legacy cached identity still tolerates an absent/malformed native ID.
			if _, err := p.AuthenticatedIdentity(ctx()); err != nil {
				t.Fatalf("legacy identity changed: %v", err)
			}
			got, err := p.ReadAuthenticatedMergeOwner(ctx())
			valid := err == nil && got.ID == 123 && got.Login == "Alice" && got.Human
			if valid != (name == "exact") {
				t.Fatalf("ordinary identity=%+v %v", got, err)
			}
		})
	}
}
