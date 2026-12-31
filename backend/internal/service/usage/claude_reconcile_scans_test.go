package usage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type continuationScanCounter struct {
	collectorStore
	probePath string
	scans     int
}

func (s *continuationScanCounter) HasUsageSourceByPath(ctx context.Context, path string) (bool, error) {
	if path == s.probePath {
		s.scans++
	}
	return s.collectorStore.HasUsageSourceByPath(ctx, path)
}

func TestReconcileSourcesDeduplicatesClaudeContinuationScans(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lastState  domain.UsageBindingState
		firstScans int
	}{
		{"active bindings", domain.UsageBindingActive, 1},
		{"finalizing binding still scans", domain.UsageBindingFinalizing, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := collectorTestStore(t)
			now := time.Now().UTC()
			workspace := t.TempDir()
			session, err := store.CreateSession(ctx, domain.SessionRecord{
				ProjectID: "usage-test",
				Kind:      domain.KindWorker,
				Harness:   domain.HarnessClaudeCode,
				Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
				Metadata:  domain.SessionMetadata{WorkspacePath: workspace},
				CreatedAt: now,
				UpdatedAt: now,
			})
			mustNoError(t, err)
			root := t.TempDir()
			seedCollectorUsageBinding(t, store, session, "root-a", domain.UsageBindingActive, now, "")
			seedCollectorUsageBinding(t, store, session, "root-b", tc.lastState, now, "")
			for _, name := range []string{"root-a", "root-b", "scan-probe"} {
				writeUsageFixture(t, filepath.Join(root, "workspace", name+".jsonl"), "{\"type\":\"assistant\"}\n")
			}
			probePath, err := filepath.EvalSymlinks(filepath.Join(root, "workspace", "scan-probe.jsonl"))
			mustNoError(t, err)
			// The probe never becomes a source: it has no transcript metadata.
			// Its claim check is reached once per continuation scan.
			counted := &continuationScanCounter{collectorStore: store, probePath: probePath}
			collector := NewCollector(counted, SourceRoots{ClaudeProjects: root}, nil)
			mustNoError(t, collector.ReconcileSources(ctx, -1))
			if got := counted.scans; got != tc.firstScans {
				t.Fatalf("first pass probed folder %d times, want %d", got, tc.firstScans)
			}
			if tc.lastState == domain.UsageBindingActive {
				mustNoError(t, collector.ReconcileSources(ctx, -1))
				if got := counted.scans; got != 2 {
					t.Fatalf("two passes probed folder %d times, want 2", got)
				}
			}
		})
	}
}
