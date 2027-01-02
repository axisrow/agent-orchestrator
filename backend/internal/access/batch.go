// Package access contains inactive, narrow daemon-side authorization predicates.
// It does not authenticate a process, issue credentials, or expose an endpoint.
package access

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// BatchAction is an exact capability, not a hierarchy or wildcard.
type BatchAction string

const (
	// BatchSubmit permits submission, not status reads or any other action.
	BatchSubmit BatchAction = "batch.submit"
	// BatchStatus permits a project-scoped status read, not submission.
	BatchStatus BatchAction = "batch.status"
)

// Subject identifies an internal authenticated session incarnation. The
// incarnation is an opaque, non-reused daemon identity; a session ID alone or
// a provider conversation ID is not a proof of the current incarnation.
type Subject struct {
	PrincipalID string
	SessionID   string
	Incarnation string
}

// SessionAuthority contains current daemon-owned session facts, not values
// asserted by the client. An unavailable or ambiguous lookup is not authority.
type SessionAuthority struct {
	Subject    Subject
	ProjectID  string
	Kind       string
	Active     bool
	ReviewOnly bool
	TaskRole   string // Existing persisted task role; blank or implementation only.
}

// BatchGrant is the current explicit owner-approved grant for one action on
// one project. Its validity is finite. No empty project means "all".
type BatchGrant struct {
	ID        string
	Subject   Subject
	ProjectID string
	Action    BatchAction
	ValidFrom time.Time
	ExpiresAt time.Time
	Revoked   bool
}

// BatchAuthority is a trusted snapshot of the independently authenticated
// caller, current session, and current grant. The caller must not choose these
// facts using request fields, environment variables, or URL session IDs.
type BatchAuthority struct {
	Caller  Subject
	Session SessionAuthority
	Grant   BatchGrant
}

// ResolveBatchAuthority is a future trusted daemon adapter, not an MCP/API
// input or authentication mechanism. It must read authoritative, current
// facts, returning false for missing/ambiguous/unavailable state or an
// unauthenticated caller. The action may select a current narrow grant, never
// the identity. No production resolver is registered by this package.
type ResolveBatchAuthority func(context.Context, BatchAction) (BatchAuthority, bool)

// BatchDecision contains only a static reason, never another project's data,
// identity, or credential. The zero value denies.
type BatchDecision string

const (
	// BatchAllowed is the sole successful decision.
	BatchAllowed BatchDecision = "allowed"
	// BatchUnknownAction refuses an action outside the narrow catalog.
	BatchUnknownAction BatchDecision = "unknown_action"
	// BatchUnknownScope refuses missing or invalid explicit project scope.
	BatchUnknownScope BatchDecision = "unknown_scope"
	// BatchNoAuthority refuses unavailable or unauthenticated caller facts.
	BatchNoAuthority BatchDecision = "no_authority"
	// BatchStaleSession refuses an inactive or replaced session.
	BatchStaleSession BatchDecision = "stale_session"
	// BatchWrongRole refuses a role outside the internal orchestrator scope.
	BatchWrongRole BatchDecision = "wrong_role"
	// BatchWrongProject refuses a different current session project.
	BatchWrongProject BatchDecision = "wrong_project"
	// BatchNoGrant refuses a missing or mismatched exact grant.
	BatchNoGrant BatchDecision = "no_grant"
	// BatchInactiveGrant refuses a revoked or out-of-period grant.
	BatchInactiveGrant BatchDecision = "inactive_grant"
)

// Allowed is true only for the explicit success decision.
func (d BatchDecision) Allowed() bool { return d == BatchAllowed }

// CheckBatch evaluates one offline authorization decision. A future daemon
// action must revalidate current identity and grant at its atomic mutation or
// disclosure boundary; this function is not a durable authorization receipt.
// In particular, its result must never authorize a later retry after revocation.
func CheckBatch(ctx context.Context, resolve ResolveBatchAuthority, action BatchAction, projectID string, now time.Time) BatchDecision {
	if action != BatchSubmit && action != BatchStatus {
		return BatchUnknownAction
	}
	if !exactID(projectID) {
		return BatchUnknownScope
	}
	if ctx == nil || resolve == nil || now.IsZero() || ctx.Err() != nil {
		return BatchNoAuthority
	}
	a, ok := resolve(ctx, action)
	if !ok || ctx.Err() != nil || !validSubject(a.Caller) {
		return BatchNoAuthority
	}
	if !a.Session.Active || a.Session.Subject != a.Caller {
		return BatchStaleSession
	}
	// Match the existing daemon's KindOrchestrator spelling. No implied
	// permissions from worker, reviewer, QA, user, or unknown roles.
	if a.Session.Kind != "orchestrator" || a.Session.ReviewOnly ||
		(a.Session.TaskRole != "" && a.Session.TaskRole != "implementation") {
		return BatchWrongRole
	}
	if a.Session.ProjectID != projectID {
		return BatchWrongProject
	}
	g := a.Grant
	if !exactID(g.ID) || g.Subject != a.Caller || g.ProjectID != projectID || g.Action != action {
		return BatchNoGrant
	}
	if g.Revoked || g.ValidFrom.IsZero() || g.ExpiresAt.IsZero() ||
		now.Before(g.ValidFrom) || !now.Before(g.ExpiresAt) {
		return BatchInactiveGrant
	}
	return BatchAllowed
}

func validSubject(s Subject) bool {
	return exactID(s.PrincipalID) && exactID(s.SessionID) && exactID(s.Incarnation)
}

func exactID(s string) bool {
	return s != "" && utf8.ValidString(s) && len(s) <= 256 && !strings.ContainsRune(s, '*') &&
		!strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}
