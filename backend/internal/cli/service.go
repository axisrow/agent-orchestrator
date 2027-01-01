package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

const serviceMarker = "Written by `ao service install`. Remove it with `ao service uninstall`."

type serviceStatus struct {
	Manager           string       `json:"manager"`
	Name              string       `json:"name"`
	File              string       `json:"file"`
	Installed         bool         `json:"installed"`
	Loaded            bool         `json:"loaded"`
	Enabled           *bool        `json:"enabled,omitempty"`
	ConflictingUnit   string       `json:"conflictingUnit,omitempty"`
	SelfHostedService string       `json:"selfHostedService,omitempty"`
	Linger            *bool        `json:"linger,omitempty"`
	LingerFix         string       `json:"lingerFix,omitempty"`
	Daemon            daemonStatus `json:"daemon"`
}

func newServiceCommand(c *commandContext) *cobra.Command {
	parent := &cobra.Command{Use: "service", Short: "Inspect the AO user service"}
	var asJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "Show the user service and local daemon status",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := c.serviceStatus(cmd.Context(), runtime.GOOS)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, st)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Orchestrator service (%s %s)\n  file: %s\n  installed: %t\n  loaded: %t\n", st.Manager, st.Name, st.File, st.Installed, st.Loaded)
			if st.Enabled != nil {
				fmt.Fprintf(&b, "  enabled: %t\n", *st.Enabled)
			}
			if st.ConflictingUnit != "" {
				fmt.Fprintf(&b, "  conflicting unit: %s\n", st.ConflictingUnit)
			}
			if st.SelfHostedService != "" {
				fmt.Fprintf(&b, "  self-hosted service: %s\n", st.SelfHostedService)
			}
			if st.Linger != nil {
				fmt.Fprintf(&b, "  linger: %t\n", *st.Linger)
			}
			if _, err := fmt.Fprint(out, b.String()); err != nil {
				return err
			}
			return writeStatus(cmd, st.Daemon)
		},
	}
	status.Flags().BoolVar(&asJSON, "json", false, "Output status as JSON")
	parent.AddCommand(status)
	return parent
}

// Match upstream's NUL-separated identity even when only one path differs.
func serviceSuffix(home string, ds daemonStatus) string {
	var identity [2]string
	for i, item := range []struct{ key, path, def string }{
		{"AO_DATA_DIR", ds.DataDir, filepath.Join(home, ".ao", "data")},
		{"AO_RUN_FILE", ds.RunFile, filepath.Join(home, ".ao", "running.json")},
	} {
		if os.Getenv(item.key) != "" {
			if p := canonicalPath(item.path); p != canonicalPath(item.def) {
				identity[i] = p
			}
		}
	}
	if identity == ([2]string{}) {
		return ""
	}
	sum := sha256.Sum256([]byte(identity[0] + "\x00" + identity[1]))
	return fmt.Sprintf("-%x", sum[:4])
}

// canonicalPath makes p absolute and resolves symlinks in its nearest
// existing ancestor, re-attaching the parts that do not exist yet, so a
// path names the same service before and after the daemon creates it.
func canonicalPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	var tail []string
	for dir := p; ; {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = append(tail, filepath.Base(dir))
		dir = parent
	}
}

func (c *commandContext) serviceStatus(ctx context.Context, goos string) (serviceStatus, error) {
	var st serviceStatus
	if goos != "linux" && goos != "darwin" {
		return st, errors.New("ao service status requires macOS or Linux")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return st, err
	}
	st.Daemon, err = c.inspectDaemon(ctx)
	if err != nil {
		return st, err
	}
	suffix := serviceSuffix(home, st.Daemon)
	var selfHosted []string
	if goos == "darwin" {
		st.Manager = "launchd"
		st.Name = "dev.agent-orchestrator.serve" + suffix
		dir := filepath.Join(home, "Library", "LaunchAgents")
		st.File = filepath.Join(dir, st.Name+".plist")
		selfHosted = []string{filepath.Join(dir, "dev.aoagents.self-hosted.plist")}
	} else {
		st.Manager = "systemd"
		st.Name = "agent-orchestrator-serve" + suffix
		configHome := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(configHome) {
			configHome = filepath.Join(home, ".config")
		}
		dir := filepath.Join(configHome, "systemd", "user")
		st.File = filepath.Join(dir, st.Name+".service")
		selfHosted = []string{filepath.Join(dir, "ao-self-hosted.service"), filepath.Join(home, ".config", "systemd", "user", "ao-self-hosted.service")}
		c.fillLinger(ctx, &st)
	}
	for _, p := range selfHosted {
		if _, err := os.Stat(p); err == nil {
			st.SelfHostedService = p
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return st, err
		}
	}
	data, err := os.ReadFile(st.File)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Installed = strings.Contains(string(data), serviceMarker)
	if !st.Installed {
		return st, nil
	}
	if st.Manager == "launchd" {
		st.Loaded, err = c.launchdJobLoaded(ctx, st)
		return st, err
	}
	unit := st.Name + ".service"
	out, err := c.deps.CommandOutput(ctx, "systemctl", "--user", "show", "-p", "FragmentPath", "--value", unit)
	if err != nil {
		return st, fmt.Errorf("query systemd fragment for %s: %w", unit, err)
	}
	if frag := strings.TrimSpace(string(out)); frag != "" && canonicalPath(frag) != canonicalPath(st.File) {
		st.ConflictingUnit = frag
		return st, nil
	}
	active, _ := c.deps.CommandOutput(ctx, "systemctl", "--user", "is-active", unit)
	switch strings.TrimSpace(string(active)) {
	case "active", "activating", "reloading", "deactivating":
		st.Loaded = true
	case "inactive", "failed":
	default:
		return st, fmt.Errorf("systemctl --user is-active %s: %q", unit, strings.TrimSpace(string(active)))
	}
	var enabled bool
	state, _ := c.deps.CommandOutput(ctx, "systemctl", "--user", "is-enabled", unit)
	switch strings.TrimSpace(string(state)) {
	case "enabled", "static", "alias", "indirect", "generated", "transient":
		enabled = true
	case "enabled-runtime", "disabled", "linked", "linked-runtime", "masked", "masked-runtime":
	default:
		return st, fmt.Errorf("systemctl --user is-enabled %s: %q", unit, strings.TrimSpace(string(state)))
	}
	st.Enabled = &enabled
	return st, nil
}

func (c *commandContext) fillLinger(ctx context.Context, st *serviceStatus) {
	name := currentUserName()
	if name == "" {
		return
	}
	out, err := c.deps.CommandOutput(ctx, "loginctl", "show-user", name, "-p", "Linger", "--value")
	if err != nil {
		return
	}
	linger := strings.TrimSpace(string(out)) == "yes"
	st.Linger = &linger
	if !linger {
		st.LingerFix = "loginctl enable-linger " + name
	}
}

func currentUserName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

// launchdJobLoaded asks launchd whether the job is loaded. It tells a job
// launchd does not know (exit 113, "Could not find service") from a query
// that failed, which it returns as an error.
func (c *commandContext) launchdJobLoaded(ctx context.Context, spec serviceStatus) (bool, error) {
	out, err := c.deps.CommandOutput(ctx, "launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), spec.Name))
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if (errors.As(err, &exitErr) && exitErr.ExitCode() == 113) || strings.Contains(err.Error(), "exit status 113") || strings.Contains(string(out), "Could not find service") {
		return false, nil
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return false, fmt.Errorf("launchctl print: %w: %s", err, msg)
	}
	return false, fmt.Errorf("launchctl print: %w", err)
}
