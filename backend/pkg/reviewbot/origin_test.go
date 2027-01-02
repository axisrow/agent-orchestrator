package reviewbot

import (
	"strings"
	"testing"
	"time"
)

func TestDecideReview(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	later := now.Add(time.Hour)
	scope := Scope{Repository: PilotRepository, RepositoryID: 10, AppID: 11, InstallationID: 12, ActorID: 13, Login: "reviewer"}
	target := Target{Number: 1, RepoID: 10, HeadRepoID: 10, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), HeadRef: "topic", BaseRef: "main", DefaultBranch: "main", Open: true}
	human := func(id int64) ReviewActor {
		return ReviewActor{ID: id, PermissionID: id, RepositoryID: 10, Permission: "write", Type: "User"}
	}
	var p ReviewPolicy
	var o ReviewOrigin
	var a ReviewApproval
	for _, tc := range []struct {
		name           string
		change         func()
		origin, reason string
		allow          bool
	}{
		{"owner approves collaborator", func() { o.Approver.Permission = "admin" }, "collaborator", "approved_read_only", true},
		{"scoped approver approves owner", func() { o.Author, o.Approver = human(1), human(3); a.AuthorID, a.ApproverID = 1, 3 }, "owner", "approved_read_only", true},
		{"external with owner approval", func() { o.Author = human(4); a.AuthorID = 4 }, "external", "author_not_granted", false},
		{"revoked author grant", func() { delete(p.TrustedAuthors, 2) }, "external", "author_not_granted", false},
		{"expired author grant", func() { p.TrustedAuthors[2] = now }, "external", "author_not_granted", false},
		{"lookalike", func() { o.Author.PermissionID = 7 }, "external", "unverified_author", false},
		{"bot", func() { o.Author.Type = "Bot" }, "external", "unverified_author", false},
		{"revoked author permission", func() { o.Author.Permission = "read" }, "external", "unverified_author", false},
		{"missing author", func() { o.Author = ReviewActor{} }, "unknown", "missing_provenance", false},
		{"missing source time", func() { o.ObservedAt = time.Time{} }, "unknown", "missing_provenance", false},
		{"missing head owner", func() { o.HeadOwnerID = 0 }, "unknown", "missing_provenance", false},
		{"wrong repository", func() { o.Target.RepoID++ }, "unknown", "missing_provenance", false},
		{"permission for other repo", func() { o.Approver.RepositoryID++ }, "collaborator", "unverified_approver", false},
		{"expired authentication", func() { p.AuthExpiresAt = now }, "unknown", "unverified_owner", false},
		{"account switch", func() { p.AuthenticatedID++ }, "unknown", "unverified_owner", false},
		{"fork", func() { o.Target.HeadRepoID++ }, "external", "fork_or_owner_mismatch", false},
		{"owner mismatch", func() { o.HeadOwnerID++ }, "external", "fork_or_owner_mismatch", false},
		{"opt out", func() { o.Target.Labels = []string{"skip-review"} }, "unknown", "ineligible", false},
		{"draft", func() { o.Target.Draft = true }, "unknown", "ineligible", false},
		{"head changed", func() { o.Target.Head = strings.Repeat("c", 40) }, "collaborator", "invalid_approval", false},
		{"base changed", func() { o.Target.Base = strings.Repeat("d", 40) }, "collaborator", "invalid_approval", false},
		{"branch changed", func() { o.Target.HeadRef = "other" }, "collaborator", "invalid_approval", false},
		{"other PR", func() { a.Target.Number++ }, "collaborator", "invalid_approval", false},
		{"other installation", func() { a.Scope.InstallationID++ }, "collaborator", "invalid_approval", false},
		{"expired receipt", func() { a.ExpiresAt = now }, "collaborator", "invalid_approval", false},
		{"no receipt", func() { a = ReviewApproval{} }, "collaborator", "invalid_approval", false},
		{"approver changed", func() { o.Approver = human(3) }, "collaborator", "unverified_approver", false},
		{"no grant", func() { o.Approver = human(4); a.ApproverID = 4 }, "collaborator", "unverified_approver", false},
		{"revoked permission", func() { o.Approver.Permission = "triage" }, "collaborator", "unverified_approver", false},
		{"permission mismatch", func() { o.Approver.PermissionID = 2 }, "collaborator", "unverified_approver", false},
		{"self approval", func() { o.Approver = human(2); a.ApproverID = 2; p.Approvers[2] = later }, "collaborator", "unverified_approver", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p = ReviewPolicy{Scope: scope, OwnerID: 1, AuthenticatedID: 1, AuthExpiresAt: later, TrustedAuthors: map[int64]time.Time{2: later}, Approvers: map[int64]time.Time{3: later}}
			o = ReviewOrigin{Target: target, RepoOwnerID: 5, HeadOwnerID: 5, Author: human(2), Approver: human(1), ObservedAt: now.Add(-time.Second)}
			a = ReviewApproval{Scope: scope, Target: target, OwnerID: 1, HeadOwnerID: 5, AuthorID: 2, ApproverID: 1, ExpiresAt: later}
			tc.change()
			want := ReviewDecision{Head: o.Target.Head, ObservedAt: o.ObservedAt, Origin: tc.origin, Reason: tc.reason, AllowSnapshot: tc.allow}
			if got := p.DecideReview(now, o, a); got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}
