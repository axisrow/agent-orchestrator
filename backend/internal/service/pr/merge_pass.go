package pr

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// This helper only plans a single integration pass. It has no provider,
// mutation, credential, policy lookup, or scheduler. The owning controller
// must load a fresh authoritative snapshot and durable intent under its
// repository/target lease. In particular, ordinary head-only merge support
// cannot supply the stronger integration fence required by this contract.
type mergePassScope struct {
	Provider, Host, RepositoryID, TargetBranch string
}

type mergePassRevision struct {
	Scope      mergePassScope
	Number     int
	Head, Base string
}

// A proof is verified by its owning boundary in this pass. Its underlying
// receipt may predate the pass, but its continued validity must be checked
// again at/after the authoritative snapshot, e.g. a previously approved
// review could now be dismissed.
type mergePassProof struct {
	Revision   mergePassRevision
	VerifiedAt time.Time
}
type mergePassHumanRequirement uint8

const (
	mergePassHumanUnknown mergePassHumanRequirement = iota
	mergePassHumanNotRequired
	mergePassHumanRequired
)

type mergePassCandidate struct {
	Revision               mergePassRevision
	Priority               int
	Open, Draft, Mergeable bool
	// Non-nil proofs represent independently validated receipts, not user
	// claims. Each must bind the same immutable repo, PR, head AND base.
	Policy, Task, CI, Review, QA *mergePassProof
	HumanRequirement             mergePassHumanRequirement
	Human                        *mergePassProof
}

// Pending is retained across process restarts until authoritative readback
// and durable settlement. It is never cleared merely because a write timed
// out, the provider is unavailable, or a later read still reports open.
type mergePassInput struct {
	Scope                      mergePassScope
	Base                       string
	StartedAt, ObservedAt, Now time.Time
	Authoritative, BaseFenced  bool
	// AllowHeadOnly is set only by the trusted automatic controller after
	// an explicit scoped owner tradeoff. It is never a claim of base CAS.
	AllowHeadOnly bool
	Pending       *mergePassRevision
	Candidates    []mergePassCandidate
}

type mergePassDecision struct {
	// Exactly one of Candidate or Reconcile may be populated. No ordered list
	// of executable future candidates is returned: after a mutation/reconcile
	// the next pass must rebuild and revalidate all receipts.
	Candidate, Reconcile *mergePassRevision
	Reason               string
}

var mergePassSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func (s mergePassScope) valid() bool {
	for _, field := range []string{s.Provider, s.Host, s.RepositoryID, s.TargetBranch} {
		if field == "" || strings.TrimSpace(field) != field {
			return false
		}
	}
	return true
}

func (r mergePassRevision) valid() bool {
	return r.Scope.valid() && r.Number > 0 && len(r.Head) == len(r.Base) && validMergePassSHA(r.Head) && validMergePassSHA(r.Base)
}

func validMergePassSHA(sha string) bool {
	return mergePassSHA.MatchString(sha) && strings.Trim(sha, "0") != ""
}

func (p *mergePassProof) covers(r mergePassRevision, observedAt, now time.Time) bool {
	return p != nil && p.Revision == r && !p.VerifiedAt.Before(observedAt) && !now.Before(p.VerifiedAt)
}

func (c mergePassCandidate) eligible(scope mergePassScope, base string, observedAt, now time.Time) bool {
	r := c.Revision
	if !r.valid() || r.Scope != scope || r.Base != base || !c.Open || c.Draft || !c.Mergeable {
		return false
	}
	for _, proof := range []*mergePassProof{c.Policy, c.Task, c.CI, c.Review, c.QA} {
		if !proof.covers(r, observedAt, now) {
			return false
		}
	}
	switch c.HumanRequirement {
	case mergePassHumanNotRequired:
		return true
	case mergePassHumanRequired:
		return c.Human.covers(r, observedAt, now)
	default:
		return false
	}
}

func planMergePass(in mergePassInput) mergePassDecision {
	if !in.Scope.valid() {
		return mergePassDecision{Reason: "invalid_scope"}
	}
	// Pending reconciliation takes precedence over any new admission, even
	// when the provider is unavailable or target/base capabilities changed.
	if in.Pending != nil {
		if !in.Pending.valid() || in.Pending.Scope != in.Scope {
			return mergePassDecision{Reason: "invalid_pending_intent"}
		}
		pending := *in.Pending
		return mergePassDecision{Reconcile: &pending, Reason: "reconcile_pending"}
	}
	if !in.Authoritative || in.StartedAt.IsZero() || in.ObservedAt.Before(in.StartedAt) || in.Now.Before(in.ObservedAt) || !validMergePassSHA(in.Base) {
		return mergePassDecision{Reason: "unknown_or_stale_snapshot"}
	}
	if !in.BaseFenced && !in.AllowHeadOnly {
		return mergePassDecision{Reason: "base_fence_unsupported"}
	}
	// Never choose between contradictory copies of a PR from a compromised
	// or incomplete listing. Foreign rows cannot enter this scope.
	seen := make(map[int]bool)
	eligible := make([]mergePassCandidate, 0, len(in.Candidates))
	for _, c := range in.Candidates {
		if c.Revision.Scope != in.Scope {
			continue
		}
		if seen[c.Revision.Number] {
			return mergePassDecision{Reason: "duplicate_pr"}
		}
		seen[c.Revision.Number] = true
		if c.eligible(in.Scope, in.Base, in.ObservedAt, in.Now) {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return mergePassDecision{Reason: "no_eligible_pr"}
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].Priority != eligible[j].Priority {
			return eligible[i].Priority < eligible[j].Priority
		}
		return eligible[i].Revision.Number < eligible[j].Revision.Number
	})
	chosen := eligible[0].Revision
	return mergePassDecision{Candidate: &chosen, Reason: "one_candidate"}
}
