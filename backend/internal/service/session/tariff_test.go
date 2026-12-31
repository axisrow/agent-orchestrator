package session

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/tariff"
)

func TestSpawnTariff(t *testing.T) {
	st := newFakeStore()
	st.projects["mer"] = domain.ProjectRecord{ID: "mer"}
	cmd := &fakeCommander{}
	var log bytes.Buffer
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	key := tariff.Scope{Provider: "fixture", Account: "owner", Plan: "monthly", Model: "model"}
	svc := NewWithDeps(Deps{Manager: cmd, Store: st, Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&log, nil)), SpawnTariff: func(context.Context, ports.SpawnConfig, domain.ProjectRecord) tariff.Snapshot {
		return tariff.Snapshot{Scope: key, QuotaAvailable: true, QuotaValidUntil: now.Add(24 * time.Hour), Windows: map[tariff.Scope]tariff.Window{key: {Zone: time.UTC, StartMinute: 840, EndMinute: 1080}}}
	}})
	cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex}
	for range 2 {
		_, _, _, err := svc.Spawn(context.Background(), cfg)
		e := refusal(err)
		if e == nil || e.Details["reason"] != "tariff_window" || e.Details["nextEligible"] != now.Add(4*time.Hour) {
			t.Fatalf("unexpected denial: %+v", e)
		}
	}
	if cmd.spawnCalls != 0 || strings.Count(log.String(), "spawn admission denied") != 1 {
		t.Fatalf("calls=%d log=%s", cmd.spawnCalls, log.String())
	}
	now = now.Add(4 * time.Hour)
	if _, _, _, err := svc.Spawn(context.Background(), cfg); err != nil || cmd.spawnCalls != 1 {
		t.Fatalf("calls=%d err=%v", cmd.spawnCalls, err)
	}
}
