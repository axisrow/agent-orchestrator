package securitycheck

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type testVerifier func(context.Context, string) (Report, error)

func (f testVerifier) VerifySecurityReport(ctx context.Context, id string) (Report, error) {
	return f(ctx, id)
}

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func fixture() (Scope, Policy, []Report, time.Time) {
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	scope := Scope{
		Subject: domain.WorkflowCheckSubject{Provider: "github", Host: "github.com", Repository: "owner/repo", ProviderPRID: "12345",
			PRURL: "https://github.com/owner/repo/pull/42", Number: 42, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40)},
		CandidateTree: strings.Repeat("c", 40), PolicyRevision: "rev-2", ConfigDigest: digest("d"),
	}
	profiles := []Profile{
		{ID: "gitleaks", ToolVersion: "7.4.0", ToolDigest: digest("1"), ConfigDigest: digest("2"),
			Coverage: []string{"introduced-commits", "exact-diff"}, MaxAge: time.Hour},
		{ID: "govulncheck", ToolVersion: "1.11.0", ToolDigest: digest("3"), ConfigDigest: digest("4"),
			Coverage: []string{"linux-amd64", "windows-amd64"}, MaxAge: time.Hour, MaxDatabaseAge: 24 * time.Hour},
	}
	policy := Policy{Scope: scope, Profiles: profiles, BlockAt: SeverityMedium}
	reports := make([]Report, 0, len(profiles))
	for _, p := range profiles {
		r := Report{ID: "receipt-" + p.ID, ProfileID: p.ID, Scope: scope,
			ToolVersion: p.ToolVersion, ToolDigest: p.ToolDigest, ConfigDigest: p.ConfigDigest,
			Coverage: append([]string(nil), p.Coverage...), StartedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-5 * time.Minute), Complete: true}
		if p.MaxDatabaseAge > 0 {
			r.DatabaseDigest, r.DatabaseAt = digest("5"), now.Add(-time.Hour)
		}
		reports = append(reports, r)
	}
	return scope, policy, reports, now
}

func verified(reports []Report) ReportVerifier {
	return testVerifier(func(_ context.Context, id string) (Report, error) {
		for _, r := range reports {
			if r.ID == id {
				return r, nil
			}
		}
		return Report{}, errors.New("unverified")
	})
}

func ids() []string { return []string{"receipt-gitleaks", "receipt-govulncheck"} }

func finding() Finding {
	return Finding{Fingerprint: digest("6"), RuleID: "GO-2027-0000", EvidenceID: "finding-1", Severity: SeverityHigh, Confirmed: true}
}

func TestEvaluateSecurityReport(t *testing.T) {
	s, p, rs, now := fixture()
	// Different coverage ordering is equivalent. PASS lists verified receipts.
	rs[0].Coverage[0], rs[0].Coverage[1] = rs[0].Coverage[1], rs[0].Coverage[0]
	r := Evaluate(context.Background(), s, p, ids(), now, verified(rs))
	if r.Kind != Kind || r.State != domain.WorkflowCheckPass || len(r.EvidenceIDs) != 2 || r.Reason != "security_required_profiles_verified" {
		t.Fatalf("complete evidence = %+v", r)
	}
	// A scanner's successful process exit does not override actual findings.
	rs[1].Findings = []Finding{finding()}
	r = Evaluate(context.Background(), s, p, ids(), now, verified(rs))
	if r.State != domain.WorkflowCheckFail || r.Reason != "security_policy_violation" || len(r.EvidenceIDs) != 3 || r.EvidenceIDs[2] != "finding-1" {
		t.Fatalf("blocking finding = %+v", r)
	}
	rs[1].Findings[0].Severity = SeverityLow
	r = Evaluate(context.Background(), s, p, ids(), now, verified(rs))
	if r.State != domain.WorkflowCheckPass {
		t.Fatalf("below policy threshold = %+v", r)
	}
}

func TestEvaluateSecurityWaivers(t *testing.T) {
	for _, tc := range []struct {
		name, profile, fp string
		expiry            time.Duration
		state             domain.WorkflowCheckState
	}{
		{"exact active", "govulncheck", digest("6"), time.Minute, domain.WorkflowCheckPass},
		{"wrong profile", "gitleaks", digest("6"), time.Minute, domain.WorkflowCheckFail},
		{"different artifact fingerprint", "govulncheck", digest("7"), time.Minute, domain.WorkflowCheckFail},
		{"expired", "govulncheck", digest("6"), -time.Minute, domain.WorkflowCheckFail},
		{"exact expiry", "govulncheck", digest("6"), 0, domain.WorkflowCheckFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, rs, now := fixture()
			rs[1].Findings = []Finding{finding()}
			p.Waivers = []Waiver{{ProfileID: tc.profile, Fingerprint: tc.fp, ApprovalID: "owner-approval-1", ExpiresAt: now.Add(tc.expiry)}}
			got := Evaluate(context.Background(), s, p, ids(), now, verified(rs))
			if got.State != tc.state {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestEvaluateSecurityBlocksUnknownReport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Report, time.Time)
	}{
		{"wrong repository", func(r *Report, _ time.Time) { r.Scope.Subject.Repository = "other/repo" }},
		{"wrong provider", func(r *Report, _ time.Time) { r.Scope.Subject.Provider = "other" }},
		{"wrong host", func(r *Report, _ time.Time) { r.Scope.Subject.Host = "other.test" }},
		{"wrong PR", func(r *Report, _ time.Time) { r.Scope.Subject.Number++ }},
		{"wrong provider PR ID", func(r *Report, _ time.Time) { r.Scope.Subject.ProviderPRID = "999" }},
		{"wrong PR URL", func(r *Report, _ time.Time) { r.Scope.Subject.PRURL += "1" }},
		{"wrong head", func(r *Report, _ time.Time) { r.Scope.Subject.HeadSHA = strings.Repeat("0", 40) }},
		{"wrong base", func(r *Report, _ time.Time) { r.Scope.Subject.BaseSHA = strings.Repeat("0", 40) }},
		{"wrong candidate tree", func(r *Report, _ time.Time) { r.Scope.CandidateTree = strings.Repeat("0", 40) }},
		{"wrong policy revision", func(r *Report, _ time.Time) { r.Scope.PolicyRevision = "old" }},
		{"wrong effective config", func(r *Report, _ time.Time) { r.Scope.ConfigDigest = digest("0") }},
		{"wrong tool version", func(r *Report, _ time.Time) { r.ToolVersion = "1.0" }},
		{"wrong tool digest", func(r *Report, _ time.Time) { r.ToolDigest = digest("0") }},
		{"wrong scanner config", func(r *Report, _ time.Time) { r.ConfigDigest = digest("0") }},
		{"unknown profile", func(r *Report, _ time.Time) { r.ProfileID = "unknown" }},
		{"missing coverage", func(r *Report, _ time.Time) { r.Coverage = r.Coverage[:1] }},
		{"wrong coverage", func(r *Report, _ time.Time) { r.Coverage[0] = "unknown" }},
		{"duplicate coverage", func(r *Report, _ time.Time) { r.Coverage[1] = r.Coverage[0] }},
		{"partial report", func(r *Report, _ time.Time) { r.Complete = false }},
		{"stale scan start", func(r *Report, now time.Time) { r.StartedAt = now.Add(-2 * time.Hour) }},
		{"future report", func(r *Report, now time.Time) { r.FinishedAt = now.Add(time.Second) }},
		{"inverted scan time", func(r *Report, _ time.Time) { r.FinishedAt = r.StartedAt.Add(-time.Second) }},
		{"zero time", func(r *Report, _ time.Time) { r.StartedAt = time.Time{} }},
		{"missing database", func(r *Report, _ time.Time) { r.DatabaseDigest = ""; r.DatabaseAt = time.Time{} }},
		{"stale database", func(r *Report, now time.Time) { r.DatabaseAt = now.Add(-25 * time.Hour) }},
		{"future database", func(r *Report, now time.Time) { r.DatabaseAt = now }},
		{"unconfirmed finding", func(r *Report, _ time.Time) { f := finding(); f.Confirmed = false; r.Findings = []Finding{f} }},
		{"unknown severity", func(r *Report, _ time.Time) { f := finding(); f.Severity = "unknown"; r.Findings = []Finding{f} }},
		{"missing evidence", func(r *Report, _ time.Time) { f := finding(); f.EvidenceID = ""; r.Findings = []Finding{f} }},
		{"malformed evidence", func(r *Report, _ time.Time) {
			f := finding()
			f.EvidenceID = "raw scanner output"
			r.Findings = []Finding{f}
		}},
		{"missing rule", func(r *Report, _ time.Time) { f := finding(); f.RuleID = ""; r.Findings = []Finding{f} }},
		{"invalid fingerprint", func(r *Report, _ time.Time) {
			f := finding()
			f.Fingerprint = "not-a-digest"
			r.Findings = []Finding{f}
		}},
		{"duplicate finding", func(r *Report, _ time.Time) { r.Findings = []Finding{finding(), finding()} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, rs, now := fixture()
			tc.change(&rs[1], now)
			got := Evaluate(context.Background(), s, p, ids(), now, verified(rs))
			if got.State != domain.WorkflowCheckBlocked || len(got.EvidenceIDs) != 0 {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestEvaluateSecurityBlocksMissingAuthorityOrPolicy(t *testing.T) {
	s, p, rs, now := fixture()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	wrongReceipt := testVerifier(func(_ context.Context, _ string) (Report, error) { return rs[0], nil })
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		receiptIDs []string
		v          ReportVerifier
	}{
		{"nil verifier", context.Background(), ids(), nil},
		{"missing receipt", context.Background(), ids()[:1], verified(rs)},
		{"duplicate receipt", context.Background(), []string{ids()[0], ids()[0]}, verified(rs)},
		{"unknown receipt", context.Background(), []string{ids()[0], "unknown"}, verified(rs)},
		{"wrong verified ID", context.Background(), ids(), wrongReceipt},
		{"canceled", canceled, ids(), verified(rs)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(tc.ctx, s, p, tc.receiptIDs, now, tc.v); got.State != domain.WorkflowCheckBlocked || len(got.EvidenceIDs) != 0 {
				t.Fatalf("got %+v", got)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*Policy)
	}{
		{"wrong policy subject", func(p *Policy) { p.Scope.Subject.Number++ }},
		{"missing profiles", func(p *Policy) { p.Profiles = nil }},
		{"duplicate profile", func(p *Policy) { p.Profiles = append(p.Profiles, p.Profiles[0]) }},
		{"missing coverage", func(p *Policy) { p.Profiles[0].Coverage = nil }},
		{"invalid threshold", func(p *Policy) { p.BlockAt = "unknown" }},
		{"invalid max age", func(p *Policy) { p.Profiles[0].MaxAge = 0 }},
		{"invalid config", func(p *Policy) { p.Profiles[0].ConfigDigest = "" }},
		{"unattributed waiver", func(p *Policy) {
			p.Waivers = []Waiver{{ProfileID: "govulncheck", Fingerprint: digest("6"), ExpiresAt: now.Add(time.Hour)}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, rs, now := fixture()
			tc.change(&p)
			if got := Evaluate(context.Background(), s, p, ids(), now, verified(rs)); got.State != domain.WorkflowCheckBlocked {
				t.Fatalf("got %+v", got)
			}
		})
	}
	// Two distinct receipt IDs with the same verified scanner are not two profiles.
	rs[1] = rs[0]
	rs[1].ID = ids()[1]
	if got := Evaluate(context.Background(), s, p, ids(), now, verified(rs)); got.State != domain.WorkflowCheckBlocked {
		t.Fatalf("duplicate profile got %+v", got)
	}
}
