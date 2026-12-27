package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewgateway"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	svc "github.com/aoagents/agent-orchestrator/backend/internal/service/reviewbot"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type botSettings struct {
	svc.Config
	Gateway reviewgateway.Config
	Origins []svc.Origin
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
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF || !c.Scope.Valid() {
		return c, svc.ErrDisabled
	}
	return c, nil
}

func startReviewBot(ctx context.Context, service reviewsvc.Manager, store *sqlite.Store, manager sessionLifecycle, lcm *lifecycle.Manager, log *slog.Logger) {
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
		_, _ = reviews.AttachBot(svc.Config{}, store, nil, nil)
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
	sender, _ := manager.(svc.Messenger)
	x := svc.LocalExecutor{Scope: c.Scope, Origins: c.Origins, Store: store, Sender: sender}
	b, err := reviews.AttachBot(c.Config, store, gateway, x)
	if err != nil {
		fail()
		return
	}
	go b.Run(ctx)
}
