package batchintake

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestResourceHeldDoesNotTrustNominalQuotaIdentity(t *testing.T) {
	facts := func(provider, account, worktree string) *domain.BatchIntakePlanFacts {
		return &domain.BatchIntakePlanFacts{Provider: provider, Account: account, Worktree: worktree}
	}
	for _, tc := range []struct {
		name string
		held *domain.BatchIntakePlanFacts
		next *domain.BatchIntakePlanFacts
	}{
		{"missing-held-provider", facts("", "A", "held"), facts("codex", "A", "next")},
		{"missing-next-provider", facts("codex", "A", "held"), facts("", "A", "next")},
		{"missing-held-account", facts("codex", "", "held"), facts("codex", "B", "next")},
		{"missing-next-account", facts("codex", "A", "held"), facts("codex", "", "next")},
		{"same-nominal-account", facts("codex", "A", "held"), facts("codex", "A", "next")},
		{"different-nominal-account", facts("codex", "A", "held"), facts("codex", "B", "next")},
		{"different-nominal-provider", facts("codex", "A", "held"), facts("copilot", "A", "next")},
		{"missing-held-plan", nil, facts("codex", "B", "next")},
		{"missing-next-plan", facts("codex", "A", "held"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !resourceHeld(tc.next, []reservation{{plan: tc.held, quota: true}}) {
				t.Fatal("quota pause must retain the dispatch reservation until account binding is verified")
			}
		})
	}
}

func TestResourceHeldIndependentNonQuotaWaitStillDrains(t *testing.T) {
	held := []reservation{{plan: &domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "held"}}}
	if resourceHeld(&domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "next"}, held) {
		t.Fatal("independent non-quota wait must not block dispatch")
	}
	if !resourceHeld(&domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "held"}, held) {
		t.Fatal("shared worktree must remain reserved")
	}
	if !resourceHeld(&domain.BatchIntakePlanFacts{UnknownOutcome: true}, held) {
		t.Fatal("unknown outcome must remain held")
	}
}

func TestResourceHeldRejectsUnknownNonQuotaResources(t *testing.T) {
	facts := func(repository, worktree string) *domain.BatchIntakePlanFacts {
		return &domain.BatchIntakePlanFacts{Repository: repository, Worktree: worktree}
	}
	for _, tc := range []struct {
		name string
		held *domain.BatchIntakePlanFacts
		next *domain.BatchIntakePlanFacts
	}{
		{"missing-held-plan", nil, facts("owner/repo", "next")},
		{"missing-next-plan", facts("owner/repo", "held"), nil},
		{"missing-held-repository", facts("", "held"), facts("owner/repo", "next")},
		{"blank-next-repository", facts("owner/repo", "held"), facts(" \t", "next")},
		{"missing-held-worktree", facts("owner/repo", ""), facts("owner/repo", "next")},
		{"blank-next-worktree", facts("owner/repo", "held"), facts("owner/repo", " \t")},
		{"same-worktree-after-trim", facts("owner/repo", "held"), facts("owner/repo", " held ")},
		{"unknown-held-outcome", &domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "held", UnknownOutcome: true}, facts("owner/repo", "next")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !resourceHeld(tc.next, []reservation{{plan: tc.held}}) {
				t.Fatal("unknown or conflicting nominal resource must remain held")
			}
		})
	}
	if !resourceHeld(&domain.BatchIntakePlanFacts{UnknownOutcome: true}, nil) {
		t.Fatal("unknown next outcome cannot dispatch on an idle queue")
	}
	if resourceHeld(nil, nil) {
		t.Fatal("an idle queue must still accept a legacy planless item")
	}
}
