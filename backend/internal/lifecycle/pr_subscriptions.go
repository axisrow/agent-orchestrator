package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// prSubscriptionStore is the persistence slice PR watch evaluation reads.
type prSubscriptionStore interface {
	ListActivePRSubscriptionsByPR(ctx context.Context, prURL string) ([]domain.PRSubscription, error)
	UpdatePRSubscriptionBaseline(ctx context.Context, id string, baseline domain.PRSubscriptionBaseline) error
	ClosePRSubscription(ctx context.Context, id string, status domain.PRSubscriptionStatus, firedEvent domain.PRSubscriptionEvent, firedSummary string, at time.Time) (bool, error)
}

// applyPRSubscriptions evaluates every active PR watch against one fetched SCM
// observation of that PR. It runs inside the existing observation reaction
// path — the watcher that already polls PRs — and delivers a wake through the
// same nudge contract the CI-failure reactions use, so there is no second
// dispatcher. Watches from any session on this PR are evaluated here, because
// the PR owner is the observed session. That also names the ceiling: the
// observer skips terminated owner sessions, so a watch on their PR fires only
// after the owner is restored (exited owners keep being observed); until then
// the watch stays open, holding one of the session's slots.
func (m *Manager) applyPRSubscriptions(ctx context.Context, o ports.SCMObservation) error {
	prURL := firstSCMNonEmpty(o.PR.URL, o.PR.HTMLURL)
	if prURL == "" {
		return nil
	}
	store, ok := m.store.(prSubscriptionStore)
	if !ok {
		return nil
	}
	subs, err := store.ListActivePRSubscriptionsByPR(ctx, prURL)
	if err != nil {
		return fmt.Errorf("list active PR subscriptions for %s: %w", prURL, err)
	}
	if len(subs) == 0 {
		return nil
	}
	now := m.clock().UTC()
	prLabel := prIdentity(scmToPRObservation(o))
	// The watches are independent: one watch's failure must not starve the
	// others, so the loop keeps going and the first real error surfaces after
	// every watch has had its pass. An expected guard refusal produces no
	// error at all and reaches here as a plain defer.
	var firstErr error
	for _, sub := range subs {
		if err := m.evaluatePRSubscription(ctx, store, sub, o, prURL, prLabel, now); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			slog.Default().Warn("lifecycle: PR watch evaluation failed", "subscription", sub.ID, "pr", prURL, "err", err)
		}
	}
	return firstErr
}

// evaluatePRSubscription reaches at most one conclusion per watch per
// observation: settled (the PR merged or closed), superseded (the watched
// commit is no longer the PR's head, so the watch can never conclude about
// it), fired (the first subscribed CI event the watched head reached), or
// still waiting. It never infers an outcome from checks that describe another
// commit.
func (m *Manager) evaluatePRSubscription(
	ctx context.Context,
	store prSubscriptionStore,
	sub domain.PRSubscription,
	o ports.SCMObservation,
	prURL, prLabel string,
	now time.Time,
) error {
	if sub.Status != domain.PRSubscriptionActive {
		return nil
	}
	if o.PR.Merged || o.PR.Closed {
		if _, err := store.ClosePRSubscription(ctx, sub.ID, domain.PRSubscriptionCanceled, "", prLabel+" settled before CI concluded; the watch closed.", now); err != nil {
			return err
		}
		return nil
	}
	watched := strings.ToLower(strings.TrimSpace(sub.HeadSHA))
	if watched == "" {
		return nil
	}
	ciHead := strings.ToLower(strings.TrimSpace(o.CI.HeadSHA))
	prHead := strings.ToLower(strings.TrimSpace(o.PR.HeadSHA))
	ci := domain.CIState(o.CI.Summary)
	switch {
	case ciHead == watched:
		// The check facts describe the watched commit; conclude from them even
		// if the PR's head has since moved on.
		return m.concludePRSubscription(ctx, store, sub, o, prURL, prLabel, ci, watched, now)
	case ciHead != "":
		// Check facts for another commit. They say nothing about the watched
		// one; only the PR moving past it closes the watch as superseded.
		if prHead == "" || prHead == watched {
			return nil
		}
		return m.supersedePRSubscription(ctx, store, sub, prURL, prLabel, prHead, watched, now)
	case prHead == watched:
		// No per-commit CI attribution; the aggregate summary is the current
		// head's, which is the watched one.
		return m.concludePRSubscription(ctx, store, sub, o, prURL, prLabel, ci, watched, now)
	case prHead != "":
		return m.supersedePRSubscription(ctx, store, sub, prURL, prLabel, prHead, watched, now)
	}
	return nil
}

// concludePRSubscription fires the watch when the watched head's CI reached an
// outcome a subscribed event waits for. Pending CI keeps it waiting, and a
// green run does not conclude a watch that only subscribed to failures.
func (m *Manager) concludePRSubscription(
	ctx context.Context,
	store prSubscriptionStore,
	sub domain.PRSubscription,
	o ports.SCMObservation,
	prURL, prLabel string,
	ci domain.CIState,
	watched string,
	now time.Time,
) error {
	// Any attributed observation that is not "no checks" proves the watched
	// head has checks, so the durable no-checks timer cannot carry across it —
	// whether the wake lands, is deferred behind a guard, or describes an
	// outcome nobody subscribed to. The grace measures an uninterrupted
	// no-checks run.
	clearNoChecks := func() error {
		if sub.Baseline.NoChecksHead == "" && sub.Baseline.NoChecksAt.IsZero() {
			return nil
		}
		sub.Baseline = domain.PRSubscriptionBaseline{}
		return store.UpdatePRSubscriptionBaseline(ctx, sub.ID, sub.Baseline)
	}
	var (
		event   domain.PRSubscriptionEvent
		summary string
	)
	switch ci {
	case domain.CIPending, domain.CIUnknown, "":
		if err := clearNoChecks(); err != nil {
			return err
		}
		return nil
	case domain.CIPassing:
		if err := clearNoChecks(); err != nil {
			return err
		}
		event, summary = domain.PREventCIPassed, formatWatchCIPassedSummary(prLabel, o)
	case domain.CIFailing:
		if err := clearNoChecks(); err != nil {
			return err
		}
		event, summary = domain.PREventCIFailed, formatWatchCIFailedSummary(prLabel, o)
	case domain.CINone:
		// The provider confirms the head has no checks. A fresh push can read
		// this way for a moment before checks register, so the conclusion waits
		// one grace period, remembered durably so a restart does not reset it.
		if sub.Baseline.NoChecksHead != watched || sub.Baseline.NoChecksAt.IsZero() {
			sub.Baseline.NoChecksHead = watched
			sub.Baseline.NoChecksAt = now
			if err := store.UpdatePRSubscriptionBaseline(ctx, sub.ID, sub.Baseline); err != nil {
				return err
			}
			return nil
		}
		if now.Sub(sub.Baseline.NoChecksAt) < domain.PRSubscriptionNoChecksGrace {
			return nil
		}
		event, summary = domain.PREventCIFinished, fmt.Sprintf("No CI checks ran on %s (commit %s).", prLabel, shortCommitSHA(watched))
	default:
		return nil
	}
	subscribed := domain.PRSubscriptionEvent("")
	for _, e := range sub.Events {
		if watchEventMatches(e, event) {
			subscribed = e
			break
		}
	}
	if subscribed == "" {
		// The outcome is one the watch did not ask for; it stays active rather
		// than conclude with an event nobody subscribed to.
		return nil
	}
	event = subscribed
	return m.firePRSubscription(ctx, store, sub, prURL, event, summary, watched, now)
}

// watchEventMatches reports whether a subscribed event fires for an observed
// outcome. A no-checks conclusion only carries ci_finished.
func watchEventMatches(subscribed, observed domain.PRSubscriptionEvent) bool {
	if observed == domain.PREventCIFinished {
		return subscribed == domain.PREventCIFinished
	}
	return subscribed == observed || subscribed == domain.PREventCIFinished
}

// supersedePRSubscription reports that the watched commit is no longer the
// PR's head, so the watch can never conclude about it, and closes the watch.
func (m *Manager) supersedePRSubscription(
	ctx context.Context,
	store prSubscriptionStore,
	sub domain.PRSubscription,
	prURL, prLabel, prHead, watched string,
	now time.Time,
) error {
	summary := fmt.Sprintf("%s now points to %s. The watched commit %s was superseded.", prLabel, shortCommitSHA(prHead), shortCommitSHA(watched))
	return m.firePRSubscription(ctx, store, sub, prURL, domain.PREventSuperseded, summary, watched, now)
}

// firePRSubscription delivers a watch wake once through the shared nudge
// contract and only then closes the watch as fired. A suppressed delivery
// leaves the watch active, so the next poll retries; a delivery whose
// signature was already seen (the close failed after a previous send) is
// accounted and closes the watch without sending again.
func (m *Manager) firePRSubscription(
	ctx context.Context,
	store prSubscriptionStore,
	sub domain.PRSubscription,
	prURL string,
	event domain.PRSubscriptionEvent,
	summary, watched string,
	now time.Time,
) error {
	key := "pr-watch:" + prURL + ":" + sub.ID
	sig := string(event) + ":" + watched
	msg := formatPRWatchMessage(sub, event, summary, prURL)
	outcome, err := m.sendOnce(ctx, sub.SessionID, prURL, key, sig, msg, 0, true)
	if err != nil {
		if outcome == sendOnceSuppressed && errors.Is(err, ports.ErrAgentAuthRequired) {
			// An expected refusal: a manual-only session sitting behind its
			// authorization gate (SuppressedStartupPending/
			// ErrAgentAuthRequired). The watch stays active and retries on a
			// later poll, and the observation continues with the other watches
			// and reactions. The guard itself stays in charge: no delivery,
			// no launch. A real guard failure (a store read error, a send
			// failure) is not an authorization refusal and stays loud.
			return nil
		}
		return err
	}
	if outcome != sendOnceAccounted {
		return nil
	}
	if _, err := store.ClosePRSubscription(ctx, sub.ID, domain.PRSubscriptionFired, event, summary, now); err != nil {
		return err
	}
	slog.Default().Info("lifecycle: PR watch fired", "session", sub.SessionID, "pr", prURL, "event", event, "subscription", sub.ID)
	return nil
}

// closePRSubscriptionsOnSettled cancels every active watch on a PR that
// merged or closed, on every path that reports the settled state — the
// observer poll and the API merge's synthetic observation alike. CI is moot
// for a settled PR, so this closes silently.
func (m *Manager) closePRSubscriptionsOnSettled(ctx context.Context, prURL, prLabel string) error {
	store, ok := m.store.(prSubscriptionStore)
	if !ok || prURL == "" {
		return nil
	}
	subs, err := store.ListActivePRSubscriptionsByPR(ctx, prURL)
	if err != nil {
		return err
	}
	now := m.clock().UTC()
	for _, sub := range subs {
		if _, err := store.ClosePRSubscription(ctx, sub.ID, domain.PRSubscriptionCanceled, "", prLabel+" settled; the watch closed.", now); err != nil {
			return err
		}
	}
	return nil
}

func formatPRWatchMessage(sub domain.PRSubscription, event domain.PRSubscriptionEvent, summary, prURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "PR watch fired (%s): %s", event, summary)
	if prURL != "" {
		b.WriteString("\nPR: ")
		b.WriteString(domain.SanitizeControlChars(prURL))
	}
	if note := strings.TrimSpace(sub.Note); note != "" {
		b.WriteString("\nYour note: ")
		b.WriteString(domain.SanitizeControlChars(note))
	}
	return b.String()
}

func formatWatchCIPassedSummary(prLabel string, o ports.SCMObservation) string {
	all := o.CI.Checks
	if len(all) == 0 {
		return "CI checks passed on " + prLabel + "."
	}
	for _, ch := range all {
		if domain.PRCheckStatus(ch.Status) != domain.PRCheckPassed {
			return "CI passed on " + prLabel + "."
		}
	}
	return fmt.Sprintf("All %d CI checks passed on %s.", len(all), prLabel)
}

func formatWatchCIFailedSummary(prLabel string, o ports.SCMObservation) string {
	failed := make([]string, 0, len(o.CI.FailedChecks))
	for _, ch := range o.CI.FailedChecks {
		if ch.Name != "" {
			failed = append(failed, domain.SanitizeControlChars(ch.Name))
		}
	}
	if len(failed) == 0 {
		return "CI checks failed on " + prLabel + "."
	}
	if len(failed) > 5 {
		return fmt.Sprintf("CI failed on %s: %s (+%d more).", prLabel, strings.Join(failed[:5], ", "), len(failed)-5)
	}
	return fmt.Sprintf("CI failed on %s: %s.", prLabel, strings.Join(failed, ", "))
}

func shortCommitSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
