package session

import (
	"context"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/scm"
)

// A hook is evidence of intent, not CI state. Keep only the latest verified
// watch per worker in this daemon. Never restore intent across launches.
type ciWatch struct {
	launch, native, url, pr, head string
	since                         time.Time
	jobs                          map[[2]string]bool
}

type ciWatchCache struct {
	mu        sync.Mutex
	bySession map[domain.SessionID]ciWatch
}

var actionsRun = regexp.MustCompile(`^https://github\.com/([a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+)/actions/runs/[1-9][0-9]{0,19}$`)
var actionsJob = regexp.MustCompile(`^/job/[1-9][0-9]*$`)

// RecordCIWatch binds the shell's reported run to a stored, running check
// on exactly one current worker PR. No provider call is made on the hook path.
func (s *Service) RecordCIWatch(ctx context.Context, id domain.SessionID, launch, native, raw string, at time.Time) {
	if launch == "" || native == "" || len(raw) > 256 || at.IsZero() || at.After(s.now()) {
		return
	}
	parts := actionsRun.FindStringSubmatch(raw)
	if parts == nil {
		return
	}
	worker, ok, err := s.store.GetSession(ctx, id)
	if err != nil || !ok || worker.IsTerminated || worker.Kind != domain.KindWorker || worker.Metadata.RuntimeLaunchID != launch ||
		worker.Metadata.AgentSessionID != native || worker.Metadata.AgentSessionIDLaunchID != launch ||
		worker.Metadata.LatestUserPromptAt.After(at) {
		return
	}
	prs, err := s.store.ListPRsBySession(ctx, id)
	if err != nil {
		return
	}
	var watch ciWatch
	for _, pr := range prs {
		if pr.SessionID != id || pr.Closed || pr.Merged || pr.HeadSHA == "" {
			continue
		}
		repo, err := scmRepoForClaim(pr.URL)
		if err != nil || !strings.EqualFold(repo.Host, "github.com") || !strings.EqualFold(repo.Repo, parts[1]) {
			continue
		}
		candidate := ciWatch{launch: launch, native: native, url: raw, pr: pr.URL, head: pr.HeadSHA, since: at}
		result := s.watchResult(ctx, &candidate, pr)
		if result == nil || result.State != "pending" {
			continue
		}
		if watch.url != "" {
			return
		}
		watch = candidate
	}
	if watch.url == "" {
		return
	}
	cache := &s.ciWatches
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.bySession == nil {
		cache.bySession = make(map[domain.SessionID]ciWatch)
	}
	if !at.After(cache.bySession[id].since) {
		return
	}
	if len(cache.bySession) >= scm.DefaultCacheMax {
		var oldest domain.SessionID
		for key, item := range cache.bySession {
			if oldest == "" || item.since.Before(cache.bySession[oldest].since) {
				oldest = key
			}
		}
		delete(cache.bySession, oldest)
	}
	cache.bySession[id] = watch
}

func (s *Service) watchedCI(ctx context.Context, rec domain.SessionRecord, prs []domain.PRFacts) *domain.WatchedCI {
	if rec.IsTerminated || rec.Kind != domain.KindWorker || rec.Activity.State != domain.ActivityIdle {
		return nil
	}
	cache := &s.ciWatches
	cache.mu.Lock()
	w, ok := cache.bySession[rec.ID]
	cache.mu.Unlock()
	if !ok || w.launch != rec.Metadata.RuntimeLaunchID || w.native != rec.Metadata.AgentSessionID ||
		w.launch != rec.Metadata.AgentSessionIDLaunchID || rec.Metadata.LatestUserPromptAt.After(w.since) {
		return nil
	}
	for _, fact := range prs {
		if fact.URL != w.pr || fact.HeadSHA != w.head || fact.Closed || fact.Merged {
			continue
		}
		current, err := s.store.ListPRsBySession(ctx, rec.ID)
		if err != nil {
			return nil
		}
		for _, pr := range current {
			if pr.URL == w.pr && pr.SessionID == rec.ID && pr.HeadSHA == w.head && !pr.Closed && !pr.Merged {
				return s.watchResult(ctx, &w, pr)
			}
		}
	}
	return nil
}

// A workflow may have several jobs. Keep waiting while any is running.
// A cancelled, skipped, unknown or stale snapshot cannot prove success.
func (s *Service) watchResult(ctx context.Context, w *ciWatch, pr domain.PullRequest) *domain.WatchedCI {
	if age := s.now().Sub(pr.LastSeenAt); age < 0 || age > scm.DefaultPRMaxAge {
		return nil
	}
	checks, err := s.store.ListChecks(ctx, w.pr)
	if err != nil {
		return nil
	}
	result := &domain.WatchedCI{URL: w.url, PRURL: w.pr, HeadSHA: w.head, Since: w.since}
	// A refreshed rollup may omit or replace a job by name. A green
	// sibling cannot stand in for the checks that established the binding.
	missing := maps.Clone(w.jobs)
	if missing == nil {
		w.jobs = make(map[[2]string]bool)
	}
	rank := 0
	for _, ch := range checks {
		if ch.CommitHash != w.head || len(ch.URL) < len(w.url) || !strings.EqualFold(ch.URL[:len(w.url)], w.url) {
			continue
		}
		if suffix := ch.URL[len(w.url):]; suffix != "" && !actionsJob.MatchString(suffix) {
			continue
		}
		job := [2]string{ch.Name, ch.URL}
		if missing == nil {
			w.jobs[job] = true
		} else {
			delete(missing, job)
		}
		var priority int
		var state string
		switch ch.Status {
		case domain.PRCheckQueued, domain.PRCheckInProgress:
			priority, state = 5, "pending"
		case domain.PRCheckFailed:
			priority, state = 4, "failing"
		case domain.PRCheckCancelled:
			priority, state = 3, "cancelled"
		case domain.PRCheckPassed:
			priority, state = 1, "passing"
		default:
			priority = 2
		}
		if priority > rank {
			rank, result.State, result.Name = priority, state, ch.Name
		}
	}
	if result.State == "" || len(missing) > 0 {
		return nil
	}
	return result
}
