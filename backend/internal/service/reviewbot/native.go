package reviewbot

import (
	"context"
	"encoding/json"
	"math"
	"regexp"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// Profile binds a harness and model to one configured AO account.
type Profile struct {
	Harness          domain.ReviewerHarness
	Model, AccountID string
}

var modelName = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$")

// Valid checks the harness, model identifier and explicit account selection.
func (p Profile) Valid() bool {
	return (p.Harness == domain.ReviewerCodex || p.Harness == domain.ReviewerClaudeCode) && modelName.MatchString(p.Model) && p.AccountID != ""
}

// Subscriptions provides account homes and current quota for subscription logins.
type Subscriptions interface {
	ReviewSubscription(context.Context, string, domain.AgentAccountProvider, string) (string, domain.AgentAccountLimits, error)
}

// Native adapts the shared AO review engine to the bot evidence contract.
type Native struct {
	Engine      *reviewcore.Engine
	Dir         string
	Accounts    Subscriptions
	Profiles    []Profile
	DeviceHomes map[domain.AgentAccountProvider]string
	Gate        ports.CodexOperationGate
	Runner      func(Profile, string) ports.BotSnapshotReviewer
}

func usable(l domain.AgentAccountLimits) bool {
	if len(l.Windows) == 0 || l.ExtraUsage != nil && l.ExtraUsage.Enabled {
		return false
	}
	for _, w := range l.Windows {
		if math.IsNaN(w.UsedPercent) || w.UsedPercent < 0 || w.UsedPercent >= 100 {
			return false
		}
	}
	return true
}

// Review selects an eligible subscription and validates its result against the supplied snapshot.
func (n Native) Review(ctx context.Context, j domain.StandaloneReview, snap bot.Snapshot, old []domain.ReviewFinding) (bot.Result, domain.ReviewerHarness, string, error) {
	var empty bot.Result
	if n.Engine == nil || n.Accounts == nil || n.Runner == nil || j.Run.SessionID != "" || j.Run.AutoInjectReview {
		return empty, "", "", ErrRunner
	}
	data, err := json.Marshal(struct {
		Snapshot bot.Snapshot
		Previous []domain.ReviewFinding
	}{snap, old})
	if err != nil || !bot.SafeInput(data) {
		return empty, "", "", bot.ErrIncomplete
	}
	for _, p := range n.Profiles {
		if !p.Valid() {
			return empty, "", "", ErrRunner
		}
		provider, _ := domain.AgentAccountProviderFor(domain.AgentHarness(p.Harness))
		release := func() {}
		if p.Harness == domain.ReviewerCodex {
			if n.Gate == nil {
				continue
			}
			release, err = n.Gate.AcquireShared(ctx)
			if err != nil {
				return empty, "", "", ErrRunner
			}
		}
		home, limits, err := n.Accounts.ReviewSubscription(ctx, p.AccountID, provider, n.DeviceHomes[provider])
		if err != nil || home == "" || !usable(limits) {
			release()
			continue
		}
		j.Run.Harness = p.Harness
		raw, err := n.Engine.ReviewBotSnapshot(ctx, n.Runner(p, home), n.Dir, j, string(data))
		release()
		if err != nil {
			return empty, p.Harness, p.Model, ErrRunner
		}
		result, err := bot.Validate(raw, snap)
		return result, p.Harness, p.Model, err
	}
	return empty, "", "", ErrQuota
}
