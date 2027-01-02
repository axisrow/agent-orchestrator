package github

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

func ciResponse(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

const ciRunsPath = "/repos/acme/app/actions/runs"
const ciJobsPath = ciRunsPath + "/7/jobs"
const ciEmptyRuns = `{"total_count":0,"workflow_runs":[]}`

func ciRunning(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("status") == "in_progress" {
		ciResponse(ciRuns)(w, r)
		return
	}
	ciResponse(ciEmptyRuns)(w, r)
}

const ciRuns = `{"total_count":1,"workflow_runs":[{"id":7,"run_attempt":2}]}`
const ciActive = `{"run_id":7,"id":9,"run_attempt":1,"status":"in_progress","labels":["self-hosted","Linux","x64"],"runner_group_name":"heavy","created_at":"2026-01-02T03:04:05Z","started_at":"2026-01-02T03:04:08Z"}`

func TestObserveCIDemand(t *testing.T) {
	f := newFakeGH(t)
	p := newProviderForTest(t, f)
	for _, repo := range []string{"app", "lib"} {
		path := "/repos/acme/" + repo + "/actions/runs"
		f.on("GET", path, ciRunning)
		f.on("GET", path+"/7/jobs", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("filter") != "all" {
				t.Errorf("missing all attempts: %v", r.URL)
			}
			ciResponse(`{"total_count":2,"jobs":[`+ciActive+`,{"run_id":7,"id":9,"run_attempt":2,"status":"queued","labels":["custom"]}]}`)(w, r)
		})
	}
	got, err := p.ObserveCIDemand(ctx(), "Acme", []string{"acme/lib", "ACME/App", "acme/app"}, nil)
	if err != nil || len(f.calls()) != 12 || len(got.Jobs) != 4 || got.Total == nil || *got.Total != (CICounts{Queued: 2, Running: 2}) {
		t.Fatalf("%+v %v", got, err)
	}
	first := got.Jobs[0]
	if first.Repository != "acme/app" || first.Attempt != 1 || first.OS() != "linux" || first.RunnerGroup != "heavy" || first.StartedAt.Sub(first.CreatedAt) != 3*time.Second || first.ObservedAt.IsZero() || got.Jobs[1].OS() != "unknown" || got.Jobs[2].Repository != "acme/lib" {
		t.Fatalf("%+v", got.Jobs)
	}
}

func TestObserveCIDemandScope(t *testing.T) {
	f := newFakeGH(t)
	p := newProviderForTest(t, f)
	for _, bad := range []string{"other/app", "acme/..", "acme/x/y", "acme/", "acme/xx?", "acme/%2f", "app"} {
		if _, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app", bad}, nil); err == nil {
			t.Errorf("allowed %q", bad)
		}
	}
	if _, err := p.ObserveCIDemand(ctx(), "acme", nil, nil); err == nil {
		t.Fatal("empty inventory")
	}
	if _, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app"}, []CIJob{{Repository: "other/repo"}}); err == nil {
		t.Fatal("foreign history")
	}
	if len(f.calls()) != 0 {
		t.Fatal(f.calls())
	}
	f.on("GET", ciRunsPath, ciResponse(`{"total_count":1,"workflow_runs":[{"repository":{"full_name":"other/app"},"id":7,"run_attempt":2}]}`))
	got, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app"}, nil)
	if err != nil || got.Total != nil || len(f.calls()) != 5 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestObserveCIDemandUnknown(t *testing.T) {
	for name, body := range map[string]string{
		"disappeared":        `{"total_count":0,"jobs":[]}`,
		"foreign html":       `{"total_count":1,"jobs":[{"run_id":7,"id":9,"run_attempt":1,"status":"completed","html_url":"https://github.com/other/app/actions/runs/7/job/9"}]}`,
		"foreign nested":     `{"total_count":1,"jobs":[{"repository":{"full_name":"other/app"},"run_id":7,"id":9,"run_attempt":1,"status":"completed"}]}`,
		"missing count":      `{"jobs":[]}`,
		"missing page":       `{"total_count":2,"jobs":[` + ciActive + `]}`,
		"missing jobs":       `{"total_count":0}`,
		"malformed":          `{"total_count":1,"jobs":[null]}`,
		"missing completion": `{"total_count":1,"jobs":[{"run_id":7,"id":9,"run_attempt":1,"status":"completed"}]}`,
		"bad timestamp":      `{"total_count":1,"jobs":[{"run_id":7,"id":9,"run_attempt":1,"status":"completed","completed_at":"bad"}]}`,
		"unknown status":     `{"total_count":1,"jobs":[{"run_id":7,"id":9,"run_attempt":1,"status":"waiting"}]}`,
		"missing attempt":    `{"total_count":1,"jobs":[{"run_id":7,"id":9,"status":"completed"}]}`,
		"wrong run":          `{"total_count":1,"jobs":[{"run_id":8,"id":9,"run_attempt":1,"status":"completed"}]}`,
		"wrong repo":         `{"total_count":1,"jobs":[{"run_id":7,"id":9,"run_attempt":1,"status":"completed","run_url":"https://api.github.com/repos/other/app/actions/runs/7"}]}`,
		"duplicate":          `{"total_count":2,"jobs":[` + ciActive + `,` + ciActive + `]}`,
		"unavailable":        "",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGH(t)
			p := newProviderForTest(t, f)
			f.on("GET", ciRunsPath, ciRunning)
			f.on("GET", ciJobsPath, ciResponse(`{"total_count":1,"jobs":[`+ciActive+`]}`))
			observe := func(prev []CIJob) CIDemand {
				got, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app"}, prev)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			first := observe(nil)
			if first.Total == nil || first.Total.Running != 1 {
				t.Fatal(first)
			}
			if body == "" {
				f.on("GET", ciJobsPath, http.NotFound)
			} else {
				f.on("GET", ciJobsPath, ciResponse(body))
			}
			got := observe(first.Jobs)
			if got.Total != nil || got.Coverage["acme/app"].Complete || len(got.Jobs) != 1 || got.Jobs[0].Status != "in_progress" {
				t.Fatal(got)
			}
		})
	}
}

func TestReduceCIDemand(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	coverage := map[string]CICoverage{"acme/app": {ObservedAt: at.Add(time.Hour), Complete: true}}
	queued := CIJob{Repository: "acme/app", ObservedAt: at, ID: 3, RunID: 2, Attempt: 1, Status: "queued", Labels: []string{"macos-latest"}}
	running := queued
	running.ObservedAt = at.Add(time.Minute)
	running.Status = "in_progress"
	running.Labels = nil
	done := running
	done.Status = "completed"
	done.ObservedAt = at.Add(2 * time.Minute)
	done.CompletedAt = done.ObservedAt
	stale := queued
	stale.ObservedAt = at.Add(3 * time.Minute)
	conflict := running
	conflict.ObservedAt = queued.ObservedAt
	for _, tc := range []struct {
		jobs   []CIJob
		status string
		counts *CICounts
	}{
		{[]CIJob{queued, queued}, "queued", &CICounts{Queued: 1}},
		{[]CIJob{running, queued}, "in_progress", &CICounts{Running: 1}},
		{[]CIJob{done, queued, running}, "completed", &CICounts{}},
		{[]CIJob{queued, stale, running}, "in_progress", nil},
		{[]CIJob{queued, done, stale}, "completed", nil},
		{[]CIJob{queued, conflict}, "in_progress", nil},
	} {
		got := reduceCIDemand(coverage, slices.Clone(tc.jobs))
		slices.Reverse(tc.jobs)
		rev := reduceCIDemand(coverage, tc.jobs)
		if !reflect.DeepEqual(got, rev) || !reflect.DeepEqual(got.Total, tc.counts) || len(got.Jobs) != 1 || got.Jobs[0].Status != tc.status || got.Jobs[0].OS() != "macos" {
			t.Fatalf("%+v => %+v", tc, got)
		}
	}
}

func TestObserveCIDemandPagination(t *testing.T) {
	f := newFakeGH(t)
	p := newProviderForTest(t, f)
	f.on("GET", ciRunsPath, ciRunning)
	failed := true
	f.on("GET", ciJobsPath, func(w http.ResponseWriter, r *http.Request) {
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page < 1 || page > 2 {
			t.Errorf("unexpected page %v", r.URL)
			http.NotFound(w, r)
			return
		}
		if page == 2 && failed {
			http.NotFound(w, r)
			return
		}
		jobs := []map[string]any{}
		for i := (page-1)*100 + 1; i <= min(page*100, 101); i++ {
			jobs = append(jobs, map[string]any{"run_id": 7, "id": i, "run_attempt": 1, "status": "queued"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "jobs": jobs})
	})
	now := time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC)
	collect := func() CIDemand {
		got, err := collectCIDemand(ctx(), p.client, "acme", []string{"acme/app"}, nil, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	partial := collect()
	if partial.Total != nil || partial.LastKnown.Queued != 100 || partial.Jobs[0].ObservedAt != now || partial.Coverage["acme/app"].ObservedAt != now {
		t.Fatalf("%+v", partial.Coverage)
	}
	failed = false
	full := collect()
	if full.Total == nil || full.Total.Queued != 101 || full.Jobs[0].OS() != "unknown" {
		t.Fatalf("%+v", full.Coverage)
	}
}

func TestObserveCIDemandTransitions(t *testing.T) {
	f := newFakeGH(t)
	p := newProviderForTest(t, f)
	f.on("GET", ciRunsPath, ciRunning)
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var previous []CIJob
	for _, tc := range []struct {
		status   string
		counts   CICounts
		complete bool
	}{
		{"queued", CICounts{Queued: 1}, true},
		{"in_progress", CICounts{Running: 1}, true},
		{"completed", CICounts{}, true},
		{"in_progress", CICounts{}, false},
	} {
		now = now.Add(time.Minute)
		terminal := ""
		if tc.status == "completed" {
			terminal = `,"completed_at":"` + now.Format(time.RFC3339) + `"`
			f.on("GET", ciRunsPath, ciResponse(ciEmptyRuns))
		} else {
			f.on("GET", ciRunsPath, ciRunning)
		}
		f.on("GET", ciJobsPath, ciResponse(`{"total_count":1,"jobs":[{"run_id":7,"id":9,"run_attempt":1,"status":"`+tc.status+`"`+terminal+`}]}`))
		got, err := collectCIDemand(ctx(), p.client, "acme", []string{"acme/app"}, previous, func() time.Time { return now })
		if err != nil || got.LastKnown != tc.counts || (got.Total != nil) != tc.complete || len(got.Jobs) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		previous = got.Jobs
	}
}

func TestObserveCIDemandMixedCoverage(t *testing.T) {
	f := newFakeGH(t)
	p := newProviderForTest(t, f)
	f.on("GET", ciRunsPath, ciRunning)
	f.on("GET", ciJobsPath, ciResponse(`{"total_count":1,"jobs":[`+ciActive+`]}`))
	f.on("GET", "/repos/acme/missing/actions/runs", http.NotFound)
	got, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app", "acme/missing"}, nil)
	if err != nil || got.Total != nil || got.LastKnown.Running != 1 || !got.Coverage["acme/app"].Complete || got.Coverage["acme/missing"].Complete || len(got.Coverage) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestReduceCIDemandConflictingCompletion(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	coverage := map[string]CICoverage{"acme/app": {ObservedAt: at.Add(time.Hour), Complete: true}}
	running := CIJob{Repository: "acme/app", ObservedAt: at, ID: 3, RunID: 2, Attempt: 1, Status: "in_progress"}
	done := running
	done.Status = "completed"
	for _, offset := range []time.Duration{0, time.Minute} {
		done.ObservedAt = at.Add(offset)
		done.CompletedAt = at.Add(-offset)
		got := reduceCIDemand(coverage, []CIJob{done, running})
		if got.Total != nil || got.LastKnown.Running != 1 || got.Jobs[0].ObservedAt != at {
			t.Fatalf("%+v", got)
		}
	}
}

func TestObserveCIDemandActiveFilters(t *testing.T) {
	for _, tc := range []struct {
		name            string
		active, missing bool
	}{
		{"empty", false, false},
		{"queued to running", true, false},
		{"missing filter", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			p := newProviderForTest(t, f)
			statuses := []string{}
			f.on("GET", ciRunsPath, func(w http.ResponseWriter, r *http.Request) {
				status := r.URL.Query().Get("status")
				statuses = append(statuses, status)
				body := ciEmptyRuns
				switch status {
				case "", "completed":
					body = `{"total_count":8020,"workflow_runs":[{"id":123,"status":"completed","run_attempt":1}]}`
				case "queued", "in_progress":
					if tc.active {
						body = ciRuns
					}
				case "waiting":
					if tc.missing {
						body = `{"total_count":1,"workflow_runs":[]}`
					}
				}
				ciResponse(body)(w, r)
			})
			f.on("GET", ciJobsPath, ciResponse(`{"total_count":1,"jobs":[`+ciActive+`]}`))
			got, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app"}, nil)
			slices.Sort(statuses)
			want := 0
			if tc.active {
				want = 1
			}
			if err != nil || !slices.Equal(statuses, []string{"in_progress", "pending", "queued", "requested", "waiting"}) || f.callsTo("GET", ciJobsPath) != want || got.LastKnown.Running != want ||
				(got.Total == nil) != tc.missing || got.Coverage["acme/app"].Complete == tc.missing {
				t.Fatalf("filters %v result %+v error %v", statuses, got, err)
			}
		})
	}
}

func TestObserveCIDemandBudget(t *testing.T) {
	f := newFakeGH(t)
	p := newProviderForTest(t, f)
	var runs []map[string]int
	for id := 1; id <= 16; id++ {
		runs = append(runs, map[string]int{"id": id, "run_attempt": 1})
		f.on("GET", ciRunsPath+"/"+strconv.Itoa(id)+"/jobs", ciResponse(`{"total_count":0,"jobs":[]}`))
	}
	f.on("GET", ciRunsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("status") != "queued" {
			ciResponse(ciEmptyRuns)(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	})
	got, err := p.ObserveCIDemand(ctx(), "acme", []string{"acme/app"}, nil)
	if err != nil || got.Total != nil || got.Coverage["acme/app"].Complete || len(f.calls()) != 20 {
		t.Fatalf("calls %d result %+v error %v", len(f.calls()), got, err)
	}
}

func TestReduceCIDemandInvalidCompletionTime(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	coverage := map[string]CICoverage{"acme/app": {ObservedAt: at.Add(time.Hour), Complete: true}}
	for _, status := range []string{"queued", "in_progress"} {
		prior := CIJob{Repository: "acme/app", ObservedAt: at, ID: 3, RunID: 2, Attempt: 1, Status: status}
		done := prior
		done.Status = "completed"
		done.ObservedAt = at.Add(time.Minute)
		for _, stamp := range []time.Time{{}, at.Add(-time.Second), done.ObservedAt.Add(time.Second)} {
			done.CompletedAt = stamp
			got := reduceCIDemand(coverage, []CIJob{done, prior})
			if got.Total != nil || !reflect.DeepEqual(got.Jobs, []CIJob{prior}) {
				t.Fatalf("completion %v lost prior %v: %+v", stamp, prior, got)
			}
		}
	}
}
