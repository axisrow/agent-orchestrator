package scm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// A creation POST may have succeeded remotely, but no URL was returned to AO.
// A PR on the known worker namespace is recoverable without re-creating it.
func TestCreatedPRRecoveredByExistingObserverWithoutReceipt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "p", Path: t.TempDir(), RepoOriginURL: "https://github.com/o/r.git", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "p", Kind: domain.KindWorker, Harness: domain.HarnessFake, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, Metadata: domain.SessionMetadata{Branch: "feat/root", WorkspacePath: t.TempDir()}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	observed := testObs(42)
	observed.PR.SourceBranch = "feat/root"
	observed.PR.HeadRepo = "o/r"
	observed.PR.BaseRepo = "o/r"
	observed.PR.Author = "alice"
	observed.PR.CreatedAtProvider = now.Add(time.Second)
	provider := &fakeProvider{identity: ports.SCMIdentity{Login: "alice", Human: true}, listErr: errors.New("simulated GitHub disconnect"), openPRs: map[string][]ports.SCMPRObservation{prKey(testRepo, 0): {observed.PR}}, observations: map[string]ports.SCMObservation{prKey(testRepo, 42): observed}}
	config := Config{Logger: quietSlog(), Clock: func() time.Time { return now.Add(time.Minute) }, ScopedIdentityResolver: provider}
	_ = New(provider, st, nil, config).Poll(ctx)
	if prs, err := st.ListPRsBySession(ctx, rec.ID); err != nil || len(prs) != 0 {
		t.Fatalf("unexpected PR during outage: %v %v", prs, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	provider.listErr = nil
	obs := New(provider, st, nil, config)
	for i := 0; i < 2; i++ {
		if err := obs.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if prs, err := st.ListPRsBySession(ctx, rec.ID); err != nil || len(prs) != 1 || prs[0].Number != 42 {
		t.Fatalf("existing PR not recovered: %v %v", prs, err)
	}
}
