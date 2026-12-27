package agentlaunch

import (
	"context"
	"errors"
	"os"
	"runtime"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// Standalone review isolation supports one existing Claude Code gateway.
const (
	StandaloneSandboxEnv   = "AO_STANDALONE_REVIEW_SANDBOX"
	Bubblewrap             = "/usr/bin/bwrap"
	StandaloneGateway      = "https://api.z.ai/api/anthropic"
	StandaloneProgressFile = "supervisor.json"
)

// StandaloneProgress is a best-effort snapshot in the private launch root,
// outside the reviewer's mounts. It contains no terminal or network payload.
type StandaloneProgress struct {
	Stage                      string
	ExitCode                   int
	RelayDials, RelayConnected uint64
}

// StandaloneSandboxArgs is shared by the admission probe and the final exec.
// Require all namespaces, including a private network. Never use --try for
// a security boundary. The supported layout is Debian amd64 with merged /usr.
func StandaloneSandboxArgs() []string {
	args := make([]string, 0, 64)
	args = append(args,
		"--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-net",
		"--unshare-ipc", "--unshare-uts", "--unshare-cgroup", "--new-session", "--die-with-parent",
		"--cap-drop", "ALL", "--proc", "/proc", "--dev", "/dev",
		"--tmpfs", "/tmp", "--tmpfs", "/home/reviewer",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--symlink", "usr/bin", "/bin", "--symlink", "bash", "/usr/bin/sh",
	)
	for _, path := range []string{
		"/usr/lib/x86_64-linux-gnu", "/usr/lib64", "/usr/bin/bash", "/usr/bin/env",
		"/usr/bin/systemd-socket-activate", "/usr/lib/systemd/systemd-socket-proxyd",
		"/etc/ssl/certs/ca-certificates.crt",
	} {
		args = append(args, "--ro-bind", path, path)
	}
	return args
}

// StandaloneSandboxConfigured is a cheap capability hint for queue readers.
// Admission and launch must still run the actual isolation probe.
func StandaloneSandboxConfigured() bool {
	return standaloneSandboxConfig(runtime.GOOS, runtime.GOARCH, os.Getenv(StandaloneSandboxEnv)) == nil
}

func standaloneSandboxConfig(goos, arch, mode string) error {
	if goos == "darwin" {
		return errors.New("macOS has no supported local standalone reviewer sandbox. In Overview, select a connected HTTPS host running AO on Debian Linux amd64 with AO_STANDALONE_REVIEW_SANDBOX=bwrap, or run the command on that host")
	}
	if mode != "bwrap" || goos != "linux" || arch != "amd64" {
		return errors.New("standalone sandbox requires AO_STANDALONE_REVIEW_SANDBOX=bwrap on the AO daemon. Set it on a Debian Linux amd64 host and restart the daemon")
	}
	return nil
}

// CheckStandaloneSandbox fails before allocating a reviewer if the selected
// confinement cannot run. Probe only trusted system tools with an empty home.
func CheckStandaloneSandbox(ctx context.Context, mode string) error {
	if err := standaloneSandboxConfig(runtime.GOOS, runtime.GOARCH, mode); err != nil {
		return err
	}
	args := append(StandaloneSandboxArgs(), "--remount-ro", "/", "/bin/bash", "--noprofile", "--norc", "-c",
		"systemd-socket-activate --version && /usr/lib/systemd/systemd-socket-proxyd --version")
	cmd := process.CommandContext(ctx, Bubblewrap, args...)
	cmd.Env = []string{"PATH=/usr/bin"}
	if err := cmd.Run(); err != nil {
		return errors.New("standalone sandbox unavailable: check bubblewrap, systemd socket utilities and unprivileged user namespaces on the AO host")
	}
	return nil
}
