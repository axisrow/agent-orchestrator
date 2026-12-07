package session

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// TestClaimPRTrustedRepositoryVerdicts pins the claim gate's verdict for every
// (canonical, origin, PR repo) triple of a two-repo project: the fork is the
// configured canonicalRepoURL, the upstream is the checkout origin, and a
// repository may answer under a renamed owner. Issue #409.
func TestClaimPRTrustedRepositoryVerdicts(t *testing.T) {
	// GitHub repository ids as the resolver would report them: renames keep
	// the id, different repositories never share one.
	identities := map[string]ports.GitHubRepository{
		"untrivial-ai/agent-orchestrator":    {ID: 42, FullName: "OrchestratorInc/agent-orchestrator"},
		"orchestratorinc/agent-orchestrator": {ID: 42, FullName: "OrchestratorInc/agent-orchestrator"},
		"axisrow/agent-orchestrator-old":     {ID: 7, FullName: "axisrow/agent-orchestrator"},
		"axisrow/agent-orchestrator":         {ID: 7, FullName: "axisrow/agent-orchestrator"},
		"orchestratorinc/lookalike":          {ID: 99, FullName: "OrchestratorInc/lookalike"},
		"stranger/agent-orchestrator":        {ID: 5, FullName: "stranger/agent-orchestrator"},
	}
	for _, tc := range []struct {
		name              string
		canonical, origin string
		ref               string
		repos             *fakeGitHubRepos
		wantErr           error
	}{
		// The live agent-orchestrator project: canonical = fork, origin = upstream mirror.
		{"canonical fork PR", "https://github.com/axisrow/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/axisrow/agent-orchestrator/pull/5", &fakeGitHubRepos{repos: identities}, nil},
		{"origin mirror PR under its old name", "https://github.com/axisrow/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator/pull/6", &fakeGitHubRepos{repos: identities}, nil},
		{"origin PR under its renamed owner", "https://github.com/axisrow/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/OrchestratorInc/agent-orchestrator/pull/7", &fakeGitHubRepos{repos: identities}, nil},
		// The canonical fork itself was renamed: a PR under the new name is on a
		// trusted repository, verified by resolved id.
		{"canonical PR under its renamed owner", "https://github.com/axisrow/agent-orchestrator-old", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/axisrow/agent-orchestrator/pull/8", &fakeGitHubRepos{repos: identities}, nil},
		{"canonical rename with failing resolver stays rejected", "https://github.com/axisrow/agent-orchestrator-old", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/axisrow/agent-orchestrator/pull/8", &fakeGitHubRepos{err: errors.New("offline")}, ErrProjectMismatch},
		{"origin rename with failing resolver stays rejected", "https://github.com/axisrow/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/OrchestratorInc/agent-orchestrator/pull/7", &fakeGitHubRepos{err: errors.New("offline")}, ErrProjectMismatch},
		// No trust without a verified match.
		{"foreign repository", "https://github.com/axisrow/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/stranger/agent-orchestrator/pull/9", &fakeGitHubRepos{repos: identities}, ErrProjectMismatch},
		{"same owner, different repository id", "https://github.com/axisrow/agent-orchestrator", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/OrchestratorInc/lookalike/pull/10", &fakeGitHubRepos{repos: identities}, ErrProjectMismatch},
		{"renamed owner without canonical trust", "", "https://github.com/Untrivial-ai/agent-orchestrator", "https://github.com/axisrow/agent-orchestrator/pull/11", &fakeGitHubRepos{repos: identities}, ErrProjectMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.sessions["demo-1"] = domain.SessionRecord{ID: "demo-1", ProjectID: "demo", Kind: domain.KindWorker, Metadata: domain.SessionMetadata{WorkspacePath: "/ws"}}
			st.projects["demo"] = domain.ProjectRecord{ID: "demo", RepoOriginURL: tc.origin, Config: domain.ProjectConfig{CanonicalRepoURL: tc.canonical}}
			scm := &claimTargetSCM{}
			claimer := &fakePRClaimer{}
			svc := NewWithDeps(Deps{Store: st, SCM: scm, PRClaimer: claimer})
			svc.SetGitHubRepositoryResolver(tc.repos)

			_, err := svc.ClaimPR(context.Background(), "demo-1", tc.ref, ClaimPROptions{})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil && (len(scm.refs) != 0 || claimer.called) {
				t.Fatal("rejected claim reached SCM or storage")
			}
		})
	}
}
