package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	claude "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewer/subscription"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewgateway"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	svc "github.com/aoagents/agent-orchestrator/backend/internal/service/reviewbot"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type botSettings struct {
	svc.Config
	Gateway  reviewgateway.Config
	Profiles []svc.Profile
	Origins  []svc.Origin
}

func readBotSettings(path string) (botSettings, error) {
	var c botSettings
	if !filepath.IsAbs(path) {
		return c, svc.ErrDisabled
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Size() > 256<<10 {
		return c, svc.ErrDisabled
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, svc.ErrDisabled
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF || !c.Scope.Valid() || len(c.Profiles) == 0 || len(c.Profiles) > 8 {
		return c, svc.ErrDisabled
	}
	for _, p := range c.Profiles {
		if !p.Valid() {
			return c, svc.ErrDisabled
		}
	}
	return c, nil
}

func startReviewBot(ctx context.Context, dataDir, codexHome string, accounts svc.Subscriptions, gate ports.CodexOperationGate, service reviewsvc.Manager, store *sqlite.Store, manager sessionLifecycle, lcm *lifecycle.Manager, log *slog.Logger) {
	path := os.Getenv("AO_REVIEW_BOT_CONFIG")
	if path == "" {
		return
	}
	reviews, ok := service.(*reviewsvc.Service)
	if !ok {
		log.Error("review bot unavailable")
		return
	}
	fail := func() {
		// Reserve the opted-in URL even when the gateway cannot be initialized.
		_, _ = reviews.AttachBot(svc.Config{}, store, nil, svc.Native{}, nil)
		log.Error("review bot disabled by invalid configuration")
	}
	c, err := readBotSettings(path)
	if err != nil {
		fail()
		return
	}
	lcm.SetIndependentReviewBot(c.Scope.Repository, c.Scope.Login)
	gateway, err := reviewgateway.New(c.Gateway)
	if err != nil {
		fail()
		return
	}
	claudeHome := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if claudeHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			claudeHome = filepath.Join(home, ".claude")
		}
	}
	native := svc.Native{Dir: dataDir, Accounts: accounts, Profiles: c.Profiles, Gate: gate,
		DeviceHomes: map[domain.AgentAccountProvider]string{domain.AgentAccountProviderCodex: codexHome, domain.AgentAccountProviderClaude: claudeHome},
		Runner: func(p svc.Profile, home string) ports.BotSnapshotReviewer {
			bin := claude.New().ResolveBinary
			if p.Harness == domain.ReviewerCodex {
				bin = codex.New().ResolveBinary
			}
			return subscription.Snapshot{Home: home, Harness: p.Harness, Model: p.Model, Binary: bin}
		}}
	sender, _ := manager.(svc.Messenger)
	x := svc.LocalExecutor{Scope: c.Scope, Origins: c.Origins, Store: store, Sender: sender}
	b, err := reviews.AttachBot(c.Config, store, gateway, native, x)
	if err != nil {
		fail()
		return
	}
	go b.Run(ctx)
}
