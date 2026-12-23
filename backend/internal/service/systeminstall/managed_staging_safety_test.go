package systeminstall

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A failure to enumerate releases must never make the installer reuse or
// subsequently remove an existing active release directory.
func TestManagedUpdateDirectoryReadFailureKeepsActiveRelease(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires unprivileged Linux directory permissions")
	}
	f := newManagedCodexFixture(t, nil)
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline: %+v", job)
	}
	versions := filepath.Join(f.root, "codex", "versions")
	if err := os.Chmod(versions, 0300); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(versions, 0750); err != nil {
			t.Error(err)
		}
	}()
	if _, err := os.ReadDir(versions); err == nil {
		t.Skip("filesystem permits directory enumeration despite mode")
	}
	launcher := filepath.Join(f.root, "bin", "codex")
	if got := readFile(launcher); got != "1.1.0\n" {
		t.Fatalf("old version not readable: %q", got)
	}
	before := len(f.installs)
	job := f.update(t, "1.2.0")
	if job.Status != StatusFailed {
		t.Errorf("expected allocation failure, got %+v", job)
	}
	if len(f.installs) != before {
		t.Errorf("installer ran despite unreadable version directory")
	}
	if got := readFile(launcher); got != "1.1.0\n" {
		t.Errorf("active release changed or disappeared: %q", got)
	}
}

// Return a fixture with a candidate fully written but not returned from the
// installer, so staging is still active and activation cannot have started.
func pausedManagedStaging(t *testing.T) (*managedCodexFixture, func()) {
	t.Helper()
	f := newManagedCodexFixture(t, nil)
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline: %+v", job)
	}
	s := f.s
	runner := s.installCommands
	entered, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(finish) }) }
	t.Cleanup(func() { unblock(); s.workers.Wait() })
	s.installCommands = installCommandRunnerFunc(func(ctx context.Context, cmd ports.InstallCommand, stdout, stderr io.Writer) error {
		if err := runner.RunInstall(ctx, cmd, stdout, stderr); err != nil {
			return err
		}
		close(entered)
		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	s.mu.Lock()
	s.updateAdvisories = map[Target]UpdateAdvisory{TargetCodex: {AgentID: string(TargetCodex), Status: UpdateStatusBehindLatest, LatestVersion: "1.2.0", MaintenanceMethod: "npm", CheckedAt: time.Now()}}
	s.mu.Unlock()
	if _, err := s.StartAgentOperation(context.Background(), TargetCodex, "npm", AgentOperationUpdate, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("candidate did not reach staging")
	}
	return f, unblock
}

// Observe the cleanup gate while its first active-job read is held behind
// the service mutex. An active update should be rejected *before* taking
// the gate, so no unrelated reader loses its launch slot during staging.
func TestManagedCleanupDoesNotTakeLaunchGateDuringStaging(t *testing.T) {
	f, _ := pausedManagedStaging(t)
	s := f.s
	commands := s.commands
	seen := make(chan struct{})
	var once sync.Once
	s.commands = commandRunnerFunc(func(ctx context.Context, argv []string, out, stderr io.Writer) error {
		err := commands.Run(ctx, argv, out, stderr)
		if len(argv) > 0 && argv[0] == "ps" {
			once.Do(func() { close(seen) })
		}
		return err
	})
	done := make(chan struct{})
	s.mu.Lock()
	go func() { s.RemoveUnusedManagedReleases(context.Background()); close(done) }()
	observed := false
	select {
	case <-seen:
	case <-time.After(time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("cleanup never entered process inventory")
	}
	until := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(until) {
		if harnessHeld(s, domain.HarnessCodex) {
			observed = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.mu.Unlock()
	<-done
	if observed {
		t.Error("cleanup took the exclusive launch gate before checking the already active staging job")
	}
	if release, err := s.TryBeginHarnessUse(domain.HarnessCodex); err != nil {
		t.Fatal(err)
	} else {
		release()
	}
}

// Once activation is waiting for an existing reader, later readers must not
// barge ahead. They may wait for the bounded activation and then launch on
// the new release. Holding the first reader makes the ordering reproducible.
func TestManagedActivationDoesNotAdmitNewReadersAheadOfWriter(t *testing.T) {
	f, unblock := pausedManagedStaging(t)
	s := f.s
	first, err := s.TryBeginHarnessUse(domain.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if first != nil {
			first()
		}
	}()
	unblock()
	until := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		changing := s.changing[TargetCodex]
		s.mu.Unlock()
		if changing {
			break
		}
		if time.Now().After(until) {
			t.Fatal("activation never attempted gate")
		}
		time.Sleep(time.Millisecond)
	}
	type result struct {
		version string
		err     error
	}
	results := make(chan result, 8)
	for range 8 {
		go func() {
			release, err := s.TryBeginHarnessUse(domain.HarnessCodex)
			v := ""
			if err == nil {
				v = readFile(filepath.Join(f.root, "bin", "codex"))
				release()
			}
			results <- result{v, err}
		}()
	}
	early := 0
	select {
	case v := <-results:
		early++
		t.Errorf("new reader barged ahead of activation: version=%q error=%v", v.version, v.err)
	case <-time.After(120 * time.Millisecond):
	}
	first()
	first = nil
	s.workers.Wait()
	for i := early; i < 8; i++ {
		select {
		case v := <-results:
			if v.err != nil || v.version != "1.2.0\n" {
				t.Errorf("after activation: version=%q error=%v", v.version, v.err)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("waiting launch did not complete")
		}
	}
	if job, _ := s.Status(context.Background(), TargetCodex); job.Status != StatusSucceeded {
		t.Fatalf("activation: %+v", job)
	}
}
