package cli

// Foreground adoption/watch semantics adapted from upstream serve.go at
// 49925f42. The ordinary detached serve and daemon.Run stay unchanged.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
)

const (
	serveWatchInterval        = 5 * time.Second
	serveReplacementWait      = 20 * time.Second
	serveReplacementReadyWait = 2 * time.Minute
)

func (c *commandContext) serveForeground(ctx context.Context, out io.Writer, opts serveOptions) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := c.inspectDaemon(ctx)
	if err != nil {
		return err
	}
	// Preserve the existing direct foreground path and daemon-owned signal
	// handling when no live predecessor exists. The daemon's data-dir lock
	// is still the final exclusion against concurrent startup.
	if st.State == stateStopped || (st.State == stateStale && !c.deps.ProcessAlive(st.PID)) {
		return serveForegroundDaemon()
	}
	// A live but unverified run-file PID is not evidence of an AO daemon.
	// Never signal it, erase its run-file, or spawn another daemon beside it.
	if st.State == stateStale || !st.owned {
		return errors.New("live daemon identity is unverified; foreground serve will not replace it")
	}
	if err := c.verifyWatchedDaemon(st, cfg, opts.port); err != nil {
		return err
	}
	// Watchers, not direct daemon.Run, own this context. A launchctl bootout
	// ends only this watcher; it must not stop the daemon it merely adopted.
	watchCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = c.watchForegroundDaemon(watchCtx, out, cfg, opts, st)
	if errors.Is(err, context.Canceled) && ctx.Err() == nil && watchCtx.Err() != nil {
		return nil
	}
	return err
}

func (c *commandContext) verifyWatchedDaemon(st daemonStatus, cfg config.Config, requestedPort int) error {
	if !st.owned || st.PID <= 1 || st.StartedAt == nil || st.StartedAt.IsZero() {
		return errors.New("daemon identity is unverified")
	}
	if err := c.checkServeDataDir(st, cfg.DataDir); err != nil {
		return err
	}
	if st.RunFile != cfg.RunFilePath || (requestedPort != 0 && st.Port != requestedPort) {
		return errors.New("daemon run-file or port does not match the foreground service")
	}
	switch st.owner {
	case "", "app", "persistent":
	default:
		return errors.New("unknown daemon owner")
	}
	return nil
}

func sameWatchedBirth(a, b daemonStatus) bool {
	return a.PID == b.PID && a.StartedAt != nil && b.StartedAt != nil && a.StartedAt.Equal(*b.StartedAt)
}

// The attach marker only reports that a foreground watcher has completed its
// initial identity check. The installer must also verify current launchd PID
// and actual daemon readiness; this marker alone gives no authority.
func serveWatchMarker(runFile string, pid int) string {
	return filepath.Join(filepath.Dir(runFile), fmt.Sprintf("serve-foreground-%d.attached", pid))
}

func createServeWatchMarker(runFile string, pid int) (func(), error) {
	file := serveWatchMarker(runFile, pid)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	content := []byte(strconv.Itoa(pid) + "\n")
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err = f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(file)
		return nil, err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(file)
		return nil, err
	}
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	return func() {
		current, err := os.Lstat(file)
		if err != nil || !current.Mode().IsRegular() || !os.SameFile(info, current) {
			return
		}
		if data, err := os.ReadFile(file); err == nil && bytes.Equal(data, content) {
			_ = os.Remove(file)
		}
	}, nil
}

func verifiedServeWatchMarker(runFile string, pid int, notBefore time.Time) bool {
	if pid <= 1 {
		return false
	}
	file := serveWatchMarker(runFile, pid)
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64 || (!notBefore.IsZero() && info.ModTime().Before(notBefore)) {
		return false
	}
	data, err := os.ReadFile(file)
	return err == nil && string(data) == strconv.Itoa(pid)+"\n"
}

func (c *commandContext) watchForegroundDaemon(ctx context.Context, out io.Writer, cfg config.Config, opts serveOptions, initial daemonStatus) error {
	current := initial
	downSince := c.deps.Now()
	readyOnce := false
	var cleanup func()
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch current.State {
		case stateReady:
			if err := c.verifyWatchedDaemon(current, cfg, opts.port); err != nil {
				return err
			}
			downSince = time.Time{}
			if !readyOnce {
				var err error
				cleanup, err = createServeWatchMarker(cfg.RunFilePath, os.Getpid())
				if err != nil {
					return fmt.Errorf("write foreground attachment marker: %w", err)
				}
				res := newServeResult(current, true)
				if opts.json {
					err = writeJSON(out, res)
				} else {
					_, err = fmt.Fprintf(out, "Orchestrator daemon already running at %s (pid %d)\n", res.URL, res.PID)
				}
				if err != nil {
					return err
				}
				readyOnce = true
			}
		case stateNotReady, stateUnhealthy:
			if !current.owned {
				// A missed health probe on the exact already observed birth
				// is allowed only for a bounded interval; no re-adoption.
				if !sameWatchedBirth(current, initial) {
					return errors.New("replacement daemon identity is unverified")
				}
			} else if err := c.verifyWatchedDaemon(current, cfg, opts.port); err != nil {
				return err
			}
			if downSince.IsZero() {
				downSince = c.deps.Now()
			}
			limit := serveReplacementReadyWait
			if !readyOnce {
				limit = opts.timeout
			}
			if c.deps.Now().Sub(downSince) >= limit {
				return errors.New("watched daemon remained unhealthy or not ready; leaving it alone")
			}
		default:
			return errors.New("unexpected foreground watch state")
		}
		c.deps.Sleep(serveWatchInterval)
		next, err := c.inspectDaemon(ctx)
		if err != nil {
			return err
		}
		switch next.State {
		case stateStale:
			// A remaining run-file without its verified daemon is a crash or
			// ownership ambiguity. Never clear it here; manager may restart,
			// but the next serve must revalidate before any creation.
			return errors.New("watched daemon exited without a clean stop; service manager may restart")
		case stateStopped:
			replacement, err := c.waitWatchedReplacement(ctx, cfg, opts.port)
			if err != nil {
				return err
			}
			if replacement == nil {
				// Match upstream: an app-owned daemon can disappear when the
				// app quits. Persistent/headless clean stop stays stopped.
				if current.owner == "app" {
					return errors.New("app-owned daemon stopped; service manager may start its own")
				}
				return nil
			}
			next = *replacement
		}
		if next.owned {
			if err := c.verifyWatchedDaemon(next, cfg, opts.port); err != nil {
				return err
			}
			if !sameWatchedBirth(next, current) {
				downSince = c.deps.Now()
			}
			initial = next
		} else if !sameWatchedBirth(next, current) {
			return errors.New("replacement daemon identity is unverified")
		} else {
			// Preserve the verified owner/identity across a transient failed
			// probe of this same birth, not across PID reuse.
			next.owner = current.owner
		}
		current = next
	}
}

func (c *commandContext) waitWatchedReplacement(ctx context.Context, cfg config.Config, port int) (*daemonStatus, error) {
	deadline := c.deps.Now().Add(serveReplacementWait)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st, err := c.inspectDaemon(ctx)
		if err != nil {
			return nil, err
		}
		switch st.State {
		case stateReady, stateNotReady:
			if err := c.verifyWatchedDaemon(st, cfg, port); err != nil {
				return nil, err
			}
			return &st, nil
		case stateStale, stateUnhealthy:
			return nil, errors.New("replacement daemon is stale or unverified")
		}
		if !c.deps.Now().Before(deadline) {
			return nil, nil
		}
		c.deps.Sleep(servePollInterval)
	}
}
