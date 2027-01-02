package reviewbot

import "time"

// HasWritePermission binds a GitHub collaborator response to the requested account.
// A repository role alone is insufficient to trust a PR or approve a revision.
func HasWritePermission(actorID, returnedID int64, permission string) bool {
	return actorID > 0 && actorID == returnedID && (permission == "write" || permission == "admin")
}

// ReviewActor records current GitHub evidence for a human account. PermissionID
// is the user ID returned by the repository collaborator permission lookup.
type ReviewActor struct {
	ID, PermissionID, RepositoryID int64
	Type, Permission               string
}

func (a ReviewActor) verified(repoID int64) bool {
	return a.RepositoryID == repoID && a.Type == "User" && HasWritePermission(a.ID, a.PermissionID, a.Permission)
}

// ReviewPolicy is an operator-supplied snapshot for one installation. The
// configured owner must still be the authenticated account. Grants expire
// independently and must be omitted on revocation.
type ReviewPolicy struct {
	Scope                     Scope
	OwnerID, AuthenticatedID  int64
	AuthExpiresAt             time.Time
	TrustedAuthors, Approvers map[int64]time.Time
}

// ReviewApproval is a verified operator receipt, never taken from PR text or
// inferred from a review command. It authorizes only read-only review.
type ReviewApproval struct {
	Scope                                      Scope
	Target                                     Target
	OwnerID, HeadOwnerID, AuthorID, ApproverID int64
	ExpiresAt                                  time.Time
}

// ReviewOrigin contains freshly resolved facts for the current decision.
// The repository owner may be an organization distinct from the AO owner.
type ReviewOrigin struct {
	Target                   Target
	RepoOwnerID, HeadOwnerID int64
	Author, Approver         ReviewActor
	ObservedAt               time.Time
}

// ReviewDecision only expands metadata/diff triage to a read-only snapshot.
// Neither outcome authorizes execution, feedback injection, writes or merge.
type ReviewDecision struct {
	Head           string
	ObservedAt     time.Time
	Origin, Reason string
	AllowSnapshot  bool
}

// DecideReview rechecks origin and independent approval for this exact target.
// Callers must refresh policy and provider facts before every decision.
func (p ReviewPolicy) DecideReview(now time.Time, o ReviewOrigin, a ReviewApproval) ReviewDecision {
	t := o.Target
	d := ReviewDecision{Head: t.Head, ObservedAt: o.ObservedAt, Origin: "unknown", Reason: "missing_provenance"}
	if !t.Valid(p.Scope) || o.ObservedAt.IsZero() || o.ObservedAt.After(now) || o.RepoOwnerID <= 0 || o.HeadOwnerID <= 0 || o.Author.ID <= 0 || o.Author.Type == "" {
		return d
	}
	switch {
	case t.HeadRepoID != t.RepoID || o.HeadOwnerID != o.RepoOwnerID:
		d.Origin, d.Reason = "external", "fork_or_owner_mismatch"
	case !t.Eligible():
		d.Reason = "ineligible"
	case !p.AuthExpiresAt.After(now) || p.OwnerID <= 0 || p.OwnerID != p.AuthenticatedID || p.OwnerID == p.Scope.ActorID:
		d.Reason = "unverified_owner"
	case !o.Author.verified(t.RepoID) || o.Author.ID == p.Scope.ActorID:
		d.Origin, d.Reason = "external", "unverified_author"
	case o.Author.ID == p.OwnerID:
		d.Origin = "owner"
	case p.TrustedAuthors[o.Author.ID].After(now):
		d.Origin = "collaborator"
	default:
		d.Origin, d.Reason = "external", "author_not_granted"
	}
	if d.Origin != "owner" && d.Origin != "collaborator" {
		return d
	}
	switch {
	case a.Scope != p.Scope || a.OwnerID != p.OwnerID || !a.Target.Same(t) || !a.Target.Eligible() ||
		a.HeadOwnerID != o.HeadOwnerID || a.AuthorID != o.Author.ID || !a.ExpiresAt.After(now):
		d.Reason = "invalid_approval"
	case !o.Approver.verified(t.RepoID) || a.ApproverID != o.Approver.ID || a.ApproverID == p.Scope.ActorID ||
		a.ApproverID == o.Author.ID || (a.ApproverID != p.OwnerID && !p.Approvers[a.ApproverID].After(now)):
		d.Reason = "unverified_approver"
	default:
		d.Reason, d.AllowSnapshot = "approved_read_only", true
	}
	return d
}
