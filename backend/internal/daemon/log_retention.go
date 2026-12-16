package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/dailylog"
)

type daemonLogSink struct {
	archive *dailylog.Log
	warn    sync.Once
}

func (w *daemonLogSink) Write(p []byte) (int, error) {
	// Don't lose a structured record merely because the desktop pipe is gone,
	// and don't let a failed archive degrade the original stderr logging.
	n, stderrErr := os.Stderr.Write(p)
	if _, err := w.archive.Write(p); err == nil {
		return len(p), nil
	} else {
		w.warn.Do(func() { _, _ = fmt.Fprintln(os.Stderr, "AO: daily log write failed:", err) })
	}
	return n, stderrErr
}

func maintainLocalLogs(ctx context.Context, archive *dailylog.Log, prunePrompt func(time.Time) error, logger *slog.Logger) {
	for ctx.Err() == nil {
		now := time.Now().UTC()
		next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		if err := archive.Maintain(now); err != nil {
			logger.Warn("maintain daily daemon logs", "error", err)
			next = now.Add(time.Hour)
		}
		if err := prunePrompt(now); err != nil {
			logger.Warn("prune prompt delivery journal", "error", err)
			if retry := now.Add(time.Hour); retry.Before(next) {
				next = retry
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
