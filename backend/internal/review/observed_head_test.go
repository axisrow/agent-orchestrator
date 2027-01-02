package review

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestValidImmutableHead(t *testing.T) {
	for _, tc := range []struct {
		name, sha string
		want      bool
	}{
		{"sha1", strings.Repeat("a", 40), true}, {"sha256", strings.Repeat("b", 64), true},
		{"uppercase", strings.Repeat("A", 40), false}, {"short", "abc", false}, {"nonhex", strings.Repeat("z", 40), false},
		{"zero_sha1", strings.Repeat("0", 40), false}, {"zero_sha256", strings.Repeat("0", 64), false},
		{"leading_space", " " + strings.Repeat("a", 40), false}, {"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidImmutableHead(tc.sha); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestObservedHeadEligible(t *testing.T) {
	base := domain.PullRequest{URL: "https://github.invalid/x/y/pull/1", Number: 1, SessionID: "worker", HeadSHA: strings.Repeat("a", 40), Mergeability: domain.MergeMergeable}
	for _, tc := range []struct {
		name string
		edit func(*domain.PullRequest)
		want bool
	}{
		{"mergeable", func(*domain.PullRequest) {}, true},
		{"blocked", func(p *domain.PullRequest) { p.Mergeability = domain.MergeBlocked }, true},
		{"unstable", func(p *domain.PullRequest) { p.Mergeability = domain.MergeUnstable }, true},
		{"unknown", func(p *domain.PullRequest) { p.Mergeability = domain.MergeUnknown }, false},
		{"empty", func(p *domain.PullRequest) { p.Mergeability = "" }, false},
		{"unrecognized", func(p *domain.PullRequest) { p.Mergeability = "bogus" }, false},
		{"conflict", func(p *domain.PullRequest) { p.Mergeability = domain.MergeConflicting }, false},
		{"draft", func(p *domain.PullRequest) { p.Draft = true }, false},
		{"closed", func(p *domain.PullRequest) { p.Closed = true }, false},
		{"merged", func(p *domain.PullRequest) { p.Merged = true }, false},
		{"missing URL", func(p *domain.PullRequest) { p.URL = "" }, false},
		{"whitespace URL", func(p *domain.PullRequest) { p.URL = " " + p.URL }, false},
		{"missing number", func(p *domain.PullRequest) { p.Number = 0 }, false},
		{"invalid SHA", func(p *domain.PullRequest) { p.HeadSHA = "abc" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			tc.edit(&p)
			if got := ObservedHeadEligible(p); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestObservedTarget(t *testing.T) {
	base := domain.PullRequest{URL: "https://github.invalid/x/y/pull/1", Number: 1, SessionID: "worker", HeadSHA: strings.Repeat("a", 40), Mergeability: domain.MergeMergeable}
	foreign := base
	foreign.SessionID = "foreign"
	other := base
	other.URL = "https://github.invalid/x/y/pull/2"
	changed := base
	changed.HeadSHA = strings.Repeat("b", 40)
	draft := base
	draft.Draft = true
	for _, tc := range []struct {
		name   string
		prs    []domain.PullRequest
		worker domain.SessionID
		url    string
		want   bool
	}{
		{"one", []domain.PullRequest{base, other}, "worker", base.URL, true},
		{"duplicate", []domain.PullRequest{base, base}, "worker", base.URL, false},
		{"different head", []domain.PullRequest{base, changed}, "worker", base.URL, false},
		{"foreign", []domain.PullRequest{foreign}, "worker", base.URL, false},
		{"contradictory owner", []domain.PullRequest{base, foreign}, "worker", base.URL, false},
		{"draft", []domain.PullRequest{draft}, "worker", base.URL, false},
		{"missing", []domain.PullRequest{other}, "worker", base.URL, false},
		{"empty worker", []domain.PullRequest{base}, "", base.URL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ObservedTarget(tc.prs, tc.worker, tc.url)
			if ok != tc.want || (ok && (got.URL != base.URL || got.HeadSHA != base.HeadSHA || got.SessionID != base.SessionID)) {
				t.Fatalf("got %+v ok=%v want %v", got, ok, tc.want)
			}
		})
	}
}
