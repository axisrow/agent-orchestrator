package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// A successful PR creation on a branch outside the worker namespace yields a
// known URL. The daemon can acknowledge the hook and die before its background
// claim ever reads the provider. Reopening the actual DB must recover it.
func TestCreatedPRClaimSurvivesDaemonRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "p", Path: t.TempDir(), RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "p", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Metadata: domain.SessionMetadata{Branch: "ao/p-1/root", WorkspacePath: t.TempDir()}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://github.com/acme/repo/pull/42"
	remote := &recoveryClaimSCM{claimTargetSCM: claimTargetSCM{}, now: now, unavailable: true}
	svc := NewWithDeps(Deps{Store: st, SCM: remote, GithubIdentity: alice()})
	var queued int
	svc.runBackground = func(func()) { queued++ } // crash with the acknowledged job still in memory
	if err := svc.ClaimCreatedPRs(ctx, rec.ID, []string{url, url}); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("queued work=%d", queued)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Restart while unavailable; later the exact same provider PR is readable.
	newSvc := NewWithDeps(Deps{Store: st, SCM: remote, GithubIdentity: alice()})
	newSvc.runBackground = runInline
	// First pass must retain the receipt on a remote outage.
	if err := newSvc.RecoverCreatedPRClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.ListCreatedPRClaims(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("receipt lost or duplicated: %v %v", pending, err)
	}
	remote.unavailable = false
	if err := newSvc.RecoverCreatedPRClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if err := newSvc.RecoverCreatedPRClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.ListCreatedPRClaims(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("claim not settled: %v %v", pending, err)
	}
	prs, err := st.ListPRsBySession(ctx, rec.ID)
	if err != nil || len(prs) != 1 || prs[0].URL != url {
		t.Fatalf("after restart and provider recovery: owned=%v err=%v; want exactly existing PR (no new creation)", prs, err)
	}
	if remote.successfulReads != 1 {
		t.Fatalf("readbacks=%d, want one", remote.successfulReads)
	}
}

type recoveryClaimSCM struct {
	claimTargetSCM
	now             time.Time
	unavailable     bool
	successfulReads int
}

func (f *recoveryClaimSCM) FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	if f.unavailable {
		return nil, errors.New("simulated GitHub disconnect")
	}
	f.successfulReads++
	obs, err := f.claimTargetSCM.FetchPullRequests(ctx, refs)
	obs[0].PR.SourceBranch = "perf/other-branch"
	obs[0].PR.Author = "alice"
	obs[0].PR.CreatedAtProvider = f.now.Add(time.Second)
	return obs, err
}
