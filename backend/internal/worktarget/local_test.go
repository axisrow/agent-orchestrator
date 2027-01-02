package worktarget

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func localBindingFixture(t *testing.T) (Authority, Observation) {
	t.Helper()
	root := t.TempDir()
	patch := "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1 +1 @@\n-old\n+new\n"
	digest := sha256.Sum256([]byte(patch))
	git := GitRevision{
		BaseRef: "refs/heads/main", BaseSHA: strings.Repeat("a", 40), BaseTreeSHA: strings.Repeat("b", 40),
		HeadSHA: strings.Repeat("c", 40), HeadTreeSHA: strings.Repeat("d", 40), MergeBaseSHA: strings.Repeat("e", 40),
		HeadBranch: "worker", PatchSHA256: hex.EncodeToString(digest[:]),
	}
	authority := Authority{
		Identity: Identity{
			Kind: LocalGit, ChangeID: "change-1", ChangeRevision: 3,
			Scope: Scope{OwnerID: "owner", ProjectID: "project", RepositoryID: "repo-1",
				HostID: "host", ImplementationSessionID: "session-1", RepositoryRevision: 2},
			Git: git, WorkflowRevision: 4, WorkflowHash: "sha256:" + strings.Repeat("f", 64), RegistryRevision: 5,
		},
		RepositoryRoot: filepath.Join(root, "repo"), WorktreeRoot: filepath.Join(root, "worker"),
		GitCommonDir: filepath.Join(root, "repo", ".git"),
	}
	observed := Observation{Git: git, RepositoryRoot: authority.RepositoryRoot,
		WorktreeRoot: authority.WorktreeRoot, GitCommonDir: authority.GitCommonDir, Patch: patch}
	return authority, observed
}

func TestBindLocalReviewAndQACheckoutShareIdentity(t *testing.T) {
	a, o := localBindingFixture(t)
	pinned, err := BindLocal(a, o)
	if err != nil {
		t.Fatal(err)
	}
	review, err := pinned.ReviewInput()
	if err != nil || review.Identity != a.Identity || review.BaseSHA != o.Git.BaseSHA ||
		review.HeadSHA != o.Git.HeadSHA || review.MergeBaseSHA != o.Git.MergeBaseSHA || review.Diff != o.Patch {
		t.Fatalf("standalone comparison not pinned: %v", err)
	}
	qa, err := pinned.QACheckoutInput()
	if err != nil || qa.Identity != review.Identity || qa.CheckoutSHA != o.Git.HeadSHA ||
		qa.CheckoutTree != o.Git.HeadTreeSHA {
		t.Fatalf("QA checkout identity not pinned: %v", err)
	}
	if !pinned.Matches(review.Identity) || !pinned.Matches(qa.Identity) {
		t.Fatal("local identity not comparable")
	}
	data, err := json.Marshal(pinned.Identity())
	if err != nil || strings.Contains(string(data), a.RepositoryRoot) || strings.Contains(string(data), "PRURL") ||
		strings.Contains(string(data), o.Patch) {
		t.Fatal("durable identity exposed local paths, patch contents or fake PR")
	}
	// The binder returned value copies; a caller cannot mutate its identity.
	review.Identity.Scope.OwnerID = "elsewhere"
	if pinned.Identity() != a.Identity {
		t.Fatal("pinned identity mutated through returned review input")
	}
}

func TestBindLocalRejectsMalformedOrMismatchedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Authority, *Observation)
	}{
		{"wrong kind", func(a *Authority, _ *Observation) { a.Identity.Kind = "scm_pr" }},
		{"fake PR ID", func(a *Authority, _ *Observation) { a.Identity.ChangeID = "https://github.com/x/y/pull/1" }},
		{"missing owner", func(a *Authority, _ *Observation) { a.Identity.Scope.OwnerID = "" }},
		{"missing project", func(a *Authority, _ *Observation) { a.Identity.Scope.ProjectID = "" }},
		{"missing repository", func(a *Authority, _ *Observation) { a.Identity.Scope.RepositoryID = "" }},
		{"missing host", func(a *Authority, _ *Observation) { a.Identity.Scope.HostID = "" }},
		{"missing session", func(a *Authority, _ *Observation) { a.Identity.Scope.ImplementationSessionID = "" }},
		{"registration generation", func(a *Authority, _ *Observation) { a.Identity.Scope.RepositoryRevision = 0 }},
		{"change generation", func(a *Authority, _ *Observation) { a.Identity.ChangeRevision = 0 }},
		{"workflow generation", func(a *Authority, _ *Observation) { a.Identity.WorkflowRevision = 0 }},
		{"registry generation", func(a *Authority, _ *Observation) { a.Identity.RegistryRevision = 0 }},
		{"workflow hash", func(a *Authority, _ *Observation) { a.Identity.WorkflowHash = "" }},
		{"relative trusted repository", func(a *Authority, o *Observation) {
			a.RepositoryRoot, o.RepositoryRoot = "relative", "relative"
		}},
		{"foreign repository path", func(_ *Authority, o *Observation) { o.RepositoryRoot += "-foreign" }},
		{"foreign worktree path", func(_ *Authority, o *Observation) { o.WorktreeRoot += "-foreign" }},
		{"foreign common path", func(_ *Authority, o *Observation) { o.GitCommonDir += "-foreign" }},
		{"base branch", func(_ *Authority, o *Observation) { o.Git.BaseRef = "refs/heads/other" }},
		{"base SHA", func(_ *Authority, o *Observation) { o.Git.BaseSHA = strings.Repeat("0", 40) }},
		{"head SHA", func(_ *Authority, o *Observation) { o.Git.HeadSHA = strings.Repeat("1", 40) }},
		{"base tree", func(_ *Authority, o *Observation) { o.Git.BaseTreeSHA = strings.Repeat("2", 40) }},
		{"head tree", func(_ *Authority, o *Observation) { o.Git.HeadTreeSHA = strings.Repeat("3", 40) }},
		{"merge base", func(_ *Authority, o *Observation) { o.Git.MergeBaseSHA = strings.Repeat("4", 40) }},
		{"head branch", func(_ *Authority, o *Observation) { o.Git.HeadBranch = "other" }},
		{"incorrect digest", func(_ *Authority, o *Observation) { o.Git.PatchSHA256 = strings.Repeat("1", 64) }},
		{"patch tamper", func(_ *Authority, o *Observation) { o.Patch += "+later content\n" }},
		{"oversize patch", func(_ *Authority, o *Observation) { o.Patch = strings.Repeat("x", maxLocalPatchBytes+1) }},
		{"empty patch", func(_ *Authority, o *Observation) { o.Patch = "" }},
		{"invalid matching OID", func(a *Authority, o *Observation) {
			a.Identity.Git.HeadSHA = strings.Repeat("0", 40)
			o.Git.HeadSHA = a.Identity.Git.HeadSHA
		}},
		{"mixed OID algorithm", func(a *Authority, o *Observation) {
			a.Identity.Git.HeadTreeSHA = strings.Repeat("a", 64)
			o.Git.HeadTreeSHA = a.Identity.Git.HeadTreeSHA
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, o := localBindingFixture(t)
			tc.edit(&a, &o)
			pinned, err := BindLocal(a, o)
			if !errors.Is(err, ErrLocalTargetBinding) || pinned.Identity() != (Identity{}) {
				t.Fatalf("malformed evidence bound: %v", err)
			}
			if _, err := pinned.ReviewInput(); !errors.Is(err, ErrLocalTargetBinding) {
				t.Fatal("invalid binding furnished review input")
			}
			if _, err := pinned.QACheckoutInput(); !errors.Is(err, ErrLocalTargetBinding) {
				t.Fatal("invalid binding furnished QA input")
			}
		})
	}
}

func TestLocalReceiptIdentityFencesScopeAndABA(t *testing.T) {
	a, o := localBindingFixture(t)
	pinned, err := BindLocal(a, o)
	if err != nil {
		t.Fatal(err)
	}
	receipt := pinned.Identity()
	for _, mutate := range []func(*Identity){
		func(i *Identity) { i.Scope.OwnerID = "other" },
		func(i *Identity) { i.Scope.ProjectID = "other" },
		func(i *Identity) { i.Scope.RepositoryID = "other" },
		func(i *Identity) { i.Scope.HostID = "other" },
		func(i *Identity) { i.Scope.ImplementationSessionID = "other" },
		func(i *Identity) { i.Scope.RepositoryRevision++ },
		func(i *Identity) { i.ChangeID = "other" },
		func(i *Identity) { i.ChangeRevision++ },
		func(i *Identity) { i.WorkflowRevision++ },
		func(i *Identity) { i.WorkflowHash = "sha256:" + strings.Repeat("a", 64) },
		func(i *Identity) { i.RegistryRevision++ },
		func(i *Identity) { i.Git.HeadTreeSHA = strings.Repeat("f", 40) },
	} {
		foreign := receipt
		mutate(&foreign)
		if pinned.Matches(foreign) {
			t.Fatal("stale or foreign identity matched")
		}
	}
	// Same commits and same policy digest may be reintroduced; monotonic
	// target/workflow revisions still distinguish the old observation.
	a.Identity.ChangeRevision++
	a.Identity.WorkflowRevision++
	next, err := BindLocal(a, o)
	if err != nil || next.Matches(receipt) {
		t.Fatalf("ABA local identity replay: %v", err)
	}
}
