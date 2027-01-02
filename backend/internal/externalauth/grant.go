// Package externalauth validates typed, current assignment evidence. It
// does not enroll agents, verify cryptography, consume nonces, or mutate state.
package externalauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"time"
)

type PrincipalKind string

const (
	PrincipalInternal PrincipalKind = "internal"
	PrincipalExternal PrincipalKind = "external"
)

type Action string

const (
	FetchAssignedEvidence Action = "fetch_assigned_evidence"
	SubmitReceipt         Action = "submit_receipt"
)

type TargetKind string

const (
	TargetProviderPR TargetKind = "provider_pr"
	TargetLocalGit   TargetKind = "local_git"
)

type Outcome string

const (
	OutcomePass    Outcome = "PASS"
	OutcomeFail    Outcome = "FAIL"
	OutcomeBlocked Outcome = "BLOCKED"
)

// Scope uses stable identifiers, never caller-selected paths. A local change
// has no provider identity; a provider PR must have an explicit provider.
type Scope struct {
	OwnerID, HostID, ProjectID          string
	TargetKind                          TargetKind
	Provider, RepositoryID, ChangeID    string
	HeadSHA, BaseSHA, CandidateTree     string
	WorkflowRevision, RunID, Generation string
}

// Assignment is the current owner-approved assignment. Role and CheckKind
// are registry identifiers, not permissions inferred from a workflow request.
type Assignment struct {
	Scope                                  Scope
	PrincipalID, ImplementerID, Role, Kind string
}

type Principal struct {
	ID, OwnerID, KeyFingerprint string
	Kind                        PrincipalKind
	Active                      bool
	Roles                       []string
}

type Role struct {
	ID, Kind string
	Active   bool
	Actions  []Action
}

// TargetRegistration is supplied by the existing trusted target resolver.
// A workflow declaration alone cannot register a provider or target kind.
type TargetRegistration struct {
	Kind     TargetKind
	Provider string
	Active   bool
}

type Grant struct {
	ID, KeyFingerprint string
	Revision            uint64
	Assignment          Assignment
	Actions             []Action
	NotBefore, ExpiresAt time.Time
	Revoked             bool
}

// Request is untrusted until both the proof and current trusted snapshot
// agree with every binding. EvidenceID is an opaque reference, not raw output.
type Request struct {
	GrantID, KeyFingerprint, Audience, SessionBinding, Nonce string
	GrantRevision                                           uint64
	PrincipalKind                                           PrincipalKind
	Assignment                                              Assignment
	Action                                                  Action
	Outcome                                                 Outcome
	EvidenceID, EvidenceDigest                               string
}

// Challenge is server-issued and bound to the exact grant, action and
// authenticated transport. A production issuer must use random single-use
// nonces; this package only validates the supplied current challenge.
type Challenge struct {
	GrantID, KeyFingerprint, Audience, SessionBinding, Nonce string
	GrantRevision                                           uint64
	Assignment                                              Assignment
	Action                                                  Action
	IssuedAt, ExpiresAt                                     time.Time
}

// VerifiedAction can only come from the trusted authentication adapter after
// proof-of-possession and exact action/session binding. A successful SSH
// handshake alone is not action evidence.
type VerifiedAction struct {
	PrincipalID, KeyFingerprint, Audience, SessionBinding, Nonce, RequestDigest string
	PrincipalKind                                                               PrincipalKind
	VerifiedAt                                                                  time.Time
}

type ProofVerifier interface {
	VerifyAction(ctx context.Context, request Request, requestDigest string) (VerifiedAction, error)
}

// Receipt is an immutable evidence proposal, not a permission or a merge
// approval. The production caller must commit it together with nonce and
// assignment CAS, before emitting any event.
type Receipt struct {
	Request       Request
	RequestDigest string
	AcceptedAt    time.Time
}

// Snapshot must be read from the trusted enrollment, role, grant, current
// assignment and challenge registry, never from a client report. NonceReceipt
// is the consumed nonce record; RunReceipt is the final receipt for this exact
// assignment. A production caller must revalidate/consume atomically.
type Snapshot struct {
	Principal    Principal
	Implementer  Principal
	Target       TargetRegistration
	Role         Role
	Grant        Grant
	Assignment   Assignment
	Challenge    Challenge
	NonceReceipt *Receipt
	RunReceipt   *Receipt
	Audience     string
}

type SnapshotReader interface {
	ReadCurrent(ctx context.Context, request Request) (Snapshot, error)
}

type DecisionState string

const (
	Blocked         DecisionState = "BLOCKED"
	Proposed        DecisionState = "proposed"
	AlreadyRecorded DecisionState = "already_recorded"
)

// Decision has no authority to perform an operation. Proposed requires
// transactional admission by the future durable caller. AlreadyRecorded
// returns historical evidence, never a new write or a new operation.
type Decision struct {
	State   DecisionState
	Reason  string
	Receipt *Receipt
}

const MaxChallengeLifetime = 5 * time.Minute

var (
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	noncePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	oidPattern   = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
	hashPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func validID(s string) bool { return idPattern.MatchString(s) }

func validFingerprint(s string) bool {
	const prefix = "SHA256:"
	if len(s) != len(prefix)+43 || s[:len(prefix)] != prefix {
		return false
	}
	raw, err := base64.RawStdEncoding.DecodeString(s[len(prefix):])
	return err == nil && len(raw) == sha256.Size && base64.RawStdEncoding.EncodeToString(raw) == s[len(prefix):]
}

func validScope(s Scope) bool {
	if !validID(s.OwnerID) || !validID(s.HostID) || !validID(s.ProjectID) ||
		!validID(s.RepositoryID) || !validID(s.ChangeID) || !validID(s.RunID) || !validID(s.Generation) ||
		!hashPattern.MatchString(s.WorkflowRevision) || !oidPattern.MatchString(s.HeadSHA) ||
		!oidPattern.MatchString(s.BaseSHA) || !oidPattern.MatchString(s.CandidateTree) ||
		len(s.HeadSHA) != len(s.BaseSHA) || len(s.HeadSHA) != len(s.CandidateTree) {
		return false
	}
	switch s.TargetKind {
	case TargetProviderPR:
		return validID(s.Provider)
	case TargetLocalGit:
		return s.Provider == ""
	default:
		return false
	}
}

func validAssignment(a Assignment) bool {
	return validScope(a.Scope) && validID(a.PrincipalID) && validID(a.ImplementerID) &&
		validID(a.Role) && validID(a.Kind)
}

func validAction(a Action) bool { return a == FetchAssignedEvidence || a == SubmitReceipt }

func validKind(k PrincipalKind) bool { return k == PrincipalInternal || k == PrincipalExternal }

func validOutcome(o Outcome) bool { return o == OutcomePass || o == OutcomeFail || o == OutcomeBlocked }

func validRequest(r Request) bool {
	if !validAssignment(r.Assignment) || !validAction(r.Action) || !validKind(r.PrincipalKind) ||
		!validID(r.GrantID) || r.GrantRevision == 0 || !validFingerprint(r.KeyFingerprint) ||
		!validID(r.Audience) || !hashPattern.MatchString(r.SessionBinding) || !noncePattern.MatchString(r.Nonce) {
		return false
	}
	if r.Action == FetchAssignedEvidence {
		return r.Outcome == "" && r.EvidenceID == "" && r.EvidenceDigest == ""
	}
	return validOutcome(r.Outcome) && validID(r.EvidenceID) && hashPattern.MatchString(r.EvidenceDigest)
}

// CanonicalRequestDigest hashes the exact versioned typed payload, including
// the outcome and opaque evidence digest. It is not a signature scheme.
// The future authentication adapter must verify the exact payload and bind
// this digest to the authenticated session/action.
func CanonicalRequestDigest(r Request) string {
	data, err := json.Marshal(struct {
		Version string
		Request Request
	}{"ao-externalauth-action-v1", r})
	if err != nil {
		return "" // fixed scalar struct: defensive fail closed
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func allowsAction(actions []Action, want Action) bool {
	if len(actions) == 0 || len(actions) > 2 {
		return false
	}
	seen := make(map[Action]bool, len(actions))
	for _, a := range actions {
		if !validAction(a) || seen[a] {
			return false
		}
		seen[a] = true
	}
	return seen[want]
}

func allowsRole(roles []string, want string) bool {
	if len(roles) == 0 || len(roles) > 128 {
		return false
	}
	seen := make(map[string]bool, len(roles))
	for _, r := range roles {
		if !validID(r) || seen[r] {
			return false
		}
		seen[r] = true
	}
	return seen[want]
}

func block(reason string) Decision { return Decision{State: Blocked, Reason: reason} }

func sameGrantBinding(a, b Request) bool {
	return a.GrantID == b.GrantID && a.GrantRevision == b.GrantRevision &&
		a.KeyFingerprint == b.KeyFingerprint && a.PrincipalKind == b.PrincipalKind &&
		a.Assignment == b.Assignment && a.Audience == b.Audience && a.Action == b.Action
}

func validPrior(receipt Receipt, now time.Time) bool {
	return validRequest(receipt.Request) && receipt.RequestDigest == CanonicalRequestDigest(receipt.Request) &&
		!receipt.AcceptedAt.IsZero() && !receipt.AcceptedAt.After(now)
}

// Validate evaluates a verified, current assignment against a trusted proof
// and snapshot. It never writes, issues credentials, grants access, starts
// a scanner, or consumes a nonce. The future durable transaction must bind
// the current grant and result slot, reject concurrent replay, and emit the
// event only after commit. No positive result is a GitHub approval.
func Validate(ctx context.Context, req Request, now time.Time, verifier ProofVerifier, reader SnapshotReader) Decision {
	if now.IsZero() || !validRequest(req) || verifier == nil || reader == nil || ctx.Err() != nil {
		return block("request_or_authority_unverified")
	}
	digest := CanonicalRequestDigest(req)
	proof, err := verifier.VerifyAction(ctx, req, digest)
	if err != nil || ctx.Err() != nil || digest == "" || proof.RequestDigest != digest ||
		proof.PrincipalID != req.Assignment.PrincipalID || proof.PrincipalKind != req.PrincipalKind ||
		proof.KeyFingerprint != req.KeyFingerprint || proof.Audience != req.Audience ||
		proof.SessionBinding != req.SessionBinding || proof.Nonce != req.Nonce ||
		proof.VerifiedAt.IsZero() || proof.VerifiedAt.After(now) {
		return block("proof_unverified")
	}
	s, err := reader.ReadCurrent(ctx, req)
	if err != nil || ctx.Err() != nil || s.Audience != req.Audience || s.Assignment != req.Assignment ||
		!s.Target.Active || s.Target.Kind != req.Assignment.Scope.TargetKind || s.Target.Provider != req.Assignment.Scope.Provider {
		return block("assignment_unverified")
	}
	p, role, grant, challenge := s.Principal, s.Role, s.Grant, s.Challenge
	if !p.Active || p.ID != req.Assignment.PrincipalID || p.OwnerID != req.Assignment.Scope.OwnerID ||
		p.Kind != req.PrincipalKind || p.KeyFingerprint != req.KeyFingerprint ||
		!allowsRole(p.Roles, req.Assignment.Role) || !role.Active || role.ID != req.Assignment.Role ||
		role.Kind != req.Assignment.Kind || !allowsAction(role.Actions, req.Action) {
		return block("principal_or_role_unverified")
	}
	if grant.Revoked || grant.ID != req.GrantID || grant.Revision != req.GrantRevision ||
		grant.KeyFingerprint != req.KeyFingerprint || grant.Assignment != req.Assignment ||
		!allowsAction(grant.Actions, req.Action) || grant.NotBefore.IsZero() ||
		grant.ExpiresAt.IsZero() || now.Before(grant.NotBefore) || !now.Before(grant.ExpiresAt) {
		return block("grant_unverified")
	}
	// The same implementation principal may never submit acceptance for its
	// own work, regardless of what the configurable role is named.
	if req.Action == SubmitReceipt {
		// The implementation identity may have finished, but its enrolled
		// identity must be known. Distinct labels sharing a key are not
		// independent principals either.
		implementer := s.Implementer
		if implementer.ID != req.Assignment.ImplementerID || implementer.OwnerID != req.Assignment.Scope.OwnerID ||
			!validKind(implementer.Kind) || !validFingerprint(implementer.KeyFingerprint) {
			return block("implementer_unverified")
		}
		if p.ID == implementer.ID || p.KeyFingerprint == implementer.KeyFingerprint {
			return block("self_acceptance_denied")
		}
	}
	if challenge.Nonce != req.Nonce || challenge.GrantID != req.GrantID ||
		challenge.GrantRevision != req.GrantRevision || challenge.KeyFingerprint != req.KeyFingerprint ||
		challenge.Assignment != req.Assignment || challenge.Audience != req.Audience ||
		challenge.SessionBinding != req.SessionBinding || challenge.Action != req.Action ||
		challenge.IssuedAt.IsZero() || challenge.ExpiresAt.IsZero() ||
		challenge.IssuedAt.Before(grant.NotBefore) || challenge.ExpiresAt.After(grant.ExpiresAt) ||
		challenge.ExpiresAt.Sub(challenge.IssuedAt) > MaxChallengeLifetime ||
		proof.VerifiedAt.Before(challenge.IssuedAt) || !now.Before(challenge.ExpiresAt) {
		return block("challenge_unverified")
	}
	if s.NonceReceipt != nil {
		prior := *s.NonceReceipt
		if !validPrior(prior, now) || prior.Request != req || prior.RequestDigest != digest ||
			prior.AcceptedAt.Before(challenge.IssuedAt) || !prior.AcceptedAt.Before(challenge.ExpiresAt) {
			return block("nonce_replay_conflict")
		}
		// If a final result exists, the consumed nonce must identify that
		// same receipt (not a contradictory final slot).
		if req.Action == SubmitReceipt && (s.RunReceipt == nil || *s.RunReceipt != prior) {
			return block("receipt_slot_conflict")
		}
		return Decision{State: AlreadyRecorded, Reason: "identical_nonce_receipt", Receipt: &prior}
	}
	if req.Action == SubmitReceipt && s.RunReceipt != nil {
		prior := *s.RunReceipt
		// A fresh authenticated challenge after a lost response may refer
		// to the same final evidence. No second result is proposed.
		if !validPrior(prior, now) || !sameGrantBinding(prior.Request, req) ||
			prior.Request.Outcome != req.Outcome || prior.Request.EvidenceID != req.EvidenceID ||
			prior.Request.EvidenceDigest != req.EvidenceDigest {
			return block("receipt_slot_conflict")
		}
		return Decision{State: AlreadyRecorded, Reason: "identical_run_receipt", Receipt: &prior}
	}
	return Decision{State: Proposed, Reason: "current_assignment_verified", Receipt: &Receipt{
		Request: req, RequestDigest: digest, AcceptedAt: now,
	}}
}
