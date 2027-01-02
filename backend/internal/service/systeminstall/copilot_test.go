package systeminstall

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/copilot"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestCopilotLifecycleGuards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	ctx := context.Background()
	s := newTestService(runtime.GOOS)
	s.managedRoot = t.TempDir()
	s.sessions = sessionListerStub{sessions: []domain.SessionRecord{{ID: "live", Harness: domain.HarnessCopilot}}}
	if _, err := s.StartAgentOperation(ctx, TargetCopilot, "", AgentOperationUninstall, ""); !errors.Is(err, ErrHarnessActive) {
		t.Fatal(err)
	}
	s.sessions = sessionListerStub{}
	if _, err := s.StartAgentOperation(ctx, TargetCopilot, "", AgentOperationPin, "latest"); !errors.Is(err, ErrInstallMethod) {
		t.Fatal(err)
	}
	if _, err := s.StartAgentOperation(ctx, TargetCodex, "", AgentOperationUninstall, ""); !errors.Is(err, ErrInstallMethod) {
		t.Fatal(err)
	}
	if _, err := s.StartAgentOperation(ctx, TargetCopilot, "", AgentOperationPin, copilot.PinnedRelease); !errors.Is(err, ErrInstallOwner) {
		t.Fatal(err)
	}
	store := &releaseStoreStub{}
	s.releases = store
	dir := s.managedTargetDir(TargetCopilot)
	release := filepath.Join(dir, "versions", "v1")
	if err := os.MkdirAll(release, 0700); err != nil {
		t.Fatal(err)
	}
	record := managedRecord{Method: "official-installer", Version: copilot.PinnedRelease, CLI: "copilot", Dir: "v1", BinRel: "copilot"}
	if err := os.WriteFile(filepath.Join(release, "copilot"), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "managed.json"), mustJSON(record)); err != nil {
		t.Fatal(err)
	}
	if err := s.switchManagedCurrent(ctx, dir, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureManagedLauncher(TargetCopilot, record); err != nil {
		t.Fatal(err)
	}
	s.commands = commandRunnerFunc(func(_ context.Context, _ []string, out, _ io.Writer) error {
		_, err := io.WriteString(out, "1 /bin/init\n")
		return err
	})
	store.setInUse(domain.HarnessCopilot, "v1")
	if err := s.uninstallPinnedModule(ctx, TargetCopilot); !errors.Is(err, ErrHarnessActive) {
		t.Fatal(err)
	}
	store.setInUse(domain.HarnessCopilot)
	store.failSet = true
	if err := s.uninstallPinnedModule(ctx, TargetCopilot); err == nil {
		t.Fatal("missing database failure")
	}
	if _, err := os.Stat(filepath.Join(s.ManagedBinDir(), "copilot")); err != nil {
		t.Fatal(err)
	}
	store.failSet = false
	if err := s.uninstallPinnedModule(ctx, TargetCopilot); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(s.ManagedBinDir(), "copilot")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestCopilotExistingExternalCLIRefusesManagedTakeover(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(dir, "copilot"), []byte("#!/bin/sh\nexit 77\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := requireAbsentModule(context.Background(), TargetCopilot); !errors.Is(err, ErrInstallMethod) {
		t.Fatal(err)
	}
}
