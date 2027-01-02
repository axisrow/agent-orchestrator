package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// PRMergeIntentScope is a verified immutable provider repository identity
// and target branch, not a local clone path or a user-supplied repository alias.
// This first seam only understands GitHub GraphQL terminal state and base
// facts. Other provider formats fail closed until their adapter proves them.
type PRMergeIntentScope struct {
	Provider, Host, RepositoryID, TargetBranch string
}

// PRMergeIntent is the durable record written BEFORE an external mutation.
// Reserving it is not permission to merge. This offline foundation has no
// active service caller and cannot derive provider/owner authorization.
type PRMergeIntent struct {
	ID                         string
	Scope                      PRMergeIntentScope
	PRProviderID               string
	Number                     int
	Head, Base, EvidenceDigest string
	ObservedAt, ReservedAt     time.Time
}

// PRMergeReadback contains independently authenticated provider facts already
// read after an intent. A transport timeout or open PR is not settlement.
// Repo identity, target, PR and actual outcome must all be verified upstream.
type PRMergeReadback struct {
	IntentID                               string
	Scope                                  PRMergeIntentScope
	PRProviderID                           string
	Number                                 int
	Head, Base, MergeCommit, ProviderState string
	ObservedAt, TerminalAt                 time.Time
	Authoritative, Merged, Closed          bool
}

var prMergeIntentSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
var prMergeIntentDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validPRMergeIntentText(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsRune(s, 0)
}
func (s PRMergeIntentScope) valid() bool {
	return s.Provider == "github" &&
		validPRMergeIntentText(s.Host) && s.Host == strings.ToLower(s.Host) &&
		validPRMergeIntentText(s.RepositoryID) && validPRMergeIntentText(s.TargetBranch)
}
func validPRMergeIntentSHA(s string) bool {
	return prMergeIntentSHA.MatchString(s) && strings.Trim(s, "0") != ""
}
func validPRMergeIntentTime(t time.Time) bool {
	return !t.IsZero() && time.Unix(0, t.UnixNano()).Equal(t)
}
func (i PRMergeIntent) valid() bool {
	return validPRMergeIntentText(i.ID) && i.Scope.valid() && validPRMergeIntentText(i.PRProviderID) && i.Number > 0 &&
		validPRMergeIntentSHA(i.Head) && validPRMergeIntentSHA(i.Base) && len(i.Head) == len(i.Base) &&
		prMergeIntentDigest.MatchString(i.EvidenceDigest) && strings.Trim(i.EvidenceDigest, "0") != "" &&
		validPRMergeIntentTime(i.ObservedAt) && validPRMergeIntentTime(i.ReservedAt) && !i.ReservedAt.Before(i.ObservedAt)
}

const insertPRMergeIntentSQL = `INSERT INTO pr_merge_intents
(intent_id,provider,host,repository_id,target_branch,pr_provider_id,pr_number,expected_head,expected_base,evidence_digest,observed_at_ns,reserved_at_ns)
SELECT ?,?,?,?,?,?,?,?,?,?,?,?
WHERE NOT EXISTS (SELECT 1 FROM pr_merge_intents WHERE provider=? AND host=?
 AND state<>'pending' AND settled_at_ns>=?) ON CONFLICT DO NOTHING`
const selectPendingPRMergeIntentSQL = `SELECT intent_id,provider,host,repository_id,target_branch,pr_provider_id,pr_number,
expected_head,expected_base,evidence_digest,observed_at_ns,reserved_at_ns
FROM pr_merge_intents WHERE provider=? AND host=? AND state='pending'`
const selectPRMergeIntentByIDSQL = `SELECT intent_id,provider,host,repository_id,target_branch,pr_provider_id,pr_number,
expected_head,expected_base,evidence_digest,observed_at_ns,reserved_at_ns
FROM pr_merge_intents WHERE intent_id=? AND state='pending'`
const settlePRMergeIntentSQL = `UPDATE pr_merge_intents SET state=?,settled_head=?,settled_base=?,merge_commit=?,settled_observed_at_ns=?,settled_at_ns=?
WHERE intent_id=? AND state='pending' AND EXISTS (
 SELECT 1 FROM pr WHERE pr.provider=pr_merge_intents.provider AND pr.host=pr_merge_intents.host
 AND pr.provider_id=pr_merge_intents.pr_provider_id AND pr.number=pr_merge_intents.pr_number
 AND pr.target_branch=pr_merge_intents.target_branch AND pr.head_sha=? AND pr.base_sha=? AND pr.provider_state=?)`

func scanPRMergeIntent(row *sql.Row) (PRMergeIntent, bool, error) {
	var i PRMergeIntent
	var observed, reserved int64
	err := row.Scan(&i.ID, &i.Scope.Provider, &i.Scope.Host, &i.Scope.RepositoryID, &i.Scope.TargetBranch,
		&i.PRProviderID, &i.Number, &i.Head, &i.Base, &i.EvidenceDigest, &observed, &reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return PRMergeIntent{}, false, nil
	}
	if err != nil {
		return PRMergeIntent{}, false, err
	}
	i.ObservedAt, i.ReservedAt = time.Unix(0, observed), time.Unix(0, reserved)
	if !i.valid() {
		return PRMergeIntent{}, false, errors.New("invalid durable PR merge intent")
	}
	return i, true, nil
}

func prMergeIntentTracked(ctx context.Context, q *gen.Queries, i PRMergeIntent) (domain.PullRequest, bool, error) {
	row, err := q.GetPRByProviderIdentity(ctx, gen.GetPRByProviderIdentityParams{Provider: i.Scope.Provider, Host: i.Scope.Host, ProviderID: i.PRProviderID})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PullRequest{}, false, nil
	}
	if err != nil {
		return domain.PullRequest{}, false, err
	}
	p := prRowFromGen(row)
	return p, p.Provider == i.Scope.Provider && p.Host == i.Scope.Host && p.ProviderID == i.PRProviderID &&
		p.Number == i.Number && p.TargetBranch == i.Scope.TargetBranch, nil
}

// ReservePRMergeIntent writes one unresolved intent per provider/host until
// a trusted observer can bind repository IDs, as well as per stable scope
// and stable provider PR. It requires the already-validated plan and a
// matching durable PR observation. false on duplicate/conflict is NOT a
// grant to repeat a previous write. No expiration can free the slot.
// A later reservation on that provider/host must observe it after the
// previous terminal settlement, even if a stale local PR row still matches.
func (s *Store) ReservePRMergeIntent(ctx context.Context, i PRMergeIntent) (bool, error) {
	if !i.valid() {
		return false, errors.New("invalid PR merge intent")
	}
	if ctx.Value(conversationProjectionTxKey{}) != nil {
		return false, errors.New("PR merge intent requires its own transaction")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	inserted := false
	err := s.inTxDB(ctx, "reserve PR merge intent", func(q *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("PR merge intent requires its own transaction")
		}
		p, ok, err := prMergeIntentTracked(ctx, q, i)
		if err != nil || !ok {
			return err
		}
		if p.Draft || p.Merged || p.Closed || p.HeadSHA != i.Head || p.BaseSHA != i.Base ||
			(p.ObservedAt.Before(i.ObservedAt) && p.LastSeenAt.Before(i.ObservedAt)) {
			return nil
		}
		res, err := db.ExecContext(ctx, insertPRMergeIntentSQL, i.ID, i.Scope.Provider, i.Scope.Host, i.Scope.RepositoryID,
			i.Scope.TargetBranch, i.PRProviderID, i.Number, i.Head, i.Base, i.EvidenceDigest, i.ObservedAt.UnixNano(), i.ReservedAt.UnixNano(),
			i.Scope.Provider, i.Scope.Host, i.ObservedAt.UnixNano())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		inserted = n == 1
		return err
	})
	return inserted && err == nil, err
}

// PendingPRMergeIntent reads the durable unresolved provider/host intent
// after a restart, retaining its original repository/branch even if the
// caller has a different alias. Reading never authorizes another merge.
func (s *Store) PendingPRMergeIntent(ctx context.Context, scope PRMergeIntentScope) (PRMergeIntent, bool, error) {
	if !scope.valid() {
		return PRMergeIntent{}, false, errors.New("invalid PR merge scope")
	}
	return scanPRMergeIntent(s.readDB.QueryRowContext(ctx, selectPendingPRMergeIntentSQL, scope.Provider, scope.Host))
}

func (r PRMergeReadback) matches(i PRMergeIntent) bool {
	return r.Authoritative && r.IntentID == i.ID && r.Scope == i.Scope && r.PRProviderID == i.PRProviderID && r.Number == i.Number &&
		validPRMergeIntentSHA(r.Head) && validPRMergeIntentSHA(r.Base) && len(r.Head) == len(i.Head) && len(r.Base) == len(i.Base) &&
		validPRMergeIntentTime(r.ObservedAt) && r.ObservedAt.After(i.ReservedAt) &&
		validPRMergeIntentTime(r.TerminalAt) && !r.ObservedAt.Before(r.TerminalAt)
}

// ReconcilePRMergeIntent settles only a provider-confirmed terminal readback
// whose exact terminal fact was ALREADY durably recorded by ordinary PR
// reconciliation/MarkPRMerged plus a fresh full base observation. The same
// transaction confirms that receipt
// before releasing the slot. Neither same-head nor other-head readback
// attributes the merge to AO. Open, unconfirmed, stale or mismatched outcomes
// remain pending indefinitely; a rejection/attempt recovery policy is later.
func (s *Store) ReconcilePRMergeIntent(ctx context.Context, r PRMergeReadback, now time.Time) (bool, error) {
	if !validPRMergeIntentText(r.IntentID) || !r.Scope.valid() {
		return false, errors.New("invalid PR merge readback")
	}
	if !r.Authoritative || !validPRMergeIntentTime(now) || now.Before(r.ObservedAt) || (!r.Merged && !r.Closed) || (r.Merged && r.Closed) {
		return false, nil
	}
	if ctx.Value(conversationProjectionTxKey{}) != nil {
		return false, errors.New("PR merge reconciliation requires its own transaction")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	settled := false
	err := s.inTxDB(ctx, "reconcile PR merge intent", func(q *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("PR merge reconciliation requires its own transaction")
		}
		i, ok, err := scanPRMergeIntent(db.QueryRowContext(ctx, selectPRMergeIntentByIDSQL, r.IntentID))
		if err != nil || !ok {
			return err
		}
		if !r.matches(i) {
			return nil
		}
		p, ok, err := prMergeIntentTracked(ctx, q, i)
		if err != nil || !ok {
			return err
		}
		// GitHub GraphQL emits uppercase MERGED/CLOSED. REST list `closed`
		// and a LastSeen-only no-op refresh cannot prove a full terminal record.
		// GitLab's current diff_refs.base_sha is not a trusted current target
		// tip, so this initial seam deliberately supports GitHub only.
		if p.HeadSHA != r.Head || p.BaseSHA != r.Base || p.ObservedAt.Before(r.ObservedAt) || p.ProviderState != r.ProviderState {
			return nil
		}
		state := "closed_unmerged"
		if r.Merged {
			if r.ProviderState != "MERGED" || !p.MergedAtProvider.Equal(r.TerminalAt) || !p.Merged || p.Closed || !validPRMergeIntentSHA(r.MergeCommit) || len(r.MergeCommit) != len(i.Head) || p.MergeCommitSHA != r.MergeCommit {
				return nil
			}
			state = "merged_same_head"
			if r.Head != i.Head {
				state = "merged_other_head"
			}
		} else if r.ProviderState != "CLOSED" || !p.ClosedAtProvider.Equal(r.TerminalAt) || !p.Closed || p.Merged || r.MergeCommit != "" || p.MergeCommitSHA != "" {
			return nil
		}
		res, err := db.ExecContext(ctx, settlePRMergeIntentSQL, state, r.Head, r.Base, r.MergeCommit, r.ObservedAt.UnixNano(), now.UnixNano(), i.ID, r.Head, r.Base, r.ProviderState)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		settled = n == 1
		return err
	})
	return settled && err == nil, err
}
