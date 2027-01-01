package session

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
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
	svc := NewWithDeps(Deps{Manager: cmd, Store: st, Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&log, nil)), SpawnTariff: func(context.Context, domain.SessionID, ports.SpawnConfig, domain.ProjectRecord) tariff.Snapshot {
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

type tariffAccounts struct {
	ports.AgentAccountStore
	bound string
}

func (a *tariffAccounts) GetSessionAgentAccount(_ context.Context, id domain.SessionID, provider domain.AgentAccountProvider) (string, bool, error) {
	return a.bound, id == "held" && provider == domain.AgentAccountProviderCodex && a.bound != "", nil
}

func TestTariffRelaunch(t *testing.T) {
	st := newFakeStore()
	st.projects["mer"] = domain.ProjectRecord{ID: "mer"}
	rec := domain.SessionRecord{ID: "held", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex}
	rec.Metadata.Model = "model"
	st.sessions[rec.ID] = rec
	cmd := &fakeCommander{restoreErr: errors.New("manager reached")}
	now := time.Date(2026, 12, 31, 6, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	accounts := &tariffAccounts{bound: "device-codex"}
	policy := filepath.Join(dir, "tariff.json")
	const config = `{"Version":"test-1","Scope":{"Provider":"codex","Account":"device-codex","Plan":"monthly","Model":"model"},
 "Zone":"Asia/Shanghai","StartMinute":840,"EndMinute":1080,"QuotaAvailable":true,"QuotaValidUntil":"2027-01-01T00:00:00Z"}`
	if err := os.WriteFile(policy, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := NewWithDeps(Deps{Manager: cmd, Store: st, DataDir: dir, Clock: func() time.Time { return now }, SpawnTariff: FileTariff(dir, accounts)})
	cfg := ports.SpawnConfig{ProjectID: rec.ProjectID, Kind: rec.Kind, Harness: rec.Harness, AgentAccountID: accounts.bound, AgentConfig: ports.AgentConfig{Model: rec.Metadata.Model}}
	ctx := context.Background()
	for range 2 {
		_, _, _, spawnErr := svc.Spawn(ctx, cfg)
		_, resumeErr := svc.ResumeAgent(ctx, rec.ID)
		_, restoreErr := svc.Restore(ctx, rec.ID)
		for _, err := range []error{spawnErr, resumeErr, restoreErr} {
			e := refusal(err)
			if e == nil || e.Details["reason"] != "tariff_window" || e.Details["nextEligible"] != now.Add(4*time.Hour) {
				t.Fatalf("expected hold, got %v", err)
			}
		}
	}
	if len(cmd.resumed) != 0 || cmd.spawnCalls != 0 {
		t.Fatal("launch dispatched during hold")
	}
	data, err := os.ReadFile(filepath.Join(dir, "tariff-denials.jsonl"))
	if err != nil || bytes.Count(data, []byte("tariff_window")) != 3 || !bytes.Contains(data, []byte("held")) || !bytes.Contains(data, []byte("test-1")) {
		t.Fatalf("journal %s: %v", data, err)
	}
	now = now.Add(4 * time.Hour)
	_, _ = svc.ResumeAgent(ctx, rec.ID)
	if _, _, _, err := svc.Spawn(ctx, cfg); err != nil || len(cmd.resumed) != 1 || cmd.spawnCalls != 1 {
		t.Fatalf("launch at reopening: %v", err)
	}
	accounts.bound = ""
	_, err = svc.ResumeAgent(ctx, rec.ID)
	if e := refusal(err); e == nil || e.Details["reason"] != "invalid_policy" || len(cmd.resumed) != 1 {
		t.Fatalf("unbound resume: %v", err)
	}
	for _, account := range []string{"", "another"} {
		cfg.AgentAccountID = account
		_, _, _, err = svc.Spawn(ctx, cfg)
		if e := refusal(err); e == nil || e.Details["reason"] != "invalid_policy" || cmd.spawnCalls != 1 {
			t.Fatalf("fallback for %q: %v", account, err)
		}
	}
	cfg.AgentAccountID = "device-codex"
	if err := os.WriteFile(policy, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = svc.Spawn(ctx, cfg)
	if e := refusal(err); e == nil || e.Details["reason"] != "invalid_policy" || cmd.spawnCalls != 1 {
		t.Fatalf("bad policy: %v", err)
	}
}

func TestTariffJournalFailureStillDeniesAndRetries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tariff-denials.jsonl")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := &fakeCommander{}
	svc := NewWithDeps(Deps{Manager: cmd, Store: newFakeStore(), DataDir: dir, SpawnTariff: FileTariff(dir, &tariffAccounts{})})
	cfg := ports.SpawnConfig{Kind: domain.KindWorker, Harness: domain.HarnessCodex}
	_, _, _, err := svc.Spawn(t.Context(), cfg)
	if e := refusal(err); e == nil || e.Details["recordFailed"] != true || e.Details["reason"] != "invalid_policy" {
		t.Fatalf("missing policy with unavailable journal: %v", err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = svc.Spawn(t.Context(), cfg)
	data, readErr := os.ReadFile(path)
	if e := refusal(err); e == nil || e.Details["recordFailed"] != nil || cmd.spawnCalls != 0 || readErr != nil || !bytes.Contains(data, []byte("invalid_policy")) {
		t.Fatalf("journal retry: %v, %v, %s", err, readErr, data)
	}
}
