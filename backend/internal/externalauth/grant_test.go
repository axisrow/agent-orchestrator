package externalauth

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeVerifier func(context.Context, Request, string) (VerifiedAction, error)

func (f fakeVerifier) VerifyAction(ctx context.Context, r Request, digest string) (VerifiedAction, error) {
	return f(ctx, r, digest)
}

type fakeReader func(context.Context, Request) (Snapshot, error)

func (f fakeReader) ReadCurrent(ctx context.Context, r Request) (Snapshot, error) {
	return f(ctx, r)
}

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }
func fingerprint(c byte) string {
	return "SHA256:" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat(string(c), 32)))
}

func fixture() (Request, Snapshot, time.Time) {
	now := time.Date(2027, 1, 2, 7, 0, 0, 0, time.UTC)
	scope := Scope{OwnerID: "owner", HostID: "host", ProjectID: "project",
		TargetKind: TargetLocalGit, RepositoryID: "repository", ChangeID: "change",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), CandidateTree: strings.Repeat("c", 40),
		WorkflowRevision: digest("d"), RunID: "run", Generation: "generation"}
	assignment := Assignment{Scope: scope, PrincipalID: "acceptance", ImplementerID: "worker", Role: "visual-reviewer", Kind: "visual"}
	key := fingerprint('a')
	req := Request{GrantID: "grant", GrantRevision: 7, KeyFingerprint: key, Audience: "ao:acceptance",
		SessionBinding: digest("e"), Nonce: strings.Repeat("N", 32), PrincipalKind: PrincipalExternal,
		Assignment: assignment, Action: SubmitReceipt, Outcome: OutcomePass, EvidenceID: "evidence-1", EvidenceDigest: digest("f")}
	s := Snapshot{
		Principal: Principal{ID: assignment.PrincipalID, OwnerID: scope.OwnerID, Kind: req.PrincipalKind,
			KeyFingerprint: key, Active: true, Roles: []string{assignment.Role}},
		Implementer: Principal{ID: assignment.ImplementerID, OwnerID: scope.OwnerID, Kind: PrincipalInternal, KeyFingerprint: fingerprint('b')},
		Target:      TargetRegistration{Kind: scope.TargetKind, Provider: scope.Provider, Active: true},
		Role:        Role{ID: assignment.Role, Kind: assignment.Kind, Active: true, Actions: []Action{FetchAssignedEvidence, SubmitReceipt}},
		Assignment: assignment,
		Grant: Grant{ID: req.GrantID, Revision: req.GrantRevision, KeyFingerprint: key, Assignment: assignment,
			Actions: []Action{FetchAssignedEvidence, SubmitReceipt}, NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)},
		Challenge: Challenge{GrantID: req.GrantID, GrantRevision: req.GrantRevision, KeyFingerprint: key,
			Assignment: assignment, Audience: req.Audience, SessionBinding: req.SessionBinding, Nonce: req.Nonce,
			Action: req.Action, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute)},
		Audience: req.Audience,
	}
	return req, s, now
}

func proofFor(r Request, now time.Time) VerifiedAction {
	return VerifiedAction{PrincipalID: r.Assignment.PrincipalID, PrincipalKind: r.PrincipalKind,
		KeyFingerprint: r.KeyFingerprint, Audience: r.Audience, SessionBinding: r.SessionBinding,
		Nonce: r.Nonce, RequestDigest: CanonicalRequestDigest(r), VerifiedAt: now}
}

func verifierFor(proof VerifiedAction) ProofVerifier {
	return fakeVerifier(func(context.Context, Request, string) (VerifiedAction, error) { return proof, nil })
}

func readerFor(s Snapshot) SnapshotReader {
	return fakeReader(func(context.Context, Request) (Snapshot, error) { return s, nil })
}

func evaluate(r Request, s Snapshot, now time.Time) Decision {
	return Validate(context.Background(), r, now, verifierFor(proofFor(r, now)), readerFor(s))
}

func requireBlocked(t *testing.T, d Decision) {
	t.Helper()
	if d.State != Blocked || d.Receipt != nil || d.Reason == "" {
		t.Fatalf("unsafe result: %+v", d)
	}
}

func TestRegisteredInternalExternalRoles(t *testing.T) {
	for _, role := range []string{"qa", "review", "cybersecurity", "visual", "custom-performance"} {
		for _, kind := range []PrincipalKind{PrincipalInternal, PrincipalExternal} {
			for _, target := range []TargetKind{TargetLocalGit, TargetProviderPR} {
				t.Run(role+"/"+string(kind)+"/"+string(target), func(t *testing.T) {
					req, s, now := fixture()
					req.PrincipalKind, s.Principal.Kind = kind, kind
					req.Assignment.Role, req.Assignment.Kind = role, role
					req.Assignment.Scope.TargetKind = target
					if target == TargetProviderPR {
						req.Assignment.Scope.Provider = "github"
					}
					s.Target.Kind, s.Target.Provider = target, req.Assignment.Scope.Provider
					s.Principal.Roles = []string{role}
					s.Role.ID, s.Role.Kind = role, role
					s.Assignment, s.Grant.Assignment, s.Challenge.Assignment = req.Assignment, req.Assignment, req.Assignment
					for _, outcome := range []Outcome{OutcomePass, OutcomeFail, OutcomeBlocked} {
						req.Outcome = outcome
						d := evaluate(req, s, now)
						if d.State != Proposed || d.Receipt == nil || d.Receipt.Request != req ||
							d.Receipt.RequestDigest != CanonicalRequestDigest(req) || !d.Receipt.AcceptedAt.Equal(now) {
							t.Fatalf("missing typed evidence proposal: %+v", d)
						}
					}
					if s.NonceReceipt != nil || s.RunReceipt != nil {
						t.Fatal("pure evaluator mutated receipts")
					}
				})
			}
		}
	}
}

func TestRegisteredFetchDoesNotSubmit(t *testing.T) {
	req, s, now := fixture()
	req.Action, req.Outcome, req.EvidenceID, req.EvidenceDigest = FetchAssignedEvidence, "", "", ""
	s.Challenge.Action = req.Action
	s.Grant.Actions = []Action{FetchAssignedEvidence}
	if d := evaluate(req, s, now); d.State != Proposed || d.Receipt.Request.Action != FetchAssignedEvidence {
		t.Fatalf("fetch scope not recognized: %+v", d)
	}
	req.Action, req.Outcome, req.EvidenceID, req.EvidenceDigest = SubmitReceipt, OutcomePass, "evidence", digest("a")
	requireBlocked(t, evaluate(req, s, now))
}

func TestWrongRequestBindingAndDigest(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Request)
	}{
		{"owner", func(r *Request) { r.Assignment.Scope.OwnerID = "other" }},
		{"host", func(r *Request) { r.Assignment.Scope.HostID = "other" }},
		{"project", func(r *Request) { r.Assignment.Scope.ProjectID = "other" }},
		{"repository", func(r *Request) { r.Assignment.Scope.RepositoryID = "other" }},
		{"change", func(r *Request) { r.Assignment.Scope.ChangeID = "other" }},
		{"head", func(r *Request) { r.Assignment.Scope.HeadSHA = strings.Repeat("0", 40) }},
		{"base", func(r *Request) { r.Assignment.Scope.BaseSHA = strings.Repeat("0", 40) }},
		{"tree", func(r *Request) { r.Assignment.Scope.CandidateTree = strings.Repeat("0", 40) }},
		{"workflow", func(r *Request) { r.Assignment.Scope.WorkflowRevision = digest("0") }},
		{"run", func(r *Request) { r.Assignment.Scope.RunID = "other" }},
		{"generation", func(r *Request) { r.Assignment.Scope.Generation = "other" }},
		{"role", func(r *Request) { r.Assignment.Role = "other" }},
		{"kind", func(r *Request) { r.Assignment.Kind = "other" }},
		{"implementer", func(r *Request) { r.Assignment.ImplementerID = "other" }},
		{"principal", func(r *Request) { r.Assignment.PrincipalID = "other" }},
		{"principal kind", func(r *Request) { r.PrincipalKind = PrincipalInternal }},
		{"grant", func(r *Request) { r.GrantID = "other" }},
		{"grant revision", func(r *Request) { r.GrantRevision++ }},
		{"key", func(r *Request) { r.KeyFingerprint = fingerprint('c') }},
		{"audience", func(r *Request) { r.Audience = "other" }},
		{"session", func(r *Request) { r.SessionBinding = digest("0") }},
		{"nonce", func(r *Request) { r.Nonce = strings.Repeat("X", 32) }},
		{"local fake provider", func(r *Request) { r.Assignment.Scope.Provider = "github" }},
		{"unknown target", func(r *Request) { r.Assignment.Scope.TargetKind = "unknown" }},
		{"arbitrary action", func(r *Request) { r.Action = "merge" }},
		{"invalid outcome", func(r *Request) { r.Outcome = "APPROVED" }},
		{"missing evidence", func(r *Request) { r.EvidenceID = "" }},
		{"invalid digest", func(r *Request) { r.EvidenceDigest = "raw scanner output" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, s, now := fixture()
			old := CanonicalRequestDigest(req)
			tc.edit(&req)
			if CanonicalRequestDigest(req) == old {
				t.Fatal("digest did not bind changed field")
			}
			requireBlocked(t, evaluate(req, s, now))
		})
	}
	// A changed outcome or evidence is structurally valid but not signed by
	// the original proof. The digest check rejects the alteration.
	for _, edit := range []func(*Request){
		func(r *Request) { r.Outcome = OutcomeFail },
		func(r *Request) { r.EvidenceID = "other" },
		func(r *Request) { r.EvidenceDigest = digest("0") },
	} {
		req, s, now := fixture()
		proof := proofFor(req, now)
		edit(&req)
		requireBlocked(t, Validate(context.Background(), req, now, verifierFor(proof), readerFor(s)))
	}
}

func TestProofAndCurrentAuthorityFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*VerifiedAction, time.Time)
	}{
		{"wrong principal", func(p *VerifiedAction, _ time.Time) { p.PrincipalID = "other" }},
		{"wrong kind", func(p *VerifiedAction, _ time.Time) { p.PrincipalKind = PrincipalInternal }},
		{"wrong key", func(p *VerifiedAction, _ time.Time) { p.KeyFingerprint = fingerprint('z') }},
		{"wrong nonce", func(p *VerifiedAction, _ time.Time) { p.Nonce = strings.Repeat("X", 32) }},
		{"wrong audience", func(p *VerifiedAction, _ time.Time) { p.Audience = "other" }},
		{"wrong session", func(p *VerifiedAction, _ time.Time) { p.SessionBinding = digest("0") }},
		{"wrong digest", func(p *VerifiedAction, _ time.Time) { p.RequestDigest = digest("0") }},
		{"future proof", func(p *VerifiedAction, now time.Time) { p.VerifiedAt = now.Add(time.Second) }},
		{"stale proof", func(p *VerifiedAction, now time.Time) { p.VerifiedAt = now.Add(-2 * time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, s, now := fixture()
			proof := proofFor(req, now)
			tc.edit(&proof, now)
			requireBlocked(t, Validate(context.Background(), req, now, verifierFor(proof), readerFor(s)))
		})
	}
	req, s, now := fixture()
	badProof := fakeVerifier(func(context.Context, Request, string) (VerifiedAction, error) { return VerifiedAction{}, errors.New("private") })
	badStore := fakeReader(func(context.Context, Request) (Snapshot, error) { return Snapshot{}, errors.New("private") })
	requireBlocked(t, Validate(context.Background(), req, now, nil, readerFor(s)))
	requireBlocked(t, Validate(context.Background(), req, now, verifierFor(proofFor(req, now)), nil))
	requireBlocked(t, Validate(context.Background(), req, now, badProof, readerFor(s)))
	requireBlocked(t, Validate(context.Background(), req, now, verifierFor(proofFor(req, now)), badStore))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	requireBlocked(t, Validate(canceled, req, now, verifierFor(proofFor(req, now)), readerFor(s)))
}

func TestMalformedRegistryAndRevocation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Snapshot, time.Time)
	}{
		{"unknown principal", func(s *Snapshot, _ time.Time) { s.Principal = Principal{} }},
		{"inactive principal", func(s *Snapshot, _ time.Time) { s.Principal.Active = false }},
		{"owner credential", func(s *Snapshot, _ time.Time) { s.Principal.ID = s.Assignment.Scope.OwnerID }},
		{"wrong owner", func(s *Snapshot, _ time.Time) { s.Principal.OwnerID = "other" }},
		{"rotated key", func(s *Snapshot, _ time.Time) { s.Principal.KeyFingerprint = fingerprint('z') }},
		{"unknown role", func(s *Snapshot, _ time.Time) { s.Role = Role{} }},
		{"disabled role", func(s *Snapshot, _ time.Time) { s.Role.Active = false }},
		{"wrong kind", func(s *Snapshot, _ time.Time) { s.Role.Kind = "different" }},
		{"unassigned role", func(s *Snapshot, _ time.Time) { s.Principal.Roles = []string{"other"} }},
		{"duplicate role", func(s *Snapshot, _ time.Time) { s.Principal.Roles = append(s.Principal.Roles, s.Principal.Roles[0]) }},
		{"duplicate action", func(s *Snapshot, _ time.Time) { s.Grant.Actions = []Action{SubmitReceipt, SubmitReceipt} }},
		{"role action", func(s *Snapshot, _ time.Time) { s.Role.Actions = []Action{FetchAssignedEvidence} }},
		{"grant revoked", func(s *Snapshot, _ time.Time) { s.Grant.Revoked = true }},
		{"grant rotated", func(s *Snapshot, _ time.Time) { s.Grant.Revision++ }},
		{"grant expired", func(s *Snapshot, now time.Time) { s.Grant.ExpiresAt = now }},
		{"grant future", func(s *Snapshot, now time.Time) { s.Grant.NotBefore = now.Add(time.Second) }},
		{"grant wrong assignment", func(s *Snapshot, _ time.Time) { s.Grant.Assignment.Scope.Generation = "other" }},
		{"unknown provider registry", func(s *Snapshot, _ time.Time) { s.Target.Active = false }},
		{"wrong provider registry", func(s *Snapshot, _ time.Time) { s.Target.Provider = "other" }},
		{"assignment changed", func(s *Snapshot, _ time.Time) { s.Assignment.Scope.BaseSHA = strings.Repeat("0", 40) }},
		{"unknown implementation actor", func(s *Snapshot, _ time.Time) { s.Implementer = Principal{} }},
		{"same key alias", func(s *Snapshot, _ time.Time) { s.Implementer.KeyFingerprint = s.Principal.KeyFingerprint }},
		{"challenge wrong nonce", func(s *Snapshot, _ time.Time) { s.Challenge.Nonce = strings.Repeat("X", 32) }},
		{"challenge wrong audience", func(s *Snapshot, _ time.Time) { s.Challenge.Audience = "other" }},
		{"challenge wrong session", func(s *Snapshot, _ time.Time) { s.Challenge.SessionBinding = digest("0") }},
		{"challenge wrong action", func(s *Snapshot, _ time.Time) { s.Challenge.Action = FetchAssignedEvidence }},
		{"challenge wrong generation", func(s *Snapshot, _ time.Time) { s.Challenge.Assignment.Scope.Generation = "other" }},
		{"challenge expired", func(s *Snapshot, now time.Time) { s.Challenge.ExpiresAt = now }},
		{"challenge excessively long", func(s *Snapshot, now time.Time) { s.Challenge.ExpiresAt = now.Add(10 * time.Minute) }},
		{"challenge issued future", func(s *Snapshot, now time.Time) { s.Challenge.IssuedAt = now.Add(time.Second) }},
		{"challenge after grant expiry", func(s *Snapshot, now time.Time) { s.Grant.ExpiresAt = now.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, s, now := fixture()
			tc.edit(&s, now)
			requireBlocked(t, evaluate(req, s, now))
		})
	}
	req, s, now := fixture()
	// Even a fully consistent assigned role may not approve its own change.
	req.Assignment.ImplementerID = req.Assignment.PrincipalID
	s.Assignment, s.Grant.Assignment, s.Challenge.Assignment = req.Assignment, req.Assignment, req.Assignment
	s.Implementer = s.Principal
	requireBlocked(t, evaluate(req, s, now))
}

func TestNonceAndResultReplay(t *testing.T) {
	req, s, now := fixture()
	first := evaluate(req, s, now)
	if first.State != Proposed || first.Receipt == nil {
		t.Fatal("fixture not admitted")
	}
	s.NonceReceipt, s.RunReceipt = first.Receipt, first.Receipt
	next := evaluate(req, s, now)
	if next.State != AlreadyRecorded || next.Receipt == nil || *next.Receipt != *first.Receipt {
		t.Fatalf("identical retry not idempotent: %+v", next)
	}
	changed := req
	changed.Outcome = OutcomeFail
	requireBlocked(t, evaluate(changed, s, now))
	s.RunReceipt = nil
	requireBlocked(t, evaluate(req, s, now))
	s.RunReceipt = first.Receipt
	s.NonceReceipt = nil
	// A lost response after a new authenticated session/challenge can
	// recover the existing exact final result, but never propose another.
	req.Nonce, req.SessionBinding = strings.Repeat("X", 32), digest("0")
	s.Challenge.Nonce, s.Challenge.SessionBinding = req.Nonce, req.SessionBinding
	next = evaluate(req, s, now)
	if next.State != AlreadyRecorded || next.Receipt == nil || *next.Receipt != *first.Receipt {
		t.Fatalf("existing run receipt not recovered: %+v", next)
	}
	changed = req
	changed.EvidenceDigest = digest("1")
	requireBlocked(t, evaluate(changed, s, now))
	s.Grant.Revoked = true
	requireBlocked(t, evaluate(req, s, now))
}
