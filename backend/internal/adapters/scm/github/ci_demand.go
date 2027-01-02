package github

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// CIDemand is observational only. A nil Total means the inventory wasn't
// completely observed. Jobs still contains last-known facts (including
// completions to prevent stale replay). No capacity or slots are inferred.
type CIDemand struct {
	Coverage  map[string]CICoverage
	Jobs      []CIJob
	LastKnown CICounts
	Total     *CICounts
}

// CICounts separates jobs waiting for a runner from jobs using one.
type CICounts struct{ Queued, Running int }

// CICoverage records when the repository read ended and whether all pages were usable.
type CICoverage struct {
	ObservedAt time.Time
	Complete   bool
}

// CIJob uses the Actions list_workflow_jobs fields. Repository and ObservedAt
// come from the scoped read, never from an untrusted job.
type CIJob struct {
	Repository  string    `json:"repository"`
	ObservedAt  time.Time `json:"observed_at"`
	ID          int64     `json:"id"`
	RunID       int64     `json:"run_id"`
	Attempt     int64     `json:"run_attempt"`
	Status      string    `json:"status"`
	Labels      []string  `json:"labels"`
	RunnerGroup string    `json:"runner_group_name"`
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

// OS returns only what the requested labels establish. Keep custom runner
// classes verbatim in Labels and RunnerGroup.
func (j CIJob) OS() string {
	os := ""
	for _, label := range j.Labels {
		name, _, _ := strings.Cut(strings.ToLower(label), "-")
		switch name {
		case "ubuntu", "linux":
			name = "linux"
		case "windows", "macos":
		default:
			continue
		}
		if os != "" && os != name {
			return "unknown"
		}
		os = name
	}
	if os == "" {
		return "unknown"
	}
	return os
}

type ciReader interface {
	doRESTWithETag(context.Context, string, url.Values, string) (RESTResponse, error)
}

var ciOwner = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)
var ciRepo = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)

// ObserveCIDemand reads only explicitly selected owner/name repositories.
// Pass the preceding observation's Jobs to retain evidence across polls.
// This method is deliberately independent of PR checks and queue admission.
func (p *Provider) ObserveCIDemand(ctx context.Context, owner string, repositories []string, previous []CIJob) (CIDemand, error) {
	return collectCIDemand(ctx, p.client, owner, repositories, previous, time.Now)
}

func collectCIDemand(ctx context.Context, reader ciReader, owner string, repositories []string, previous []CIJob, now func() time.Time) (CIDemand, error) {
	if !ciOwner.MatchString(owner) || strings.Contains(owner, "--") || len(repositories) == 0 {
		return CIDemand{}, fmt.Errorf("github scm: explicit CI owner and repositories required")
	}
	coverage := make(map[string]CICoverage)

	for _, full := range repositories {
		org, name, _ := strings.Cut(full, "/")
		if !ciOwner.MatchString(org) || !strings.EqualFold(org, owner) || !ciRepo.MatchString(name) || name == "." || name == ".." {
			return CIDemand{}, fmt.Errorf("github scm: invalid CI repository %q", full)
		}
		key := strings.ToLower(full)
		coverage[key] = CICoverage{}
	}
	// A zero attempt marks a prior run with no current listing yet.
	active := make(map[string]map[int64]int64)
	for _, job := range previous {
		if _, ok := coverage[job.Repository]; !ok {
			return CIDemand{}, fmt.Errorf("github scm: previous job outside CI inventory")
		}
		// A run can leave every active filter between polls. Recheck only
		// previously active run IDs, never enumerate terminal history.
		if job.RunID > 0 && job.Attempt > 0 && job.ID > 0 && !job.ObservedAt.IsZero() && (job.Status == "queued" || job.Status == "in_progress") {
			if active[job.Repository] == nil {
				active[job.Repository] = make(map[int64]int64)
			}
			active[job.Repository][job.RunID] = 0
		}
	}

	var jobs []CIJob
	for _, full := range slices.Sorted(maps.Keys(coverage)) {
		var rows []CIJob
		rows, coverage[full] = observeCIRepo(ctx, reader, full, active[full], now)
		jobs = append(jobs, rows...)
	}
	// Even a successful empty page cannot retire an active job.
	slices.SortFunc(jobs, compareCIJob)
	for _, job := range previous {
		if _, ok := slices.BinarySearchFunc(jobs, job, compareCIJob); !ok && job.Status != "completed" {
			repo := coverage[job.Repository]
			repo.Complete = false
			coverage[job.Repository] = repo
		}
	}
	return reduceCIDemand(coverage, append(jobs, previous...)), nil
}

type ciRepository struct {
	FullName string `json:"full_name"`
}

func inCIRepo(full string, repository *ciRepository, htmlURL string) bool {
	if repository != nil && !strings.EqualFold(repository.FullName, full) {
		return false
	}
	if htmlURL == "" {
		return true
	}
	u, err := url.Parse(htmlURL)
	return err == nil && u.Host != "" && strings.HasPrefix(strings.ToLower(u.Path), "/"+full+"/actions/")
}

func observeCIRepo(ctx context.Context, reader ciReader, full string, runs map[int64]int64, now func() time.Time) ([]CIJob, CICoverage) {
	var jobs []CIJob
	listing := ciListing{reader: reader, now: now, remaining: 20}
	org, name, _ := strings.Cut(full, "/")
	runsPath := repoPath(org, name, "actions", "runs")
	if runs == nil {
		runs = make(map[int64]int64)
	}
	complete := true
	// GitHub's nonterminal workflow-run filters. A run can move between
	// filters during a scan. Only duplicates within one listing hide rows.
	for _, status := range []string{"requested", "waiting", "pending", "queued", "in_progress"} {
		seen := map[int64]bool{}
		ok := listing.read(ctx, runsPath, status, func(raw json.RawMessage, _ time.Time) bool {
			var run struct {
				ID         int64
				Attempt    int64         `json:"run_attempt"`
				Repository *ciRepository `json:"repository"`
				HTMLURL    string        `json:"html_url"`
			}
			if json.Unmarshal(raw, &run) != nil || run.ID <= 0 || run.Attempt <= 0 || !inCIRepo(full, run.Repository, run.HTMLURL) {
				return false
			}
			duplicate := seen[run.ID]
			seen[run.ID] = true
			runs[run.ID] = max(runs[run.ID], run.Attempt)
			return !duplicate
		})
		complete = complete && ok
	}
	// Read newest IDs first if the repository exhausts the request budget.
	ids := slices.Sorted(maps.Keys(runs))
	slices.Reverse(ids)
	for _, id := range ids {
		if listing.remaining == 0 || ctx.Err() != nil {
			complete = false
			break
		}
		path := runsPath + "/" + strconv.FormatInt(id, 10) + "/jobs"
		seen := map[[2]int64]bool{}
		ok := listing.read(ctx, path, "", func(raw json.RawMessage, observed time.Time) bool {
			var row struct {
				CIJob
				Repository *ciRepository `json:"repository"`
				RunURL     string        `json:"run_url"`
				HTMLURL    string        `json:"html_url"`
			}
			if json.Unmarshal(raw, &row) != nil || row.RunID != id || (runs[id] > 0 && row.Attempt > runs[id]) || !inCIRepo(full, row.Repository, row.HTMLURL) {
				return false
			}
			if row.RunURL != "" {
				u, err := url.Parse(row.RunURL)
				if err != nil || !strings.EqualFold(u.Path, runsPath+"/"+strconv.FormatInt(id, 10)) {
					return false
				}
			}
			row.CIJob.Repository = full
			row.ObservedAt = observed
			jobs = append(jobs, row.CIJob)
			key := [2]int64{row.Attempt, row.ID}
			duplicate := seen[key]
			seen[key] = true
			return !duplicate
		})
		complete = complete && ok
	}
	return jobs, CICoverage{ObservedAt: now().UTC(), Complete: complete}
}

// Share a request budget across run and job listings so historical
// workflows cannot cause unbounded fan-out. Exhaustion means unknown.
type ciListing struct {
	reader    ciReader
	now       func() time.Time
	remaining int
}

// Bound each listing. Preserve good rows even if a sibling or later page
// fails. Only an explicit total and all distinct rows establish coverage.
func (l *ciListing) read(ctx context.Context, path, status string, accept func(json.RawMessage, time.Time) bool) bool {
	const size = 100
	total := -1
	complete := true
	for page := 1; page <= 10 && l.remaining > 0 && ctx.Err() == nil; page++ {
		l.remaining--
		q := url.Values{"page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(size)}}
		field := "workflow_runs"
		if status == "" {
			field = "jobs"
			q.Set("filter", "all")
		} else {
			q.Set("status", status)
		}
		response, err := l.reader.doRESTWithETag(ctx, path, q, "")
		if err != nil || response.StatusCode != http.StatusOK {
			return false
		}
		var data map[string]json.RawMessage
		var rows []json.RawMessage
		if json.Unmarshal(response.Body, &data) != nil || json.Unmarshal(data[field], &rows) != nil || rows == nil {
			return false
		}
		observed := l.now().UTC()
		for _, row := range rows {
			if !accept(row, observed) {
				complete = false
			}
		}
		var count *int
		if json.Unmarshal(data["total_count"], &count) != nil || count == nil || *count < 0 || page > 1 && total != *count {
			return false
		}
		total = *count
		received := (page-1)*size + len(rows)
		if len(rows) > size || received > total {
			return false
		}
		if received == total {
			return complete
		}
		if len(rows) < size {
			return false
		}
	}
	return false
}

func compareCIJob(a, b CIJob) int {
	return cmp.Or(cmp.Compare(a.Repository, b.Repository), cmp.Compare(a.RunID, b.RunID), cmp.Compare(a.Attempt, b.Attempt), cmp.Compare(a.ID, b.ID))
}

func ciPhase(status string) int {
	switch status {
	case "queued":
		return 1
	case "in_progress":
		return 2
	case "completed":
		return 3
	}
	return 0
}

// Sort each identity by observation time, then by lifecycle phase. A
// regression can invalidate coverage but cannot undo a later phase.
func reduceCIDemand(coverage map[string]CICoverage, jobs []CIJob) CIDemand {
	coverage = maps.Clone(coverage)
	result := CIDemand{Coverage: coverage}
	jobs = slices.Clone(jobs)
	slices.SortFunc(jobs, func(a, b CIJob) int {
		if c := cmp.Or(compareCIJob(a, b), a.ObservedAt.Compare(b.ObservedAt), cmp.Compare(ciPhase(a.Status), ciPhase(b.Status))); c != 0 {
			return c
		}
		// Stable tie break for contradictory payloads at the same instant.
		return cmp.Compare(fmt.Sprintf("%#v", a), fmt.Sprintf("%#v", b))
	})
	for _, job := range jobs {
		unknown, ok := coverage[job.Repository]
		if !ok {
			return CIDemand{}
		}
		unknown.Complete = false
		if job.ObservedAt.After(unknown.ObservedAt) {
			coverage[job.Repository] = unknown
		}
		// A terminal status alone cannot establish when a job stopped.
		if job.ID <= 0 || job.RunID <= 0 || job.Attempt <= 0 || job.ObservedAt.IsZero() || ciPhase(job.Status) == 0 ||
			job.Status == "completed" && job.CompletedAt.IsZero() ||
			job.Status != "completed" && !job.CompletedAt.IsZero() ||
			job.CompletedAt.After(job.ObservedAt) ||
			!job.StartedAt.IsZero() && job.StartedAt.Before(job.CreatedAt) ||
			!job.CompletedAt.IsZero() && (job.CompletedAt.Before(job.CreatedAt) || job.CompletedAt.Before(job.StartedAt)) {
			coverage[job.Repository] = unknown
			continue
		}
		n := len(result.Jobs)
		if n == 0 || compareCIJob(result.Jobs[n-1], job) != 0 {
			result.Jobs = append(result.Jobs, job)
			continue
		}
		prior := result.Jobs[n-1]
		if prior.ObservedAt.Equal(job.ObservedAt) && !reflect.DeepEqual(prior, job) {
			coverage[job.Repository] = unknown
		}
		// GitHub timestamps have second precision. A completion predating
		// the last active observation is contradictory evidence.
		staleCompletion := job.Status == "completed" && prior.Status != "completed" &&
			(job.ObservedAt.Equal(prior.ObservedAt) || job.CompletedAt.Before(prior.ObservedAt.Truncate(time.Second)))
		if ciPhase(job.Status) < ciPhase(prior.Status) || staleCompletion {
			coverage[job.Repository] = unknown
			continue
		}
		if !prior.CreatedAt.IsZero() && !job.CreatedAt.IsZero() && !prior.CreatedAt.Equal(job.CreatedAt) ||
			!prior.StartedAt.IsZero() && !job.StartedAt.IsZero() && !prior.StartedAt.Equal(job.StartedAt) {
			coverage[job.Repository] = unknown
			continue
		}
		if len(job.Labels) == 0 {
			job.Labels = prior.Labels
		}
		if job.RunnerGroup == "" {
			job.RunnerGroup = prior.RunnerGroup
		}
		if job.CreatedAt.IsZero() {
			job.CreatedAt = prior.CreatedAt
		}
		if job.StartedAt.IsZero() {
			job.StartedAt = prior.StartedAt
		}

		result.Jobs[n-1] = job
	}
	counts := &result.LastKnown
	for _, job := range result.Jobs {
		switch job.Status {
		case "queued":
			counts.Queued++
		case "in_progress":
			counts.Running++
		}
	}
	if len(coverage) == 0 {
		return result
	}
	for _, repo := range result.Coverage {
		if !repo.Complete || repo.ObservedAt.IsZero() {
			return result
		}
	}
	result.Total = counts
	return result
}
