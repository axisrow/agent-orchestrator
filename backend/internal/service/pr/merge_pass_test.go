package pr

import (
	"strings"
	"testing"
	"time"
)

func mergePassFixture() (mergePassInput, mergePassCandidate, mergePassCandidate) {
	scope := mergePassScope{Provider: "github", Host: "github.com", RepositoryID: "fixture-repo-1", TargetBranch: "main"}
	base := strings.Repeat("a", 40)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(number, priority int, head string) mergePassCandidate {
		r := mergePassRevision{Scope: scope, Number: number, Head: strings.Repeat(head, 40), Base: base}
		p := mergePassProof{Revision: r, VerifiedAt: now}
		return mergePassCandidate{Revision: r, Priority: priority, Open: true, Mergeable: true, Policy: &p, Task: &p, CI: &p, Review: &p, QA: &p, HumanRequirement: mergePassHumanRequired, Human: &p}
	}
	first, next := mk(9, 1, "b"), mk(2, 2, "c")
	return mergePassInput{Scope: scope, Base: base, StartedAt: now, ObservedAt: now, Now: now, Authoritative: true, BaseFenced: true, Candidates: []mergePassCandidate{next, first}}, first, next
}

func TestPlanMergePassOneAndRebuildAfterBaseChange(t *testing.T) {
	in, first, next := mergePassFixture()
	writes := 0
	// This is a tiny fake SCM. No provider, network or real ActionService
	// invocation. Its pending intent survives a simulated controller restart.
	simulate := func(snapshot mergePassInput) mergePassDecision {
		d := planMergePass(snapshot)
		if d.Candidate != nil {
			writes++
		}
		return d
	}
	if d := simulate(in); d.Candidate == nil || *d.Candidate != first.Revision || d.Reconcile != nil || writes != 1 {
		t.Fatalf("first pass = %+v, writes=%d", d, writes)
	}
	// Timeout: the write may still land. Fresh-looking open rows do not
	// clear the durable intent or permit a second mutation.
	in.Pending = &first.Revision
	in.Authoritative = false
	if d := simulate(in); d.Reconcile == nil || *d.Reconcile != first.Revision || d.Candidate != nil || writes != 1 {
		t.Fatalf("outage after restart = %+v, writes=%d", d, writes)
	}
	in.Authoritative = true
	if d := simulate(in); d.Reconcile == nil || d.Candidate != nil || writes != 1 {
		t.Fatalf("open readback = %+v, writes=%d", d, writes)
	}
	// Fake owner has independently confirmed and durably recorded a merge.
	// Rebuild the input only after that settlement; B0 receipts are stale.
	in.Pending = nil
	in.StartedAt = in.Now.Add(time.Second)
	in.Now = in.StartedAt
	in.ObservedAt = in.Now
	in.Base = strings.Repeat("d", 40)
	in.Candidates = []mergePassCandidate{next}
	if d := simulate(in); d.Candidate != nil || d.Reason != "no_eligible_pr" || writes != 1 {
		t.Fatalf("stale base receipt = %+v, writes=%d", d, writes)
	}
	next.Revision.Base = in.Base
	in.Candidates = []mergePassCandidate{next}
	// Rebuilding provider metadata alone does not replace old approvals.
	if d := simulate(in); d.Candidate != nil || writes != 1 {
		t.Fatalf("old evidence after base change = %+v", d)
	}
	r := next.Revision
	p := mergePassProof{Revision: r, VerifiedAt: in.Now}
	next.Policy, next.Task, next.CI, next.Review, next.QA, next.Human = &p, &p, &p, &p, &p, &p
	in.Candidates = []mergePassCandidate{next}
	if d := simulate(in); d.Candidate == nil || *d.Candidate != r || writes != 2 {
		t.Fatalf("fresh base receipt = %+v, writes=%d", d, writes)
	}
}

func TestPlanMergePassFailClosed(t *testing.T) {
	cases := []struct {
		name string
		edit func(*mergePassInput, *mergePassCandidate)
	}{
		{"unknown provider", func(i *mergePassInput, c *mergePassCandidate) { i.Authoritative = false }},
		{"stale poll", func(i *mergePassInput, c *mergePassCandidate) { i.ObservedAt = i.StartedAt.Add(-time.Second) }},
		{"future poll", func(i *mergePassInput, c *mergePassCandidate) { i.ObservedAt = i.Now.Add(time.Second) }},
		{"head-only provider", func(i *mergePassInput, c *mergePassCandidate) { i.BaseFenced = false }},
		{"unknown base", func(i *mergePassInput, c *mergePassCandidate) { i.Base = "" }},
		{"zero base", func(i *mergePassInput, c *mergePassCandidate) { i.Base = strings.Repeat("0", 40) }},
		{"draft", func(i *mergePassInput, c *mergePassCandidate) { c.Draft = true }},
		{"not open", func(i *mergePassInput, c *mergePassCandidate) { c.Open = false }},
		{"not mergeable", func(i *mergePassInput, c *mergePassCandidate) { c.Mergeable = false }},
		{"policy absent", func(i *mergePassInput, c *mergePassCandidate) { c.Policy = nil }},
		{"task absent", func(i *mergePassInput, c *mergePassCandidate) { c.Task = nil }},
		{"CI absent", func(i *mergePassInput, c *mergePassCandidate) { c.CI = nil }},
		{"review absent", func(i *mergePassInput, c *mergePassCandidate) { c.Review = nil }},
		{"QA absent", func(i *mergePassInput, c *mergePassCandidate) { c.QA = nil }},
		{"human requirement unknown", func(i *mergePassInput, c *mergePassCandidate) { c.HumanRequirement = mergePassHumanUnknown }},
		{"human requirement invalid", func(i *mergePassInput, c *mergePassCandidate) { c.HumanRequirement = 99 }},
		{"stale review same revision", func(i *mergePassInput, c *mergePassCandidate) {
			p := *c.Review
			p.VerifiedAt = i.StartedAt.Add(-time.Second)
			c.Review = &p
		}},
		{"future policy same revision", func(i *mergePassInput, c *mergePassCandidate) {
			p := *c.Policy
			p.VerifiedAt = i.Now.Add(time.Second)
			c.Policy = &p
		}},
		{"human absent", func(i *mergePassInput, c *mergePassCandidate) { c.Human = nil }},
		{"mixed object hash format", func(i *mergePassInput, c *mergePassCandidate) {
			r := c.Revision
			r.Head = strings.Repeat("f", 64)
			c.Revision = r
			p := mergePassProof{Revision: r, VerifiedAt: i.Now}
			c.Policy, c.Task, c.CI, c.Review, c.QA, c.Human = &p, &p, &p, &p, &p, &p
		}},
		{"proof before authoritative snapshot", func(i *mergePassInput, c *mergePassCandidate) { i.Now = i.Now.Add(time.Second); i.ObservedAt = i.Now }},
		{"head changed", func(i *mergePassInput, c *mergePassCandidate) { c.Revision.Head = strings.Repeat("f", 40) }},
		{"base changed", func(i *mergePassInput, c *mergePassCandidate) {
			i.Base = strings.Repeat("f", 40)
			c.Revision.Base = i.Base
		}},
		{"review foreign repo", func(i *mergePassInput, c *mergePassCandidate) {
			r := *c.Review
			r.Revision.Scope.RepositoryID = "other"
			c.Review = &r
		}},
		{"QA foreign PR", func(i *mergePassInput, c *mergePassCandidate) { r := *c.QA; r.Revision.Number++; c.QA = &r }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, c, _ := mergePassFixture()
			tc.edit(&in, &c)
			in.Candidates = []mergePassCandidate{c}
			if d := planMergePass(in); d.Candidate != nil || d.Reconcile != nil {
				t.Fatalf("unsafe admission: %+v", d)
			}
		})
	}
}

func TestPlanMergePassScopeAndDeterminism(t *testing.T) {
	in, first, next := mergePassFixture()
	next.Priority = first.Priority
	in.Candidates = []mergePassCandidate{first, next}
	if d := planMergePass(in); d.Candidate == nil || *d.Candidate != next.Revision {
		t.Fatalf("tie = %+v", d)
	}
	in.Candidates = []mergePassCandidate{next, first, next}
	if d := planMergePass(in); d.Candidate != nil || d.Reason != "duplicate_pr" {
		t.Fatalf("duplicate = %+v", d)
	}
	// Same PR number in another repository is independent, not a duplicate.
	foreign := next
	foreign.Revision.Scope.RepositoryID = "fixture-repo-2"
	r := foreign.Revision
	p := mergePassProof{Revision: r, VerifiedAt: in.Now}
	foreign.Policy, foreign.Task, foreign.CI, foreign.Review, foreign.QA, foreign.Human = &p, &p, &p, &p, &p, &p
	in.Candidates = []mergePassCandidate{foreign, next}
	if d := planMergePass(in); d.Candidate == nil || *d.Candidate != next.Revision {
		t.Fatalf("scope A = %+v", d)
	}
	// Scope A can be blocked on a pending write while a separate scope B
	// still selects exactly its own candidate.
	a := in
	a.Pending = &next.Revision
	if d := planMergePass(a); d.Candidate != nil || d.Reconcile == nil {
		t.Fatalf("scope A pending = %+v", d)
	}
	in.Scope = foreign.Revision.Scope
	if d := planMergePass(in); d.Candidate == nil || *d.Candidate != foreign.Revision {
		t.Fatalf("scope B = %+v", d)
	}
	// A mismatched durable intent is corrupt input, not authority to write.
	in.Pending = &next.Revision
	if d := planMergePass(in); d.Candidate != nil || d.Reconcile != nil || d.Reason != "invalid_pending_intent" {
		t.Fatalf("foreign pending = %+v", d)
	}
}

func TestPlanMergePassExplicitNoHumanPolicyAndFreshness(t *testing.T) {
	in, c, _ := mergePassFixture()
	c.HumanRequirement = mergePassHumanNotRequired
	c.Human = nil
	in.Candidates = []mergePassCandidate{c}
	if d := planMergePass(in); d.Candidate == nil {
		t.Fatalf("explicit policy should admit: %+v", d)
	}
	// A later poll with the same base/head cannot reuse yesterday's
	// validated policy/review evidence without checking it again.
	in.StartedAt = in.Now.Add(time.Second)
	in.ObservedAt = in.StartedAt
	in.Now = in.StartedAt
	if d := planMergePass(in); d.Candidate != nil {
		t.Fatalf("stale proof admitted: %+v", d)
	}
}

func TestPlanMergePassProofsAtOrAfterAuthoritativeSnapshot(t *testing.T) {
	in, c, _ := mergePassFixture()
	in.Now = in.Now.Add(time.Second)
	in.ObservedAt = in.Now
	// Old proof was within this pass, but before the authoritative snapshot.
	in.Candidates = []mergePassCandidate{c}
	if d := planMergePass(in); d.Candidate != nil {
		t.Fatalf("earlier proof admitted: %+v", d)
	}
	// Revalidate all proofs at the observed snapshot.
	p := mergePassProof{Revision: c.Revision, VerifiedAt: in.ObservedAt}
	c.Policy, c.Task, c.CI, c.Review, c.QA, c.Human = &p, &p, &p, &p, &p, &p
	in.Candidates = []mergePassCandidate{c}
	if d := planMergePass(in); d.Candidate == nil {
		t.Fatalf("fresh proof rejected: %+v", d)
	}
	// SHA-256 repositories must use matching 64-hex head and base.
	r := c.Revision
	r.Head = strings.Repeat("a", 64)
	r.Base = strings.Repeat("b", 64)
	in.Base = r.Base
	c.Revision = r
	p = mergePassProof{Revision: r, VerifiedAt: in.ObservedAt}
	c.Policy, c.Task, c.CI, c.Review, c.QA, c.Human = &p, &p, &p, &p, &p, &p
	in.Candidates = []mergePassCandidate{c}
	if d := planMergePass(in); d.Candidate == nil {
		t.Fatalf("matching SHA-256 format rejected: %+v", d)
	}
}
