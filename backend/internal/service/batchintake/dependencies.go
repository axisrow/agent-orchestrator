package batchintake

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

var (
	errDependencyMissing = errors.New("batch dependency is missing or outside this plan")
	errDependencyCycle   = errors.New("batch dependency cycle")
	errDependencyInvalid = errors.New("batch dependency or criterion is invalid")
)

// dependencyOrder validates the complete immutable batch graph before writing
// any new rows. Like the Dark Factory plan check, missing IDs and cycles fail
// closed. A stable ID order makes equally eligible tasks deterministic.
// The returned order is a preflight view, not a second dispatch queue.
func dependencyOrder(items []domain.BatchIntakeItem) ([]domain.BatchIntakeItemID, error) {
	byID := make(map[domain.BatchIntakeItemID]domain.BatchIntakeItem, len(items))
	ids := make([]domain.BatchIntakeItemID, 0, len(items))
	for _, item := range items {
		if item.ID == "" || item.BatchID == "" || item.ProjectID == "" {
			return nil, errDependencyInvalid
		}
		if _, exists := byID[item.ID]; exists {
			return nil, errDependencyInvalid
		}
		byID[item.ID] = item
		ids = append(ids, item.ID)
	}
	slices.Sort(ids)
	var order []domain.BatchIntakeItemID
	visiting := make(map[domain.BatchIntakeItemID]bool, len(items))
	visited := make(map[domain.BatchIntakeItemID]bool, len(items))
	var visit func(domain.BatchIntakeItemID) error
	visit = func(id domain.BatchIntakeItemID) error {
		if visiting[id] {
			return errDependencyCycle
		}
		if visited[id] {
			return nil
		}
		visiting[id] = true
		item := byID[id]
		var needs []domain.BatchIntakeItemID
		if item.Plan != nil {
			seen := map[domain.BatchIntakeItemID]bool{}
			for _, dep := range item.Plan.Needs {
				key := domain.BatchIntakeItemID(dep.TaskID)
				if key == "" || dep.Requires != domain.CriterionPRMerged || seen[key] {
					return errDependencyInvalid
				}
				seen[key] = true
				predecessor, ok := byID[key]
				if !ok || predecessor.BatchID != item.BatchID || predecessor.ProjectID != item.ProjectID {
					return errDependencyMissing
				}
				needs = append(needs, key)
			}
		}
		slices.Sort(needs)
		for _, dependency := range needs {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		delete(visiting, id)
		visited[id] = true
		order = append(order, id)
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// The existing local SCM read model is authoritative; never directly fetch or
// merge a worker-supplied URL here. Old stores without this capability hold.
type dependencyPRStore interface {
	GetPR(context.Context, string) (domain.PullRequest, bool, error)
}

type dependencyPassportStore interface {
	PRPassport(context.Context, string, int) (domain.PRPassport, bool, error)
}

func fullCommitSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return strings.Trim(s, "0") != ""
}

func sameRepositoryName(provider, a, b string) bool {
	if provider == "github" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func approvedDependencyRepository(raw string, ref domain.ChangeRequestReference) bool {
	// Existing plans use owner/name for public GitHub. An enterprise or GitLab
	// plan must name its exact host as a repository URL; never guess a provider.
	if strings.Count(raw, "/") == 1 && !strings.Contains(raw, ":") {
		return ref.Provider == "github" && ref.Host == "github.com" && strings.TrimSpace(raw) == raw &&
			sameRepositoryName(ref.Provider, raw, ref.Repository)
	}
	repo, err := domain.ParseRepositoryIdentity(raw)
	if err != nil || repo.Provider != ref.Provider || repo.Host != ref.Host {
		return false
	}
	return sameRepositoryName(ref.Provider, repo.Namespace+"/"+repo.Name, ref.Repository)
}

// currentTaskPR selects exactly one current, durable task result created by the
// linked session. A PR-reviewed output is not evidence that the worker's own
// task created the PR. Unrelated or later reports cannot replace its receipt.
func currentTaskPR(item domain.BatchIntakeItem, sess domain.SessionRecord, reports []domain.ReportRecord) (domain.ChangeRequestReference, bool) {
	if item.SessionID == nil || *item.SessionID == "" || item.SpawnClientRequestID == "" || item.Plan == nil ||
		item.Status != domain.BatchIntakeDone || item.FinishedAt == nil || item.FinishedAt.IsZero() ||
		item.CreatedAt.IsZero() || sess.ID != *item.SessionID || sess.ProjectID != item.ProjectID ||
		sess.Kind != domain.KindWorker || !sess.ClientRequestCommitted || sess.ClientRequestID != item.SpawnClientRequestID ||
		sess.CreatedAt.IsZero() || sess.CreatedAt.Before(item.CreatedAt) || sess.CreatedAt.After(*item.FinishedAt) {
		return domain.ChangeRequestReference{}, false
	}
	var latest *domain.ReportRecord
	ambiguous := false
	for i := range reports {
		r := &reports[i]
		if r.State != domain.ReportDone || r.SessionID != sess.ID || r.ProjectID != item.ProjectID || r.ID == "" ||
			r.CreatedAt.Before(sess.CreatedAt) || r.CreatedAt.After(*item.FinishedAt) {
			continue
		}
		if latest == nil || r.CreatedAt.After(latest.CreatedAt) {
			latest = r
			ambiguous = false
		} else if r.CreatedAt.Equal(latest.CreatedAt) && r.ID != latest.ID {
			// Equally current receipts cannot pick a PR by arbitrary row order.
			ambiguous = true
		}
	}
	if latest == nil || ambiguous || latest.LastError == domain.ReportSupersededReason {
		return domain.ChangeRequestReference{}, false
	}
	var ref domain.ChangeRequestReference
	for _, out := range latest.Outputs {
		if out.Kind != domain.ReportOutputPRCreated {
			continue
		}
		parsed, err := domain.ParseChangeRequestURL(out.Reference)
		if err != nil || (ref.URL != "" && parsed.Key() != ref.Key()) {
			return domain.ChangeRequestReference{}, false
		}
		ref = parsed
	}
	return ref, ref.URL != "" && approvedDependencyRepository(item.Plan.Repository, ref)
}

// mergedTaskPR binds the exact receipt to the provider-observed merged head.
// A worker note, bare Done, CI, or a stale/foreign PR cannot authorize a task.
func mergedTaskPR(ref domain.ChangeRequestReference, sess domain.SessionRecord, pr domain.PullRequest) bool {
	actual, err := domain.ParseChangeRequestURL(pr.URL)
	return err == nil && actual.Key() == ref.Key() && pr.SessionID == sess.ID &&
		pr.Provider == ref.Provider && pr.Host == ref.Host && sameRepositoryName(ref.Provider, pr.Repo, ref.Repository) &&
		pr.Number == ref.Number && strings.TrimSpace(pr.ProviderID) != "" && pr.Merged && !pr.Draft &&
		fullCommitSHA(pr.HeadSHA) && fullCommitSHA(pr.MergeCommitSHA) &&
		// Provider creation time is second-resolution on GitHub. Refuse an
		// older PR later claimed/merged by this worker; a PRCreated report and
		// changed current owner alone cannot prove this task opened the PR.
		!pr.CreatedAtProvider.IsZero() && !pr.CreatedAtProvider.Before(sess.CreatedAt.Truncate(time.Second)) &&
		!pr.MergedAtProvider.IsZero() && !pr.ObservedAt.IsZero() && !pr.MergedAtProvider.Before(sess.CreatedAt) &&
		!pr.CreatedAtProvider.After(pr.MergedAtProvider) && !pr.CreatedAtProvider.After(pr.ObservedAt) &&
		!pr.ObservedAt.Before(pr.MergedAtProvider)
}

// A provider-confirmed local merge action atomically updates the normalized
// state and passport, but MarkPRMerged leaves the previous raw ProviderState.
// Only accept this compatibility case using the existing exact provider merge
// actor and unambiguous head ownership evidence; a stale OPEN flag alone never
// grants authority.
func localMergePassportMatches(ref domain.ChangeRequestReference, sess domain.SessionRecord, pr domain.PullRequest, passport domain.PRPassport) bool {
	actual, err := domain.ParseChangeRequestURL(passport.URL)
	actor := strings.TrimSpace(passport.MergeActor)
	if err != nil || actual.Key() != ref.Key() || !passport.Merged || passport.HeadSHA != pr.HeadSHA ||
		passport.MergeCommitSHA != pr.MergeCommitSHA || actor == "" || strings.EqualFold(actor, "unknown") {
		return false
	}
	owned := false
	for _, association := range passport.Associations {
		// Passport heads are persisted in lower-case by the existing SCM writer.
		if association.HeadSHA != pr.HeadSHA {
			continue
		}
		if association.SessionID != string(sess.ID) {
			return false
		}
		owned = true
	}
	return owned
}

func (s *Service) dependenciesConfirmed(ctx context.Context, item domain.BatchIntakeItem) bool {
	if item.Plan == nil || len(item.Plan.Needs) == 0 {
		return true
	}
	prs, ok := s.store.(dependencyPRStore)
	if !ok || ctx.Err() != nil {
		return false
	}
	_, ready := domain.StartUnlessHeld(item.Plan.Needs, func(taskID string, criterion domain.TaskCriterion) bool {
		if criterion != domain.CriterionPRMerged || taskID == string(item.ID) || ctx.Err() != nil {
			return false
		}
		predecessor, found, err := s.store.GetBatchIntakeItem(ctx, domain.BatchIntakeItemID(taskID))
		if err != nil || !found || predecessor.ID != domain.BatchIntakeItemID(taskID) ||
			predecessor.BatchID != item.BatchID || predecessor.ProjectID != item.ProjectID ||
			predecessor.SessionID == nil || predecessor.Status != domain.BatchIntakeDone {
			return false
		}
		sess, found, err := s.store.GetSession(ctx, *predecessor.SessionID)
		if err != nil || !found {
			return false
		}
		reports, err := s.store.ListReportsBySession(ctx, sess.ID)
		if err != nil {
			return false
		}
		ref, ok := currentTaskPR(predecessor, sess, reports)
		if !ok {
			return false
		}
		pr, found, err := prs.GetPR(ctx, ref.URL)
		if err != nil || !found || ctx.Err() != nil || !mergedTaskPR(ref, sess, pr) {
			return false
		}
		if strings.EqualFold(pr.ProviderState, "merged") {
			return true
		}
		if !strings.EqualFold(pr.ProviderState, "open") && !strings.EqualFold(pr.ProviderState, "closed") {
			return false
		}
		passports, ok := s.store.(dependencyPassportStore)
		if !ok {
			return false
		}
		passport, found, err := passports.PRPassport(ctx, ref.URL, ref.Number)
		return err == nil && found && ctx.Err() == nil && localMergePassportMatches(ref, sess, pr, passport)
	}, func() {})
	return ready
}
