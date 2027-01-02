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
	"regexp"
	"runtime"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/grok"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Pinned from the stable channel and artifact paths in https://x.ai/cli/install.sh.
// Never execute a floating installer or accept an artifact URL from a client.
const grokPin = "1.0.116"

var managedGrokVersion = regexp.MustCompile(`^v\d+$`)

var grokDigests = map[string]map[string]string{
	"1.0.115": {
		"linux-x86_64":  "fe2545711127d4f8690e849dd33afc606c91275ac89726709103039377332b72",
		"linux-aarch64": "e2b704f35df1d954b0eeb7561d6c0aa7ca039d3f0afa4220ab4d1acc88cf387b",
		"macos-x86_64":  "9ec0bc7c4183b19f6f8f14c0fe07bd0700b2933e1a4ba53e85a105c84c6c09e0",
		"macos-aarch64": "e9d00b26f9578cbc39be9bbae6431c32b97b867556b1a8b64152fe40b14afeeb",
	},
	grokPin: {
		"linux-x86_64":  "96b7d436d7405eb8b4da5ad5fd9f97c900b8d63175682aa41db119a5ec1c29c0",
		"linux-aarch64": "a6ca2d0d93579b4f035037e791e0c2079929a4c905ce61a6fe037ce82636f07c",
		"macos-x86_64":  "c45c677101be90cc6880560342a3bd8de07d7b4672ca94e06f07e08665d8c946",
		"macos-aarch64": "f9a61bb280d4f9995055986ff31d7f802fd4877d65fd4082e12a98c87d6e080f",
	},
}

func grokArtifact(goos, arch, pin string) (string, string) {
	platform := map[string]string{"darwin": "macos", "linux": "linux"}[goos] + "-" + map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[arch]
	return "https://x.ai/cli/grok-" + pin + "-" + platform, grokDigests[pin][platform]
}

func (s requestPlanner) grokPlan(operation AgentOperation) Plan {
	plan := s.grokPinPlan(grokPin)
	if operation != AgentOperationInstall {
		plan.Unsupported = true
		plan.Reason = "Use ao agent install grok --pin VERSION for a verified managed release."
	}
	return plan
}

func (s requestPlanner) grokPinPlan(pin string) Plan {
	url, digest := grokArtifact(s.goos, runtime.GOARCH, pin)
	plan := Plan{
		Target: TargetGrok, Method: "official-installer", DocsURL: agentDocumentationURLs[TargetGrok],
		Notice:              "Grok Build " + pin + " (SHA-256 required). Sign in separately with grok login.",
		ExpectedDestination: s.ManagedBinDir(), Command: []string{"SHA-256", digest, url}, managed: true, managedPin: pin,
	}
	if digest == "" || s.managedRoot == "" {
		plan.Unsupported = true
		plan.Reason = "Only a new managed Grok Build install on macOS or Linux (arm64 or amd64) is supported."
	}
	return plan
}

func requireAbsentGrok(ctx context.Context) error {
	_, err := grok.ResolveGrokBinary(ctx)
	if errors.Is(err, ports.ErrAgentBinaryNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: Grok already exists. Refresh the catalog to use the existing channel", ErrInstallMethod)
}

func (s *Service) stageGrok(ctx context.Context, dir, pin string, out io.Writer) error {
	url, digest := grokArtifact(s.goos, runtime.GOARCH, pin)
	if digest == "" || s.goos != runtime.GOOS {
		return ErrInstallMethod
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	client := http.Client{Transport: s.grokTransport, CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("grok: download returned HTTP %d", res.StatusCode)
	}
	path := filepath.Join(dir, "grok")
	if err := writeVerifiedGrok(path, res.Body, digest); err != nil {
		return err
	}
	version, err := grok.Inspect(ctx, path)
	if err != nil || version != pin {
		return errors.New("downloaded Grok identity or launch options do not match the pinned release")
	}
	_, _ = fmt.Fprintf(out, "Verified %s SHA-256 %s\n", url, digest)
	return nil
}

func writeVerifiedGrok(path string, r io.Reader, digest string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(r, 320<<20))
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != digest {
		return errors.New("grok: checksum mismatch")
	}
	return os.Chmod(path, 0o700) //nolint:gosec // Only the owner can run the checksum-verified CLI.
}

// Called under the same per-harness gate as launches. Never replace an
// external installation, an unknown channel or a partially committed switch.
func (s *Service) checkManagedGrok(ctx context.Context) error {
	return s.checkManagedModule(ctx, TargetGrok, "grok", func(v string) bool { return grokDigests[v] != nil })
}

func (s *Service) checkManagedModule(ctx context.Context, target Target, cli string, validVersion func(string) bool) error {
	record, ok := s.readManagedRecord(target)
	if !ok || s.releases == nil || s.sessions == nil || record.CLI != cli || record.BinRel != cli || record.Method != "official-installer" || !validVersion(record.Version) || !managedGrokVersion.MatchString(record.Dir) {
		return ErrInstallOwner
	}
	launcher := filepath.Join(s.ManagedBinDir(), cli)
	dir := s.managedTargetDir(target)
	for _, part := range []string{s.ManagedBinDir(), dir, filepath.Join(dir, "versions"), filepath.Join(dir, "versions", record.Dir)} {
		if info, err := os.Lstat(part); err != nil || !info.IsDir() {
			return ErrInstallOwner
		}
	}
	link, err := os.Readlink(launcher)
	if err != nil || link != "../"+string(target)+"/current/"+cli {
		return ErrInstallOwner
	}
	current, err := os.Readlink(filepath.Join(dir, "current"))
	if err != nil || current != "versions/"+record.Dir {
		return ErrInstallOwner
	}
	if _, err := os.Lstat(filepath.Join(dir, unsettledMarker)); !os.IsNotExist(err) {
		return ErrInstallOwner
	}
	if info, err := os.Lstat(filepath.Join(dir, current, cli)); err != nil || !info.Mode().IsRegular() {
		return ErrInstallOwner
	}
	inUse, err := s.releases.ListHarnessReleasesInUse(ctx, domain.AgentHarness(target))
	if err != nil {
		return err
	}
	if len(inUse) > 0 {
		return ErrHarnessActive
	}
	processes, err := s.snapshotManagedProcesses(ctx)
	if err != nil {
		return err
	}
	if s.managedReleaseHasProcess(processes, target, record, record.Dir) {
		return ErrHarnessActive
	}
	return ctx.Err()
}

func (s *Service) uninstallGrok(ctx context.Context) error {
	return s.uninstallManagedModule(ctx, TargetGrok, "grok", s.checkManagedGrok)
}

func (s *Service) uninstallManagedModule(ctx context.Context, target Target, cli string, check func(context.Context) error) error {
	if err := check(ctx); err != nil {
		return err
	}
	record, ok := s.readManagedRecord(target)
	if !ok {
		return ErrInstallOwner
	}
	root, err := os.OpenRoot(s.managedRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove("bin/" + cli); err != nil {
		return err
	}
	if err := s.releases.SetManagedHarnessRelease(context.WithoutCancel(ctx), domain.AgentHarness(target), "", time.Now().UTC()); err != nil {
		return errors.Join(err, s.ensureManagedLauncher(target, record))
	}
	// Remove only AO's known files. Older versions can still belong to detached
	// processes, so leave those to the existing managed release collector.
	if err := root.Remove(string(target) + "/current"); err != nil {
		return err
	}
	if err := root.Remove(string(target) + "/managed.json"); err != nil {
		return err
	}
	return root.Remove(string(target) + "/versions/" + record.Dir + "/" + cli)
}
