package systeminstall

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestGrokArtifactMatrixAndChecksum(t *testing.T) {
	for _, osName := range []string{"darwin", "linux", "windows"} {
		for _, arch := range []string{"amd64", "arm64", "386"} {
			for pin := range grokDigests {
				url, digest := grokArtifact(osName, arch, pin)
				if (len(digest) == 64) != (osName != "windows" && arch != "386") || !strings.HasPrefix(url, "https://x.ai/cli/grok-"+pin+"-") {
					t.Fatal(url, digest)
				}
			}
		}
	}
	path := filepath.Join(t.TempDir(), "grok")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("fixture")))
	if err := writeVerifiedGrok(path, strings.NewReader("altered"), digest); err == nil {
		t.Fatal("checksum bypass")
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode()&0111 != 0 {
			t.Fatal("unverified file executable")
		}
	}
	if err := writeVerifiedGrok(path+"-ok", strings.NewReader("fixture"), digest); err != nil {
		t.Fatal(err)
	}
}

func TestGrokLifecycleGuards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	ctx := context.Background()
	s := newTestService(runtime.GOOS)
	s.managedRoot = t.TempDir()
	s.sessions = sessionListerStub{sessions: []domain.SessionRecord{{ID: "live", Harness: domain.HarnessGrok}}}
	if _, err := s.StartAgentOperation(ctx, TargetGrok, "", AgentOperationUninstall, ""); !errors.Is(err, ErrHarnessActive) {
		t.Fatal(err)
	}
	s.sessions = sessionListerStub{}
	if _, err := s.StartAgentOperation(ctx, TargetGrok, "", AgentOperationPin, "latest"); !errors.Is(err, ErrInstallMethod) {
		t.Fatal(err)
	}
	if _, err := s.StartAgentOperation(ctx, TargetCodex, "", AgentOperationUninstall, ""); !errors.Is(err, ErrInstallMethod) {
		t.Fatal(err)
	}
	if _, err := s.StartAgentOperation(ctx, TargetGrok, "", AgentOperationPin, grokPin); !errors.Is(err, ErrInstallOwner) {
		t.Fatal(err)
	}
	store := &releaseStoreStub{}
	s.releases = store
	dir := s.managedTargetDir(TargetGrok)
	release := filepath.Join(dir, "versions", "v1")
	if err := os.MkdirAll(release, 0700); err != nil {
		t.Fatal(err)
	}
	record := managedRecord{Method: "official-installer", Version: grokPin, CLI: "grok", Dir: "v1", BinRel: "grok"}
	if err := os.WriteFile(filepath.Join(release, "grok"), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "managed.json"), mustJSON(record)); err != nil {
		t.Fatal(err)
	}
	if err := s.switchManagedCurrent(ctx, dir, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureManagedLauncher(TargetGrok, record); err != nil {
		t.Fatal(err)
	}
	s.commands = commandRunnerFunc(func(_ context.Context, _ []string, out, _ io.Writer) error {
		_, err := io.WriteString(out, "1 /bin/init\n")
		return err
	})
	store.setInUse(domain.HarnessGrok, "v1")
	if err := s.uninstallGrok(ctx); !errors.Is(err, ErrHarnessActive) {
		t.Fatal(err)
	}
	store.setInUse(domain.HarnessGrok)
	store.failSet = true
	if err := s.uninstallGrok(ctx); err == nil {
		t.Fatal("missing database failure")
	}
	if _, err := os.Stat(filepath.Join(s.ManagedBinDir(), "grok")); err != nil {
		t.Fatal(err)
	}
	store.failSet = false
	if err := s.uninstallGrok(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(s.ManagedBinDir(), "grok")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

type grokTransportFunc func(*http.Request) (*http.Response, error)

func (f grokTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGrokTimeoutDoesNotHoldOtherHarnesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unsupported")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	if err := requireAbsentGrok(ctx); err != nil {
		t.Skip("Grok installed system-wide")
	}
	s := newTestService(runtime.GOOS)
	s.managedRoot = t.TempDir()
	s.installTimeout = 500 * time.Millisecond
	s.sessions = sessionListerStub{sessions: []domain.SessionRecord{{ID: "claude", Harness: domain.HarnessClaudeCode}, {ID: "codex", Harness: domain.HarnessCodex}}}
	started := make(chan string, 1)
	s.grokTransport = grokTransportFunc(func(req *http.Request) (*http.Response, error) {
		started <- req.URL.String()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	if _, err := s.StartAgent(ctx, TargetGrok, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case url := <-started:
		if !strings.HasPrefix(url, "https://x.ai/cli/grok-") {
			t.Fatal(url)
		}
	case <-time.After(time.Second):
		t.Fatal("installer did not start")
	}
	if _, err := s.StartAgent(ctx, TargetGrok, ""); !errors.Is(err, ErrInstallActive) {
		t.Fatal(err)
	}
	for _, h := range []domain.AgentHarness{domain.HarnessClaudeCode, domain.HarnessCodex} {
		release, err := s.TryBeginHarnessUse(h)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	waitForStatus(t, s, TargetGrok, StatusFailed)
	if _, err := os.Lstat(filepath.Join(s.ManagedBinDir(), "grok")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
