package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/daemon"
)

// defaultServeReadyTimeout bounds how long `ao serve` waits for a daemon to
// answer /readyz. A first boot migrates a fresh database and probes installed
// agents, so it is generous.
const defaultServeReadyTimeout = 2 * time.Minute

// servePollInterval is how often the readiness wait re-inspects the daemon.
const servePollInterval = 500 * time.Millisecond

// serveLogName and serveLogRotateBytes mirror the desktop app's daemon log:
// the detached child writes its stdout/stderr beside the data dir, so a
// headless daemon stays diagnosable without the app to capture its output.
// Rotation is checked once per start; the app rotates the live file itself.
const (
	serveLogName        = "daemon.log"
	serveLogRotateBytes = 10 << 20
)

// serveForegroundDaemon runs the daemon in this process; tests replace it.
var serveForegroundDaemon = daemon.Run

// serveStatus values are part of the `ao serve --json` contract.
const serveStatusReady = "ready"

// serveResult is the stable `ao serve --json` output. Only add fields, never
// rename or remove one: the follow-up service profile parses it.
type serveResult struct {
	Status  string `json:"status"`
	Port    int    `json:"port"`
	PID     int    `json:"pid"`
	URL     string `json:"url"`
	Reused  bool   `json:"reused"`
	RunFile string `json:"runFile"`
	DataDir string `json:"dataDir"`
}

type serveOptions struct {
	port       int
	foreground bool
	json       bool
	timeout    time.Duration
}

func newServeCommand(ctx *commandContext) *cobra.Command {
	opts := serveOptions{timeout: defaultServeReadyTimeout}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the Orchestrator daemon without the desktop app",
		Long: "Run the Orchestrator daemon without the desktop app.\n\n" +
			"If a daemon is already serving this data directory, serve reports it and exits 0.\n" +
			"Otherwise it starts one in the background, waits until it is ready, and prints its URL.\n\n" +
			"With --foreground, serve runs the daemon in this process or watches the existing one: exit 0 after a\n" +
			"clean stop (`ao stop`), non-zero when it refuses to start, so a service manager can\n" +
			"restart it on crash (KeepAlive on abnormal exit).\n\n" +
			"Stop it with `ao stop`.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// An explicit --port=0 is misuse, not "use AO_PORT".
			if opts.port < 0 || opts.port > 65535 || (opts.port == 0 && cmd.Flags().Changed("port")) {
				return usageError{fmt.Errorf("invalid --port %d: out of range 1-65535", opts.port)}
			}
			if opts.timeout <= 0 {
				return usageError{fmt.Errorf("invalid --timeout %s: must be positive", opts.timeout)}
			}
			if err := applyPortFlag(opts.port); err != nil {
				return err
			}
			return ctx.serve(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), opts)
		},
	}
	cmd.Flags().IntVar(&opts.port, "port", 0, "Loopback port for a new daemon (default: AO_PORT, else 3001)")
	cmd.Flags().BoolVar(&opts.foreground, "foreground", false, "Run or watch the daemon in this process until it stops")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output the result as JSON")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", defaultServeReadyTimeout, "How long to wait for a background or booting daemon to become ready (a --foreground daemon starts without a deadline)")
	return cmd
}

// applyPortFlag makes an explicit --port the effective AO_PORT before the
// configuration is loaded, so an invalid inherited AO_PORT does not fail a
// command that overrides it. Without the flag, AO_PORT is validated as usual.
func applyPortFlag(port int) error {
	if port == 0 {
		return nil
	}
	return os.Setenv("AO_PORT", strconv.Itoa(port))
}

func (c *commandContext) serve(ctx context.Context, out, errOut io.Writer, opts serveOptions) error {
	if opts.foreground {
		// daemon.Run refuses a live predecessor, handles SIGINT/SIGTERM, and
		// returns nil on a clean stop, so serve's exit code is the daemon's.
		return c.serveForeground(ctx, out, opts)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	res, err := c.serveBackground(ctx, errOut, cfg, opts)
	if err != nil {
		return err
	}
	if opts.json {
		return writeJSON(out, *res)
	}
	verb := "started"
	if res.Reused {
		verb = "already running"
	}
	_, err = fmt.Fprintf(out, "Orchestrator daemon %s at %s (pid %d)\n  data dir: %s\n  stop it with: ao stop\n", verb, res.URL, res.PID, res.DataDir)
	return err
}

// serveBackground reuses a daemon that already serves this data dir, or starts
// one detached and waits for readiness.
func (c *commandContext) serveBackground(ctx context.Context, errOut io.Writer, cfg config.Config, opts serveOptions) (*serveResult, error) {
	st, err := c.inspectDaemon(ctx)
	if err != nil {
		return nil, err
	}
	switch st.State {
	case stateReady:
		if err := c.checkServeDataDir(st, cfg.DataDir); err != nil {
			return nil, err
		}
		c.warnIgnoredPort(errOut, opts.port, st.Port)
		res := newServeResult(st, true)
		return &res, nil
	case stateNotReady:
		// Ours, alive and still booting: wait for it instead of starting another.
		st, err := c.waitServeReady(ctx, opts.timeout)
		if err != nil {
			return nil, err
		}
		// Mirror the ready and started paths (review of #418): the wait can
		// return an unhealthy daemon, and whichever daemon came up may serve
		// another data dir — neither is reusable.
		if st.State == stateUnhealthy {
			return nil, fmt.Errorf("a daemon (pid %d) is running for %s but is not healthy: %s; check it with `ao status` or stop it with `ao stop`", st.PID, cfg.DataDir, st.Error)
		}
		if err := c.checkServeDataDir(st, cfg.DataDir); err != nil {
			return nil, err
		}
		c.warnIgnoredPort(errOut, opts.port, st.Port)
		res := newServeResult(st, true)
		return &res, nil
	case stateUnhealthy:
		return nil, fmt.Errorf("a daemon (pid %d) is running for %s but is not healthy: %s; check it with `ao status` or stop it with `ao stop`", st.PID, cfg.DataDir, st.Error)
	}
	// stopped or stale: start a detached daemon and wait for readiness.
	exe, err := c.deps.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve ao executable: %w", err)
	}
	logFile, err := openServeLogFile(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = logFile.Close() }()
	if err := c.deps.StartProcess(processStartConfig{
		Path:   exe,
		Args:   []string{"daemon"},
		Env:    os.Environ(),
		Stdout: logFile,
		Stderr: logFile,
	}); err != nil {
		return nil, fmt.Errorf("start daemon: %w", err)
	}
	st, err = c.waitServeReady(ctx, opts.timeout)
	if err != nil {
		return nil, err
	}
	if st.State == stateUnhealthy {
		return nil, fmt.Errorf("the started daemon (pid %d) is not healthy: %s; check %s", st.PID, st.Error, filepath.Join(cfg.DataDir, serveLogName))
	}
	c.warnIgnoredPort(errOut, opts.port, st.Port)
	res := newServeResult(st, false)
	return &res, nil
}

// waitServeReady polls until the daemon is ready or the timeout passes. A
// daemon that stays alive but unhealthy is returned as-is so the caller can
// report it; anything else past the deadline is a timeout error.
func (c *commandContext) waitServeReady(ctx context.Context, timeout time.Duration) (daemonStatus, error) {
	deadline := c.deps.Now().Add(timeout)
	for {
		st, err := c.inspectDaemon(ctx)
		if err != nil {
			return daemonStatus{}, err
		}
		if st.State == stateReady || st.State == stateUnhealthy {
			return st, nil
		}
		if !c.deps.Now().Before(deadline) {
			return st, fmt.Errorf("daemon did not become ready within %s; check `ao status`", timeout)
		}
		c.deps.Sleep(servePollInterval)
	}
}

// checkServeDataDir refuses a ready daemon that serves another data dir, as
// when only AO_DATA_DIR changed and the default run file still points at the
// main daemon: reporting it as reusable would hand every following command to
// the wrong daemon.
func (c *commandContext) checkServeDataDir(st daemonStatus, dataDir string) error {
	if st.WorkingDirectory == "" {
		return fmt.Errorf("the daemon in %s (pid %d, port %d) does not report its data dir, so serve cannot tell whether it serves %s; stop it with `ao stop`", st.RunFile, st.PID, st.Port, dataDir)
	}
	if sameServeDir(st.WorkingDirectory, dataDir) {
		return nil
	}
	return fmt.Errorf("the daemon in %s (pid %d, port %d) serves data dir %s, not %s; set AO_RUN_FILE and AO_PORT too to run a separate daemon", st.RunFile, st.PID, st.Port, st.WorkingDirectory, dataDir)
}

// sameServeDir compares filesystem identity, so symlinks and case-insensitive
// volumes match while distinct directories on a case-sensitive one do not.
func sameServeDir(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ai, bi)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// warnIgnoredPort notes an explicit --port that an already-serving daemon
// overrode; the port flag only applies to a daemon this serve starts.
func (c *commandContext) warnIgnoredPort(errOut io.Writer, requested, actual int) {
	if requested != 0 && requested != actual && errOut != nil {
		_, _ = fmt.Fprintf(errOut, "warning: a daemon is already serving on port %d; --port %d was ignored\n", actual, requested)
	}
}

func newServeResult(st daemonStatus, reused bool) serveResult {
	return serveResult{
		Status:  serveStatusReady,
		Port:    st.Port,
		PID:     st.PID,
		URL:     fmt.Sprintf("http://%s:%d", config.LoopbackHost, st.Port),
		Reused:  reused,
		RunFile: st.RunFile,
		DataDir: st.DataDir,
	}
}

// openServeLogFile opens (and oversize-rotates) the detached daemon's log.
func openServeLogFile(dataDir string) (*os.File, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", dataDir, err)
	}
	path := filepath.Join(dataDir, serveLogName)
	if info, err := os.Stat(path); err == nil && info.Size() > serveLogRotateBytes {
		// ponytail: rotate only at serve start, one generation; the desktop app
		// rotates the live file, and a service profile (#411 follow-up) inherits
		// this same start-time cap.
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon log %s: %w", path, err)
	}
	return f, nil
}
