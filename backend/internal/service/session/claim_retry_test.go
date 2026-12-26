package session

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type claimReadScript struct {
	claimTargetSCM
	failures []error
	calls    int
}

func (s *claimReadScript) FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	s.calls++
	if s.calls <= len(s.failures) {
		// The multi-provider reader puts failures on unfetched observations.
		return []ports.SCMObservation{{Error: s.failures[s.calls-1]}}, nil
	}
	return s.claimTargetSCM.FetchPullRequests(ctx, refs)
}

func TestClaimPRReadRetry(t *testing.T) {
	timeout := &url.Error{Op: "Post", URL: "https://example.invalid/graphql", Err: context.DeadlineExceeded}
	for _, tc := range []struct {
		name     string
		failures []error
		want     error
		calls    int
	}{
		{"short flap", []error{timeout}, nil, 2},
		{"persistent outage", []error{ports.ErrSCMTransient, timeout}, ErrSCMUnavailable, 2},
		{"not found", []error{ports.ErrSCMNotFound}, ErrPRNotFound, 1},
		{"not found after timeout", []error{timeout, ports.ErrSCMNotFound}, ErrPRNotFound, 2},
		{"permission denied", []error{errors.New("forbidden")}, ErrSCMUnavailable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := newFakeStore()
				st.sessions["mer-1"] = domain.SessionRecord{ID: "mer-1", ProjectID: "mer", Kind: domain.KindWorker, Metadata: domain.SessionMetadata{WorkspacePath: "/ws"}}
				st.projects["mer"] = domain.ProjectRecord{ID: "mer", RepoOriginURL: "https://github.com/acme/repo"}
				scm := &claimReadScript{failures: tc.failures}
				claimer := &fakePRClaimer{}
				svc := NewWithDeps(Deps{Store: st, PRClaimer: claimer, SCM: scm})
				start := time.Now()
				_, err := svc.ClaimPR(t.Context(), "mer-1", "7", ClaimPROptions{RetryRead: true})
				if !errors.Is(err, tc.want) || scm.calls != tc.calls || claimer.called != (tc.want == nil) {
					t.Fatalf("err=%v, reads=%d, claimed=%t", err, scm.calls, claimer.called)
				}
				if elapsed := time.Since(start); elapsed != time.Duration(tc.calls-1)*1500*time.Millisecond {
					t.Fatalf("backoff=%s", elapsed)
				}
				var read *ClaimReadError
				if tc.want == ErrSCMUnavailable && (!errors.As(err, &read) || read.Attempts != tc.calls) {
					t.Fatalf("missing attempts: %v", err)
				}
			})
		})
	}
}

func TestClaimPRReadRetryCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scm := &claimReadScript{failures: []error{ports.ErrSCMTransient}}
		svc := &Service{scm: scm}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		_, err := svc.readClaimPR(ctx, ports.SCMPRRef{}, true)
		if !errors.Is(err, context.DeadlineExceeded) || scm.calls != 1 {
			t.Fatalf("err=%v reads=%d", err, scm.calls)
		}
	})
}
