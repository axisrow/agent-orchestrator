package adapters_test

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/grok"
)

type testAdapter struct{ manifest adapters.Manifest }

func (a testAdapter) Manifest() adapters.Manifest { return a.manifest }

func TestGrokModuleRegistration(t *testing.T) {
	r := adapters.NewRegistry()
	m := grok.New().Manifest()
	if m.Module == nil || m.Module.SchemaVersion != 1 || m.Module.AdapterVersion != m.Version || m.Module.Source != "https://x.ai/cli" {
		t.Fatalf("manifest %+v", m)
	}
	m.Module.SchemaVersion++
	if err := r.Register(testAdapter{m}); err == nil {
		t.Fatal("unsupported manifest accepted")
	}
	if err := r.Register(grok.New()); err != nil {
		t.Fatal(err)
	}
}
