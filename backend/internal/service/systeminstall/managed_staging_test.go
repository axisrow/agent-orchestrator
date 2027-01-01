package systeminstall

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A managed update does not replace the old executable during download. New
// launches should keep using that release until the candidate is verified and
// committed. The cleanup job must not remove the in-flight staged release.
func TestManagedUpdateAllowsLaunchDuringStaging(t *testing.T) {
	f := newManagedCodexFixture(t, nil)
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline managed release: %+v", job)
	}
	s := f.s
	s.harnessUseWaitLimit = 100 * time.Millisecond
	runner := s.installCommands
	staged, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(finish) }) }
	defer func() { unblock(); s.workers.Wait() }()
	s.installCommands = installCommandRunnerFunc(func(ctx context.Context, cmd ports.InstallCommand, stdout, stderr io.Writer) error {
		if err := runner.RunInstall(ctx, cmd, stdout, stderr); err != nil {
			return err
		}
		close(staged)
		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	s.mu.Lock()
	s.updateAdvisories = map[Target]UpdateAdvisory{TargetCodex: {
		AgentID: string(TargetCodex), Status: UpdateStatusBehindLatest, LatestVersion: "1.2.0",
		MaintenanceMethod: "npm", CheckedAt: time.Now(),
	}}
	s.mu.Unlock()
	if _, err := s.StartAgentOperation(context.Background(), TargetCodex, "npm", AgentOperationUpdate, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-staged:
	case <-time.After(5 * time.Second):
		t.Fatal("candidate did not reach staged install")
	}
	launcher := filepath.Join(f.root, "bin", "codex")
	if release, err := s.TryBeginHarnessUse(domain.HarnessCodex); err != nil {
		t.Errorf("launch refused while candidate was still staging: %v", err)
	} else {
		if got := readFile(launcher); got != "1.1.0\n" {
			t.Errorf("launch read %q, want old version 1.1.0", got)
		}
		release()
	}
	s.RemoveUnusedManagedReleases(context.Background())
	stagedBin := filepath.Join(f.root, "codex", "versions", "v2", "bin", "codex")
	if _, err := os.Stat(stagedBin); err != nil {
		t.Errorf("cleanup removed staged candidate: %v", err)
	}
	if _, err := s.StartAgentOperation(context.Background(), TargetCodex, "npm", AgentOperationUpdate, ""); !errors.Is(err, ErrInstallActive) {
		t.Errorf("second update should be rejected while staging: %v", err)
	}
	// Keep a real launch read-lock while the candidate finishes staging. The
	// switch must wait even though launches were allowed during the download.
	launchRelease, err := s.TryBeginHarnessUse(domain.HarnessCodex)
	if err != nil {
		t.Fatalf("second launch cannot start during staging: %v", err)
	}
	defer func() {
		if launchRelease != nil {
			launchRelease()
		}
	}()
	unblock()
	activationDeadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		activating := s.changing[TargetCodex]
		s.mu.Unlock()
		if activating {
			break
		}
		if time.Now().After(activationDeadline) {
			t.Fatal("activation never tried to acquire the launch gate")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := readFile(launcher); got != "1.1.0\n" {
		t.Errorf("activation changed launcher while a launch held the gate: %q", got)
	}
	launchRelease()
	launchRelease = nil
	s.workers.Wait()
	if job, _ := s.Status(context.Background(), TargetCodex); job.Status != StatusSucceeded {
		t.Fatalf("candidate update: %+v", job)
	}
	release, err := s.TryBeginHarnessUse(domain.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := readFile(launcher); got != "1.2.0\n" {
		t.Fatalf("launch after update read %q, want new version 1.2.0", got)
	}
}

// A partially written candidate must never become launchable. This differs
// from an installer failure before any bytes have reached disk.
func TestManagedUpdateInterruptedStagingKeepsOldRelease(t *testing.T) {
	f := newManagedCodexFixture(t, nil)
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline managed release: %+v", job)
	}
	runner := f.s.installCommands
	f.s.installCommands = installCommandRunnerFunc(func(ctx context.Context, cmd ports.InstallCommand, stdout, stderr io.Writer) error {
		if err := runner.RunInstall(ctx, cmd, stdout, stderr); err != nil {
			return err
		}
		// The fake installer has written candidate files, then its download fails.
		return io.ErrUnexpectedEOF
	})
	if job := f.update(t, "1.2.0"); job.Status != StatusFailed {
		t.Fatalf("interrupted candidate must fail: %+v", job)
	}
	if _, err := os.Stat(filepath.Join(f.root, "codex", "versions", "v2")); !os.IsNotExist(err) {
		t.Fatalf("incomplete candidate not removed: %v", err)
	}
	release, err := f.s.TryBeginHarnessUse(domain.HarnessCodex)
	if err != nil {
		t.Fatalf("old version not launchable after interrupted staging: %v", err)
	}
	if got := readFile(filepath.Join(f.root, "bin", "codex")); got != "1.1.0\n" {
		release()
		t.Fatalf("interrupted candidate selected: %q", got)
	}
	release()
	f.s.installCommands = runner
	if job := f.update(t, "1.2.0"); job.Status != StatusSucceeded {
		t.Fatalf("verified retry: %+v", job)
	}
	if got := readFile(filepath.Join(f.root, "bin", "codex")); got != "1.2.0\n" {
		t.Fatalf("verified retry did not select candidate: %q", got)
	}
}

// A remembered version from an errored probe cannot justify launching new
// agents during staging; an unsettled switch cannot justify it either.
func TestManagedStagingRequiresVerifiedSettledBaseline(t *testing.T) {
	f := newManagedCodexFixture(t, nil)
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline managed release: %+v", job)
	}
	launcher := filepath.Join(f.root, "bin", "codex")
	baseline := &installedBaseline{path: launcher, version: "1.1.0", verified: true}
	if !f.s.canStageAlongsideManagedRelease(TargetCodex, baseline) {
		t.Fatal("settled managed baseline rejected")
	}
	baseline.verified = false
	if f.s.canStageAlongsideManagedRelease(TargetCodex, baseline) {
		t.Fatal("unverified baseline admitted")
	}
	baseline.verified = true
	marker := filepath.Join(f.root, "codex", unsettledMarker)
	if err := os.WriteFile(marker, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f.s.canStageAlongsideManagedRelease(TargetCodex, baseline) {
		t.Fatal("unsettled baseline admitted")
	}
}

// A failed staging worker has released the launch gate. Its job must remain
// reserved until the terminal record is durable, or a late write can erase a
// newly started operation from recovery's latest-job row.
func TestManagedStagingFailureReservesJobUntilPersisted(t *testing.T) {
	f := newManagedCodexFixture(t, nil)
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline managed release: %+v", job)
	}
	s := f.s
	store := newInstallJobStoreFake()
	entered, finish := make(chan struct{}), make(chan struct{})
	var once, unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(finish) }) }
	defer func() { unblock(); s.workers.Wait() }()
	store.upsert = func(ctx context.Context, record ports.AgentInstallJobRecord) error {
		block := false
		if record.Status == string(StatusFailed) {
			once.Do(func() { block = true; close(entered) })
		}
		if block {
			select {
			case <-finish:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		store.records[record.Target] = record
		store.history = append(store.history, record)
		return nil
	}
	s.jobStore = store
	runner := s.installCommands
	s.installCommands = installCommandRunnerFunc(func(ctx context.Context, cmd ports.InstallCommand, stdout, stderr io.Writer) error {
		if err := runner.RunInstall(ctx, cmd, stdout, stderr); err != nil {
			return err
		}
		return io.ErrUnexpectedEOF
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
		t.Fatal("terminal write was not reached")
	}
	release, err := s.TryBeginHarnessUse(domain.HarnessCodex)
	if err != nil {
		t.Fatalf("ordinary launch blocked while terminal write pending: %v", err)
	}
	if got := readFile(filepath.Join(f.root, "bin", "codex")); got != "1.1.0\n" {
		release()
		t.Fatalf("launch did not see old release: %q", got)
	}
	release()
	if _, err := s.StartAgentOperation(context.Background(), TargetCodex, "npm", AgentOperationUpdate, ""); !errors.Is(err, ErrInstallActive) {
		t.Fatalf("second operation admitted before failed job persisted: %v", err)
	}
	if status, _ := s.Status(context.Background(), TargetCodex); !activeStatus(status.Status) {
		t.Fatalf("terminal status exposed before durability: %q", status.Status)
	}
	unblock()
	s.workers.Wait()
	if record, ok, _ := store.GetAgentInstallJob(context.Background(), string(TargetCodex)); !ok || record.Status != string(StatusFailed) {
		t.Fatalf("expected failed durable record: %+v", record)
	}
	s.installCommands = runner
	if job := f.update(t, "1.2.0"); job.Status != StatusSucceeded {
		t.Fatalf("retry after durability: %+v", job)
	}
	if record, ok, _ := store.GetAgentInstallJob(context.Background(), string(TargetCodex)); !ok || record.Status != string(StatusSucceeded) {
		t.Fatalf("retry did not retain its durable record: %+v", record)
	}
}

func TestManagedUpdateJournalFullBeforeActivation(t *testing.T) {
	f := newManagedCodexFixture(t, []domain.SessionRecord{{ID: "codex-1", Harness: domain.HarnessCodex}})
	s := f.s
	s.goos = "linux"
	if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
		t.Fatalf("baseline managed release: %+v", job)
	}
	// The initial reservation succeeds, but the next journal write fails.
	// Keep the volume usable for the failure report and an explicit retry.
	store := newInstallJobStoreFake()
	writes := 0
	var rejected ports.AgentInstallJobRecord
	s.harnessUseWaitLimit = 100 * time.Millisecond
	s.jobStore = &installJobStoreFake{upsert: func(ctx context.Context, r ports.AgentInstallJobRecord) error {
		writes++
		if writes == 2 {
			rejected = r
			if release, err := s.TryBeginHarnessUse(domain.HarnessCodex); err != nil {
				t.Errorf("launch blocked during journal write: %v", err)
			} else {
				release()
			}
			return syscall.ENOSPC
		}
		return store.UpsertAgentInstallJob(ctx, r)
	}}
	job := f.update(t, "1.2.0")
	launcher := filepath.Join(f.root, "bin", "codex")
	if got := readFile(launcher); got != "1.1.0\n" {
		t.Fatalf("launcher after journal failure = %q, want old version", got)
	}
	if job.Status != StatusFailed || !strings.Contains(job.Output, syscall.ENOSPC.Error()) || !strings.Contains(job.Error, "journal") {
		t.Fatalf("missing journal failure: %+v", job)
	}
	if rejected.Status != string(StatusInstalling) || !strings.Contains(rejected.Output, "1.1.0") || !strings.Contains(rejected.Output, "1.2.0") {
		t.Fatalf("missing staged versions: %+v", rejected)
	}
	if record, ok := s.readManagedRecord(TargetCodex); !ok || record.Dir != "v1" || f.releases.current[domain.HarnessCodex] != "v1" {
		t.Fatalf("changed release: %+v, db=%v", record, f.releases.current)
	}
	if _, err := os.Stat(filepath.Join(f.root, "codex", "versions", "v2")); !os.IsNotExist(err) {
		t.Fatalf("staging cleanup: %v", err)
	}
	if release, err := s.TryBeginHarnessUse(domain.HarnessCodex); err != nil {
		t.Fatal(err)
	} else {
		release()
	}
	if record, ok, _ := store.GetAgentInstallJob(t.Context(), string(TargetCodex)); !ok || record.Status != string(StatusFailed) {
		t.Fatalf("failure report not persisted: %+v", record)
	}
	s.jobStore = store
	if retry := f.update(t, "1.2.0"); retry.Status != StatusSucceeded || readFile(launcher) != "1.2.0\n" {
		t.Fatalf("retry after storage recovery: %+v", retry)
	}
}

func TestManagedCandidateVerificationFailureKeepsOldRelease(t *testing.T) {
	for _, failure := range []string{"journal", "verifier", "wrong version", "unexpected newer version"} {
		t.Run(failure, func(t *testing.T) {
			f := newManagedCodexFixture(t, nil)
			s := f.s
			s.goos = "linux"
			if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
				t.Fatal(job)
			}
			store := newInstallJobStoreFake()
			s.jobStore = store
			if failure == "journal" {
				store.upsertErrForStatus = map[string]error{string(StatusVerifying): syscall.ENOSPC}
			}
			verify := s.verifier
			s.verifier = harnessVerifierFunc(func(ctx context.Context, target Target) (VerifyResult, error) {
				result, err := verify.Verify(ctx, target)
				if result.Output == "codex 1.2.0" {
					switch failure {
					case "verifier":
						return result, errors.New("candidate rejected")
					case "wrong version":
						result.Output = "codex 1.0.0"
					case "unexpected newer version":
						result.Output = "codex 1.3.0"
					}
				}
				return result, err
			})
			job := f.update(t, "1.2.0")
			if job.Status != StatusFailed {
				t.Fatalf("expected failure: %+v", job)
			}
			release, err := s.TryBeginHarnessUse(domain.HarnessCodex)
			if err != nil {
				t.Fatal(err)
			}
			result, err := verify.Verify(t.Context(), TargetCodex)
			release()
			record, ok := s.readManagedRecord(TargetCodex)
			if err != nil || result.Output != "codex 1.1.0" || !ok || record.Dir != "v1" || record.Version != "1.1.0" || f.releases.current[domain.HarnessCodex] != "v1" {
				t.Fatalf("failed update left launcher=%q record=%+v db=%v err=%v", result.Output, record, f.releases.current, err)
			}
			s.verifier = verify
			store.upsertErrForStatus = nil
			if retry := f.update(t, "1.2.0"); retry.Status != StatusSucceeded {
				t.Fatal(retry)
			}
		})
	}
}

// A policy-only activation hook (as used by Grok installation/pinning) is
// independent of the verified-update journal hook. Only the latter should
// verify the provisional launcher before publishing the managed record.
func TestManagedActivationPolicyDoesNotEnableStagedVerification(t *testing.T) {
	for _, allow := range []bool{false, true} {
		f := newManagedCodexFixture(t, nil)
		s := f.s
		if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
			t.Fatal(job)
		}
		policyCalls, verifyCalls := 0, 0
		verify := s.verifier
		s.verifier = harnessVerifierFunc(func(ctx context.Context, target Target) (VerifyResult, error) {
			verifyCalls++
			if record, ok := s.readManagedRecord(target); !ok || record.Version != "1.2.0" {
				t.Fatalf("policy-only installation verified before publication: %+v", record)
			}
			return verify.Verify(ctx, target)
		})
		plan := Plan{
			Target: TargetCodex, Method: "npm", Package: "@openai/codex",
			managed: true, managedPin: "1.2.0",
			beforeManagedActivation: func(context.Context) error {
				policyCalls++
				if !allow {
					return errors.New("ownership changed")
				}
				return nil
			},
		}
		job := &Job{Target: TargetCodex, Status: StatusInstalling}
		baseline := &installedBaseline{path: filepath.Join(f.root, "bin", "codex"), version: "1.1.0", expected: "1.2.0", scheme: versionSemver}
		s.runAgentOperation(t.Context(), plan, AgentOperationUpdate, job, baseline)
		if policyCalls != 1 {
			t.Fatalf("policy calls = %d, want 1: %+v", policyCalls, job)
		}
		if allow {
			if job.Status != StatusSucceeded || verifyCalls != 1 ||
				readFile(filepath.Join(f.root, "bin", "codex")) != "1.2.0\n" {
				t.Fatalf("policy-only install = %+v, verifier calls = %d", job, verifyCalls)
			}
		} else if job.Status != StatusFailed || verifyCalls != 0 ||
			!strings.Contains(job.Error, "ownership changed") {
			t.Fatalf("refused install = %+v, verifier calls = %d", job, verifyCalls)
		}
	}
}

func TestManagedCodexStagedSandbox(t *testing.T) {
	for _, outcome := range []string{"namespace denied", "no evidence", "write allowed", "read only"} {
		t.Run(outcome, func(t *testing.T) {
			f := newManagedCodexFixture(t, []domain.SessionRecord{{ID: "existing", Harness: domain.HarnessCodex}})
			f.s.goos = "linux"
			if job := f.update(t, "1.1.0"); job.Status != StatusSucceeded {
				t.Fatal(job)
			}
			runner := f.s.installCommands
			probes := 0
			var probeDir string
			f.s.installCommands = installCommandRunnerFunc(func(ctx context.Context, cmd ports.InstallCommand, stdout, stderr io.Writer) error {
				if cmd.Argv[1] != "sandbox" {
					return runner.RunInstall(ctx, cmd, stdout, stderr)
				}
				probes++
				probeDir = cmd.Dir
				if !cmd.Isolated || len(cmd.Argv) != 9 || cmd.Argv[0] != filepath.Join(f.root, "codex", "versions", "v2", "bin", "codex") || strings.Join(cmd.Argv[1:7], " ") != "sandbox -P :read-only --include-managed-config -- /bin/sh" {
					t.Errorf("unexpected probe: %v", cmd.Argv)
				}
				if got := readFile(filepath.Join(f.root, "bin", "codex")); got != "1.1.0\n" {
					t.Errorf("premature switch: %q", got)
				}
				evidence := readFile(filepath.Join(cmd.Dir, "check"))
				switch outcome {
				case "namespace denied":
					return errors.New("bwrap: No permissions to create new namespace")
				case "no evidence":
					return nil
				case "write allowed":
					if err := os.WriteFile(filepath.Join(cmd.Dir, "check"), []byte("modified"), 0600); err != nil {
						t.Error(err)
					}
				}
				_, err := io.WriteString(stdout, evidence)
				return err
			})
			job := f.update(t, "1.2.0")
			if probes != 1 {
				t.Fatalf("got %d probes, job %s, current %s", probes, job.Status, f.releases.current[domain.HarnessCodex])
			}
			if _, err := os.Lstat(probeDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected sandbox probe directory %q to be removed, got %v", probeDir, err)
			}
			if outcome == "read only" {
				if job.Status != StatusSucceeded || f.releases.current[domain.HarnessCodex] != "v2" {
					t.Fatal(job)
				}
				return
			}
			if job.Status != StatusFailed || !strings.Contains(job.Error, "sandbox") || f.releases.current[domain.HarnessCodex] != "v1" || readFile(filepath.Join(f.root, "bin", "codex")) != "1.1.0\n" {
				t.Fatalf("unsafe activation: %+v", job)
			}
			if release, err := f.s.TryBeginHarnessUse(domain.HarnessCodex); err != nil {
				t.Fatal(err)
			} else {
				release()
			}
		})
	}
}
