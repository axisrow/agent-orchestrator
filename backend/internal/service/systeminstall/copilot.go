package systeminstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/copilot"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Both optional modules reuse the managed release gate. Only code-reviewed
// targets and exact immutable pins are accepted, never a caller-provided URL.
func isPinnedModule(target Target) bool { return target == TargetGrok || target == TargetCopilot }
func knownModulePin(target Target, pin string) bool {
	switch target {
	case TargetGrok:
		return grokDigests[pin] != nil
	case TargetCopilot:
		return pin == copilot.PinnedRelease
	}
	return false
}
func (s requestPlanner) pinnedModulePlan(target Target, pin string) Plan {
	if target == TargetGrok {
		return s.grokPinPlan(pin)
	}
	return s.copilotPinPlan(pin)
}
func (s requestPlanner) copilotPlan(operation AgentOperation) Plan {
	plan := s.copilotPinPlan(copilot.PinnedRelease)
	if operation != AgentOperationInstall {
		plan.Unsupported = true
		plan.Reason = "Use ao agent install copilot --pin VERSION for a verified managed release."
	}
	return plan
}
func (s requestPlanner) copilotPinPlan(pin string) Plan {
	a, ok := copilot.PinnedArtifact(s.goos, runtime.GOARCH, pin)
	plan := Plan{Target: TargetCopilot, Method: "official-installer", DocsURL: agentDocumentationURLs[TargetCopilot], Notice: "GitHub Copilot CLI " + pin + " (SHA-256 required). Sign in separately using /login.", ExpectedDestination: s.ManagedBinDir(), Command: []string{"SHA-256", a.SHA256, a.URL}, managed: true, managedPin: pin}
	if !ok || s.managedRoot == "" {
		plan.Unsupported = true
		plan.Reason = "A managed Copilot install currently supports macOS and glibc Linux (arm64 or amd64). Existing external installations can be detected."
	}
	return plan
}
func requireAbsentModule(ctx context.Context, target Target) error {
	if target == TargetGrok {
		return requireAbsentGrok(ctx)
	}
	if target != TargetCopilot {
		return ErrInstallMethod
	}
	_, err := copilot.ResolveCopilotBinary(ctx)
	if errors.Is(err, ports.ErrAgentBinaryNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: Copilot already exists. Refresh the catalog to use the existing channel", ErrInstallMethod)
}
func (s *Service) checkPinnedModule(ctx context.Context, target Target) error {
	switch target {
	case TargetGrok:
		return s.checkManagedGrok(ctx)
	case TargetCopilot:
		return s.checkManagedModule(ctx, target, "copilot", func(v string) bool { return knownModulePin(target, v) })
	}
	return ErrInstallMethod
}
func (s *Service) stagePinnedModule(ctx context.Context, target Target, dir, pin string, out io.Writer) error {
	if target == TargetGrok {
		return s.stageGrok(ctx, dir, pin, out)
	}
	if target != TargetCopilot || s.goos != runtime.GOOS {
		return ErrInstallMethod
	}
	if err := copilot.StagePinnedRelease(ctx, dir, pin, s.copilotTransport); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Verified GitHub Copilot CLI %s (SHA-256)\n", pin)
	return nil
}
func (s *Service) uninstallPinnedModule(ctx context.Context, target Target) error {
	if target == TargetGrok {
		return s.uninstallGrok(ctx)
	}
	if target != TargetCopilot {
		return ErrInstallMethod
	}
	return s.uninstallManagedModule(ctx, target, "copilot", func(ctx context.Context) error { return s.checkPinnedModule(ctx, target) })
}
