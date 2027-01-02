package batchintake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestDependencyOrderRejectsMissingCycleAndForeignWithoutChangingInputs(t *testing.T) {
	makeItem := func(id string, needs ...string) domain.BatchIntakeItem {
		item := domain.BatchIntakeItem{ID: domain.BatchIntakeItemID(id), BatchID: "batch", ProjectID: "project"}
		item.Plan = &domain.BatchIntakePlanFacts{}
		for _, dep := range needs {
			item.Plan.Needs = append(item.Plan.Needs, domain.TaskDependency{TaskID: dep, Requires: domain.CriterionPRMerged})
		}
		return item
	}
	a, b, c := makeItem("A"), makeItem("B", "A"), makeItem("C", "A", "B")
	order, err := dependencyOrder([]domain.BatchIntakeItem{c, b, a})
	if err != nil || !slices.Equal(order, []domain.BatchIntakeItemID{"A", "B", "C"}) {
		t.Fatalf("stable order: %v %v", order, err)
	}
	for _, rows := range [][]domain.BatchIntakeItem{{a, c, b}, {b, a, c}} {
		got, err := dependencyOrder(rows)
		if err != nil || !slices.Equal(got, order) {
			t.Fatalf("insertion-order dependent: %v %v", got, err)
		}
	}
	foreign := a
	foreign.ProjectID = "elsewhere"
	wrongBatch := a
	wrongBatch.BatchID = "different"
	badCriterion := makeItem("B", "A")
	badCriterion.Plan.Needs[0].Requires = "done"
	for _, tc := range []struct {
		name string
		rows []domain.BatchIntakeItem
		want error
	}{
		{"missing", []domain.BatchIntakeItem{b}, errDependencyMissing},
		{"cross-project", []domain.BatchIntakeItem{foreign, b}, errDependencyMissing},
		{"cross-batch", []domain.BatchIntakeItem{wrongBatch, b}, errDependencyMissing},
		{"self", []domain.BatchIntakeItem{makeItem("A", "A")}, errDependencyCycle},
		{"cycle", []domain.BatchIntakeItem{makeItem("A", "C"), b, c}, errDependencyCycle},
		{"criterion", []domain.BatchIntakeItem{a, badCriterion}, errDependencyInvalid},
		{"duplicate", []domain.BatchIntakeItem{a, a}, errDependencyInvalid},
		{"duplicate-edge", []domain.BatchIntakeItem{a, makeItem("B", "A", "A")}, errDependencyInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if order, err := dependencyOrder(tc.rows); !errors.Is(err, tc.want) || order != nil {
				t.Fatalf("order = %v err = %v", order, err)
			}
		})
	}
}

type dependencyFixtureStore struct {
	Store         // Other queue methods are never called during eligibility.
	item          domain.BatchIntakeItem
	sess          domain.SessionRecord
	reports       []domain.ReportRecord
	pr            domain.PullRequest
	prFound       bool
	passport      domain.PRPassport
	passportFound bool
	err           error
}

func (f *dependencyFixtureStore) GetBatchIntakeItem(_ context.Context, id domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	return f.item, f.item.ID == id, f.err
}
func (f *dependencyFixtureStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	return f.sess, f.sess.ID == id, f.err
}
func (f *dependencyFixtureStore) ListReportsBySession(_ context.Context, _ domain.SessionID) ([]domain.ReportRecord, error) {
	return f.reports, f.err
}
func (f *dependencyFixtureStore) GetPR(_ context.Context, _ string) (domain.PullRequest, bool, error) {
	return f.pr, f.prFound, f.err
}

func (f *dependencyFixtureStore) PRPassport(_ context.Context, _ string, _ int) (domain.PRPassport, bool, error) {
	return f.passport, f.passportFound, f.err
}

func dependencyFixture() (*dependencyFixtureStore, domain.BatchIntakeItem) {
	start := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
	sessionStart := start.Add(time.Minute)
	done := start.Add(3 * time.Minute)
	merged := start.Add(4 * time.Minute)
	sid := domain.SessionID("worker-A")
	url := "https://github.com/acme/repo/pull/42"
	f := &dependencyFixtureStore{
		item:    domain.BatchIntakeItem{ID: "A", BatchID: "batch", ProjectID: "project", SpawnClientRequestID: "request-A", Status: domain.BatchIntakeDone, SessionID: &sid, CreatedAt: start, FinishedAt: &done, Plan: &domain.BatchIntakePlanFacts{Repository: "acme/repo"}},
		sess:    domain.SessionRecord{ID: sid, ProjectID: "project", Kind: domain.KindWorker, ClientRequestID: "request-A", ClientRequestCommitted: true, CreatedAt: sessionStart},
		reports: []domain.ReportRecord{{ID: "report-A", SessionID: sid, ProjectID: "project", State: domain.ReportDone, CreatedAt: start.Add(2 * time.Minute), Outputs: []domain.ReportOutput{{Kind: domain.ReportOutputPRCreated, Reference: url}}}},
		pr:      domain.PullRequest{URL: url, Number: 42, SessionID: sid, Repo: "acme/repo", Host: "github.com", Provider: "github", ProviderID: "PR_fixture", HeadSHA: strings.Repeat("a", 40), MergeCommitSHA: strings.Repeat("b", 40), Merged: true, ProviderState: "MERGED", CreatedAtProvider: sessionStart, MergedAtProvider: merged, ObservedAt: merged.Add(time.Second)},
		prFound: true,
	}
	next := domain.BatchIntakeItem{ID: "B", BatchID: "batch", ProjectID: "project", Plan: &domain.BatchIntakePlanFacts{Needs: []domain.TaskDependency{{TaskID: "A", Requires: domain.CriterionPRMerged}}}}
	return f, next
}

func TestDependencyGateRequiresCurrentDurableSCMMerge(t *testing.T) {
	f, next := dependencyFixture()
	s := &Service{store: f}
	// The receipt and a green open PR can never authorize the successor.
	f.pr.Merged = false
	f.pr.CI = domain.CIPassing
	f.pr.ProviderState = "OPEN"
	if s.dependenciesConfirmed(t.Context(), next) {
		t.Fatal("Done/open/green confirmed a merge")
	}
	f.pr.Merged = true
	f.pr.ProviderState = "MERGED"
	if !s.dependenciesConfirmed(t.Context(), next) {
		t.Fatal("exact current-task SCM receipt did not confirm")
	}
	// Restarting the service needs no in-memory claim or event as evidence.
	restarted := &Service{store: f}
	if !restarted.dependenciesConfirmed(t.Context(), next) {
		t.Fatal("durable merge did not survive service reconstruction")
	}

	for _, tc := range []struct {
		name   string
		mutate func(*dependencyFixtureStore)
	}{
		{"missing-pr", func(f *dependencyFixtureStore) { f.prFound = false }},
		{"lookup-error", func(f *dependencyFixtureStore) { f.err = errors.New("fixture") }},
		{"done-without-reference", func(f *dependencyFixtureStore) { f.reports[0].Outputs = nil }},
		{"reviewed-not-created", func(f *dependencyFixtureStore) { f.reports[0].Outputs[0].Kind = domain.ReportOutputPRReviewed }},
		{"old-report", func(f *dependencyFixtureStore) { f.reports[0].CreatedAt = f.sess.CreatedAt.Add(-time.Second) }},
		{"late-report", func(f *dependencyFixtureStore) { f.reports[0].CreatedAt = f.item.FinishedAt.Add(time.Second) }},
		{"foreign-report", func(f *dependencyFixtureStore) { f.reports[0].SessionID = "other" }},
		{"superseded-report", func(f *dependencyFixtureStore) { f.reports[0].LastError = domain.ReportSupersededReason }},
		{"ambiguous-output", func(f *dependencyFixtureStore) {
			f.reports[0].Outputs = append(f.reports[0].Outputs, domain.ReportOutput{Kind: domain.ReportOutputPRCreated, Reference: "https://github.com/acme/repo/pull/43"})
		}},
		{"uncommitted-session", func(f *dependencyFixtureStore) { f.sess.ClientRequestCommitted = false }},
		{"foreign-request", func(f *dependencyFixtureStore) { f.sess.ClientRequestID = "another" }},
		{"foreign-owner", func(f *dependencyFixtureStore) { f.pr.SessionID = "another" }},
		{"foreign-repository", func(f *dependencyFixtureStore) { f.pr.Repo = "acme/foreign" }},
		{"foreign-host", func(f *dependencyFixtureStore) { f.pr.Host = "example.invalid" }},
		{"foreign-pr", func(f *dependencyFixtureStore) { f.pr.URL = "https://github.com/acme/repo/pull/43"; f.pr.Number = 43 }},
		{"foreign-plan-repo", func(f *dependencyFixtureStore) { f.item.Plan.Repository = "acme/foreign" }},
		{"missing-plan", func(f *dependencyFixtureStore) { f.item.Plan = nil }},
		{"unknown-head", func(f *dependencyFixtureStore) { f.pr.HeadSHA = "unknown" }},
		{"unknown-merge-commit", func(f *dependencyFixtureStore) { f.pr.MergeCommitSHA = "" }},
		{"unknown-provider-id", func(f *dependencyFixtureStore) { f.pr.ProviderID = "" }},
		{"closed-unmerged", func(f *dependencyFixtureStore) {
			f.pr.Merged = false
			f.pr.Closed = true
			f.pr.ProviderState = "CLOSED"
		}},
		{"invented-merged-flag", func(f *dependencyFixtureStore) { f.pr.ProviderState = "OPEN" }},
		{"old-merge", func(f *dependencyFixtureStore) { f.pr.MergedAtProvider = f.sess.CreatedAt.Add(-time.Minute) }},
		{"unknown-merge-time", func(f *dependencyFixtureStore) { f.pr.MergedAtProvider = time.Time{} }},
		{"stale-observation", func(f *dependencyFixtureStore) { f.pr.ObservedAt = f.pr.MergedAtProvider.Add(-time.Second) }},
		{"wrong-batch", func(f *dependencyFixtureStore) { f.item.BatchID = "other" }},
		{"wrong-project", func(f *dependencyFixtureStore) { f.item.ProjectID = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, dependent := dependencyFixture()
			tc.mutate(fixture)
			if (&Service{store: fixture}).dependenciesConfirmed(t.Context(), dependent) {
				t.Fatal("unconfirmed or foreign evidence authorized successor")
			}
		})
	}
}

func TestDependencyOrderOneHundredFiftySyntheticTasks(t *testing.T) {
	items := make([]domain.BatchIntakeItem, 150)
	for i := range items {
		id := fmt.Sprintf("task-%03d", i)
		items[i] = domain.BatchIntakeItem{ID: domain.BatchIntakeItemID(id), BatchID: "batch", ProjectID: "project", Plan: &domain.BatchIntakePlanFacts{}}
		if i > 0 {
			items[i].Plan.Needs = []domain.TaskDependency{{TaskID: fmt.Sprintf("task-%03d", i-1), Requires: domain.CriterionPRMerged}}
		}
	}
	slices.Reverse(items)
	order, err := dependencyOrder(items)
	if err != nil || len(order) != len(items) {
		t.Fatalf("order length %d, err %v", len(order), err)
	}
	for i, id := range order {
		if id != domain.BatchIntakeItemID(fmt.Sprintf("task-%03d", i)) {
			t.Fatalf("at %d got %s", i, id)
		}
	}
}

func TestDependencyGateAcceptsAuthoritativeLocalMergePassport(t *testing.T) {
	f, next := dependencyFixture()
	// MarkPRMerged atomically records provider outcome but leaves raw
	// ProviderState from the preceding OPEN observation.
	f.pr.ProviderState = "OPEN"
	f.passportFound = true
	f.passport = domain.PRPassport{
		URL: f.pr.URL, HeadSHA: f.pr.HeadSHA, MergeCommitSHA: f.pr.MergeCommitSHA,
		Merged: true, MergeActor: "fixture-owner",
		Associations: []domain.HeadWorker{{HeadSHA: f.pr.HeadSHA, SessionID: string(f.sess.ID)}},
	}
	if !(&Service{store: f}).dependenciesConfirmed(t.Context(), next) {
		t.Fatal("exact authoritative local merge passport was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*dependencyFixtureStore)
	}{
		{"missing-passport", func(f *dependencyFixtureStore) { f.passportFound = false }},
		{"old-head", func(f *dependencyFixtureStore) { f.passport.HeadSHA = strings.Repeat("c", 40) }},
		{"wrong-merge", func(f *dependencyFixtureStore) { f.passport.MergeCommitSHA = strings.Repeat("c", 40) }},
		{"foreign-url", func(f *dependencyFixtureStore) { f.passport.URL = "https://github.com/acme/repo/pull/43" }},
		{"unknown-actor", func(f *dependencyFixtureStore) { f.passport.MergeActor = "unknown" }},
		{"blank-actor", func(f *dependencyFixtureStore) { f.passport.MergeActor = " " }},
		{"foreign-owner", func(f *dependencyFixtureStore) { f.passport.Associations[0].SessionID = "another" }},
		{"ambiguous-owner", func(f *dependencyFixtureStore) {
			f.passport.Associations = append(f.passport.Associations, domain.HeadWorker{HeadSHA: f.pr.HeadSHA, SessionID: "another"})
		}},
		{"old-association", func(f *dependencyFixtureStore) { f.passport.Associations[0].HeadSHA = strings.Repeat("c", 40) }},
		{"passport-unmerged", func(f *dependencyFixtureStore) { f.passport.Merged = false }},
		{"actual-pr-unmerged", func(f *dependencyFixtureStore) { f.pr.Merged = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, dependent := dependencyFixture()
			fixture.pr.ProviderState = "OPEN"
			fixture.passportFound = true
			fixture.passport = domain.PRPassport{URL: fixture.pr.URL, HeadSHA: fixture.pr.HeadSHA, MergeCommitSHA: fixture.pr.MergeCommitSHA, Merged: true, MergeActor: "fixture-owner", Associations: []domain.HeadWorker{{HeadSHA: fixture.pr.HeadSHA, SessionID: string(fixture.sess.ID)}}}
			tc.mutate(fixture)
			if (&Service{store: fixture}).dependenciesConfirmed(t.Context(), dependent) {
				t.Fatal("unconfirmed or ambiguous local merge accepted")
			}
		})
	}
}

func TestDependencyGateRejectsPRCreatedBeforeCurrentWorker(t *testing.T) {
	f, next := dependencyFixture()
	// The provider's timestamps are seconds-resolution. A PR created in
	// the spawn second is eligible, but a pre-existing PR that was claimed
	// by this session and merged later must not satisfy this task's receipt.
	f.sess.CreatedAt = f.sess.CreatedAt.Add(500 * time.Millisecond)
	if !(&Service{store: f}).dependenciesConfirmed(t.Context(), next) {
		t.Fatal("provider timestamp in the worker's spawn second was refused")
	}
	for _, tc := range []struct {
		name    string
		created func(*dependencyFixtureStore) time.Time
	}{
		{"older-pr-later-merge", func(f *dependencyFixtureStore) time.Time {
			return f.sess.CreatedAt.Truncate(time.Second).Add(-time.Second)
		}},
		{"unknown-created", func(f *dependencyFixtureStore) time.Time { return time.Time{} }},
		{"created-after-merge", func(f *dependencyFixtureStore) time.Time { return f.pr.MergedAtProvider.Add(time.Second) }},
		{"created-after-observation", func(f *dependencyFixtureStore) time.Time { return f.pr.ObservedAt.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, dependent := dependencyFixture()
			fixture.pr.CreatedAtProvider = tc.created(fixture)
			if (&Service{store: fixture}).dependenciesConfirmed(t.Context(), dependent) {
				t.Fatal("old or unconfirmed PR creation authorized successor")
			}
		})
	}
}
