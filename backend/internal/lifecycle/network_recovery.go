package lifecycle

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const waitingNetwork = "Waiting for Network"
const unverifiedDelivery = "Delivery unverified"

type NetworkResult int

const (
	RoutePermanent NetworkResult = iota
	RouteTransient
	RouteReady
)

// NetworkProvider is opt-in. EligibleRoute returns an opaque endpoint/proxy
// key only for a proven stranded, unfinished turn with permission, quota,
// dependency, cancellation and side-effect checks satisfied. DNS alone is
// never RouteReady. Continue must fence the supplied revision and generation
// at dispatch, never relaunch or replay, and return true ONLY for a correlated
// start. No production adapter currently supplies those guarantees.
type NetworkProvider interface {
	EligibleRoute(domain.SessionRecord) string
	Probe(context.Context, string) NetworkResult
	Continue(context.Context, domain.SessionRecord) bool
}

func WithNetworkProvider(p NetworkProvider) Option {
	return func(m *Manager) { m.networkProvider = p }
}

// NetworkPoll returns nil when the daemon lacks a safe continuation adapter.
// Like the other daemon observers this runs serially, including after wake.
func (m *Manager) NetworkPoll(list func(context.Context) ([]domain.SessionRecord, error)) func(context.Context) error {
	if m.networkProvider == nil {
		return nil
	}
	return func(ctx context.Context) error {
		rows, err := list(ctx)
		if err != nil {
			return err
		}
		return m.recoverNetworkTurns(ctx, rows, m.networkProvider, m.clock())
	}
}

func networkCandidate(r domain.SessionRecord) bool {
	f := r.Metadata.TurnFailure
	return f != nil && f.Class == "enotfound" && f.Code == 0 && f.Reason == "" &&
		f.NetworkState == waitingNetwork && !f.At.IsZero() && f.At.Equal(r.Activity.LastActivityAt) &&
		!r.Metadata.LatestUserPromptAt.After(f.At) && r.Activity.State == domain.ActivityIdle &&
		r.Harness == domain.HarnessClaudeCode && r.Mode == domain.SessionModeTUI &&
		!r.IsTerminated && r.Kind == domain.KindWorker && r.IssueID != "" && r.Metadata.WorkspacePath != "" &&
		r.Metadata.RuntimeHandleID != "" && r.Metadata.RuntimeLaunchID != "" &&
		r.Metadata.AgentSessionID != "" && r.Metadata.AgentSessionIDLaunchID == r.Metadata.RuntimeLaunchID
}

func (m *Manager) recoverNetworkTurns(ctx context.Context, rows []domain.SessionRecord, p NetworkProvider, now time.Time) error {
	groups := map[string][]domain.SessionRecord{}
	var errs []error
	for _, r := range rows {
		f := r.Metadata.TurnFailure
		if f == nil || f.NetworkState != waitingNetwork {
			continue
		}
		route := ""
		if networkCandidate(r) {
			route = p.EligibleRoute(r)
		}
		if route == "" {
			_, err := m.saveNetwork(ctx, r, "Needs attention", nil, f.NetworkAttempts, now)
			if err != nil {
				errs = append(errs, err)
			}
			continue
		}
		groups[route] = append(groups[route], r)
	}
	for route, group := range groups {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var due time.Time
		attempts := 0
		for _, r := range group {
			f := r.Metadata.TurnFailure
			attempts = max(attempts, f.NetworkAttempts)
			if f.NextCheckAt != nil && f.NextCheckAt.After(due) {
				due = *f.NextCheckAt
			}
		}
		if now.Before(due) {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		result := p.Probe(probe, route)
		if probe.Err() != nil {
			result = RouteTransient
		}
		cancel()
		attempts++
		state := "Route needs attention"
		var next *time.Time
		if result == RouteTransient && attempts < 8 {
			delay := time.Second << attempts
			at := now.Add(min(time.Minute, delay+rand.N(delay)))
			next = &at
			state = waitingNetwork
		}
		for _, r := range group {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if result == RouteReady {
				if err := m.continueNetwork(ctx, r, p, route, attempts, now); err != nil {
					errs = append(errs, err)
				}
			} else if _, err := m.saveNetwork(ctx, r, state, next, attempts, now); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// A lost revision race always abandons this sweep. A crash between claim
// and confirmation leaves an unverified record that cannot be resent.
func (m *Manager) saveNetwork(ctx context.Context, r domain.SessionRecord, state string, next *time.Time, attempts int, now time.Time) (bool, error) {
	f := *r.Metadata.TurnFailure
	f.NetworkState, f.NextCheckAt, f.NetworkAttempts = state, next, attempts
	r.Metadata.TurnFailure = &f
	if !keepTurnFailureFacts(r.Harness, &r.Metadata) {
		return false, nil
	}
	r.UpdatedAt = now
	return m.store.UpdateSessionFromActivitySignal(ctx, r, r.Revision)
}

func (m *Manager) continueNetwork(ctx context.Context, r domain.SessionRecord, p NetworkProvider, route string, attempts int, now time.Time) error {
	if p.EligibleRoute(r) != route {
		return nil
	}
	claimed, err := m.saveNetwork(ctx, r, unverifiedDelivery, nil, attempts, now)
	if err != nil || !claimed {
		return err
	}
	cur, ok, err := m.store.GetSession(ctx, r.ID)
	if err != nil || !ok {
		return err
	}
	f := cur.Metadata.TurnFailure
	if cur.Revision != r.Revision+1 || f == nil || f.NetworkState != unverifiedDelivery || !f.SameTurn(r.Metadata.TurnFailure) || p.EligibleRoute(cur) != route {
		return nil
	}
	delivery, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !p.Continue(delivery, cur) {
		return nil
	}
	_, err = m.saveNetwork(ctx, cur, "Started", nil, attempts, now)
	return err
}
