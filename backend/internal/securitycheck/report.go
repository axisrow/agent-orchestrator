// Package securitycheck validates trusted, read-only security scanner evidence.
// It does not execute scanners, decide authority, or enqueue/merge a PR.
package securitycheck

import (
	"context"
	"regexp"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const Kind domain.WorkflowCheckKind = "cybersecurity"

// Scope binds evidence to the exact effective workflow and candidate, not a branch.
type Scope struct {
	Subject                                     domain.WorkflowCheckSubject
	CandidateTree, PolicyRevision, ConfigDigest string
}

// Severity is normalized by an authoritative scanner adapter, not inferred here.
type Severity string

const (
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

// Profile declares required scanner identity, exact configuration and coverage.
// Coverage entries are opaque, canonical identifiers of the required scan units.
type Profile struct {
	ID, ToolVersion, ToolDigest, ConfigDigest string
	Coverage                                  []string
	MaxAge                                    time.Duration
	// A positive MaxDatabaseAge requires a versioned, fresh advisory database.
	MaxDatabaseAge time.Duration
}

// Waiver is owner-approved policy input; it applies only to one exact finding.
// The fingerprint must bind rule, resolved artifact/location and observed version.
type Waiver struct {
	ProfileID, Fingerprint, ApprovalID string
	ExpiresAt                          time.Time
}

// Policy comes from the trusted effective-workflow resolver, never from a report.
// This package validates shape; the caller must establish policy authority.
type Policy struct {
	Scope    Scope
	Profiles []Profile
	BlockAt  Severity
	Waivers  []Waiver
}

// Finding contains normalized, confirmed evidence only. Raw scanner output and
// secret values are deliberately absent. Unknown severity or evidence blocks.
type Finding struct {
	Fingerprint, RuleID, EvidenceID string
	Severity                        Severity
	Confirmed                       bool
}

// Report is returned by the trusted verifier only after authenticating the
// exact report, scanner execution, coverage and normalized finding provenance.
// Complete must include all scanner output, irrespective of process exit code.
type Report struct {
	ID, ProfileID                         string
	Scope                                 Scope
	ToolVersion, ToolDigest, ConfigDigest string
	Coverage                              []string
	StartedAt, FinishedAt                 time.Time
	DatabaseDigest                        string
	DatabaseAt                            time.Time
	Complete                              bool
	Findings                              []Finding
}

// ReportVerifier is an internal authority dependency. It must verify the
// immutable receipt identified by id, not merely deserialize caller claims.
// There is no default verifier or report upload/permission endpoint here.
type ReportVerifier interface {
	VerifySecurityReport(context.Context, string) (Report, error)
}

var (
	objectID = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
	digestID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	opaqueID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
)

func severityRank(s Severity) int {
	switch s {
	case SeverityLow:
		return 1
	case SeverityMedium:
		return 2
	case SeverityHigh:
		return 3
	case SeverityCritical:
		return 4
	default:
		return 0
	}
}

func validScope(s Scope) bool {
	sub := s.Subject
	return opaqueID.MatchString(sub.Provider) && opaqueID.MatchString(sub.Host) &&
		opaqueID.MatchString(sub.Repository) && opaqueID.MatchString(sub.ProviderPRID) &&
		opaqueID.MatchString(sub.PRURL) && sub.Number > 0 &&
		objectID.MatchString(sub.HeadSHA) && objectID.MatchString(sub.BaseSHA) &&
		objectID.MatchString(s.CandidateTree) && opaqueID.MatchString(s.PolicyRevision) &&
		digestID.MatchString(s.ConfigDigest)
}

func uniqueIDs(values []string) bool {
	if len(values) == 0 || len(values) > 1024 {
		return false
	}
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if !opaqueID.MatchString(v) || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func sameCoverage(required, actual []string) bool {
	if len(required) != len(actual) || !uniqueIDs(actual) {
		return false
	}
	set := make(map[string]bool, len(required))
	for _, v := range required {
		set[v] = true
	}
	for _, v := range actual {
		if !set[v] {
			return false
		}
	}
	return true
}

type findingKey struct {
	profile, fingerprint string
}

func validatePolicy(p Policy) (map[string]Profile, map[findingKey]Waiver, bool) {
	if !validScope(p.Scope) || severityRank(p.BlockAt) == 0 || len(p.Profiles) == 0 || len(p.Profiles) > 32 || len(p.Waivers) > 1024 {
		return nil, nil, false
	}
	profiles := make(map[string]Profile, len(p.Profiles))
	for _, profile := range p.Profiles {
		if !opaqueID.MatchString(profile.ID) || !opaqueID.MatchString(profile.ToolVersion) ||
			!digestID.MatchString(profile.ToolDigest) || !digestID.MatchString(profile.ConfigDigest) ||
			!uniqueIDs(profile.Coverage) || profile.MaxAge <= 0 || profile.MaxDatabaseAge < 0 {
			return nil, nil, false
		}
		if _, exists := profiles[profile.ID]; exists {
			return nil, nil, false
		}
		profiles[profile.ID] = profile
	}
	waivers := make(map[findingKey]Waiver, len(p.Waivers))
	for _, w := range p.Waivers {
		key := findingKey{w.ProfileID, w.Fingerprint}
		if _, exists := profiles[w.ProfileID]; !exists || !digestID.MatchString(w.Fingerprint) ||
			!opaqueID.MatchString(w.ApprovalID) || w.ExpiresAt.IsZero() {
			return nil, nil, false
		}
		if _, exists := waivers[key]; exists {
			return nil, nil, false
		}
		waivers[key] = w
	}
	return profiles, waivers, true
}

func validReport(r Report, id string, scope Scope, p Profile, now time.Time) bool {
	if !r.Complete || r.ID != id || r.Scope != scope || r.ProfileID != p.ID ||
		r.ToolVersion != p.ToolVersion || r.ToolDigest != p.ToolDigest || r.ConfigDigest != p.ConfigDigest ||
		!sameCoverage(p.Coverage, r.Coverage) || r.StartedAt.IsZero() || r.FinishedAt.IsZero() ||
		r.FinishedAt.Before(r.StartedAt) || r.FinishedAt.After(now) ||
		now.Sub(r.StartedAt) > p.MaxAge || len(r.Findings) > 10000 {
		return false
	}
	// A declared database stamp, even when optional, must be internally coherent.
	if p.MaxDatabaseAge > 0 || r.DatabaseDigest != "" || !r.DatabaseAt.IsZero() {
		if !digestID.MatchString(r.DatabaseDigest) || r.DatabaseAt.IsZero() || r.DatabaseAt.After(r.StartedAt) {
			return false
		}
		if p.MaxDatabaseAge > 0 && now.Sub(r.DatabaseAt) > p.MaxDatabaseAge {
			return false
		}
	}
	seen := make(map[string]bool, len(r.Findings))
	for _, f := range r.Findings {
		if !f.Confirmed || severityRank(f.Severity) == 0 || !digestID.MatchString(f.Fingerprint) ||
			!opaqueID.MatchString(f.RuleID) || !opaqueID.MatchString(f.EvidenceID) || seen[f.Fingerprint] {
			return false
		}
		seen[f.Fingerprint] = true
	}
	return true
}

func result(state domain.WorkflowCheckState, reason string, evidence ...string) domain.WorkflowCheckResult {
	return domain.WorkflowCheckResult{Kind: Kind, State: state, Reason: reason, EvidenceIDs: evidence}
}

// Evaluate checks exactly one trusted receipt per required profile. It returns
// BLOCKED for unverified evidence; only a verified, complete report may
// establish a policy-blocking finding. PASS is not merge authority.
func Evaluate(ctx context.Context, expected Scope, policy Policy, receiptIDs []string, now time.Time, verifier ReportVerifier) domain.WorkflowCheckResult {
	profiles, waivers, ok := validatePolicy(policy)
	if !ok || expected != policy.Scope || now.IsZero() || verifier == nil || ctx.Err() != nil {
		return result(domain.WorkflowCheckBlocked, "security_policy_or_authority_unverified")
	}
	if len(receiptIDs) != len(profiles) || !uniqueIDs(receiptIDs) {
		return result(domain.WorkflowCheckBlocked, "security_receipts_incomplete")
	}
	seen := make(map[string]bool, len(profiles))
	var evidence, violations []string
	for _, id := range receiptIDs {
		r, err := verifier.VerifySecurityReport(ctx, id)
		profile, exists := profiles[r.ProfileID]
		if err != nil || ctx.Err() != nil || !exists || seen[r.ProfileID] || !validReport(r, id, expected, profile, now) {
			return result(domain.WorkflowCheckBlocked, "security_report_unverified")
		}
		seen[r.ProfileID] = true
		evidence = append(evidence, id)
		for _, f := range r.Findings {
			if severityRank(f.Severity) < severityRank(policy.BlockAt) {
				continue
			}
			if waiver, exists := waivers[findingKey{r.ProfileID, f.Fingerprint}]; exists && now.Before(waiver.ExpiresAt) {
				continue
			}
			violations = append(violations, f.EvidenceID)
		}
	}
	if ctx.Err() != nil {
		return result(domain.WorkflowCheckBlocked, "security_report_unverified")
	}
	if len(violations) > 0 {
		return result(domain.WorkflowCheckFail, "security_policy_violation", append(evidence, violations...)...)
	}
	return result(domain.WorkflowCheckPass, "security_required_profiles_verified", evidence...)
}
