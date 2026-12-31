package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const archiveRepo = "https://github.com/acme/widgets"
const archiveHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const archiveBranch = "worker-branch"

var archiveClockNow = time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)

// archiveFixture is one session row and its pull-request listing.
type archiveFixture struct {
	id, kind, activity, status, readiness string
	idleFor                               time.Duration
	prs, linked                           []string
	unprompted                            bool
}

// archiveWorker is a worker that read idle ten minutes ago, verified ready.
func archiveWorker(id, status string, prs ...string) archiveFixture {
	return archiveFixture{id: id, kind: "worker", activity: "idle", status: status, readiness: "ready", idleFor: 10 * time.Minute, prs: prs}
}

func archivePRURL(i int) string {
	return fmt.Sprintf("%s/pull/%d", archiveRepo, i+9)
}

func (f archiveFixture) sessionJSON() string {
	row := map[string]any{
		"id": f.id, "projectId": "demo", "kind": f.kind,
		"activity":     map[string]any{"state": f.activity, "lastActivityAt": archiveClockNow.Add(-f.idleFor)},
		"isTerminated": false, "createdAt": archiveClockNow.Add(-time.Hour), "updatedAt": archiveClockNow,
		"status": f.status, "statusReadiness": f.readiness, "provisionState": "ready",
	}
	if !f.unprompted {
		row["lastUserMessageAt"] = archiveClockNow.Add(-time.Hour)
	}
	b, _ := json.Marshal(row)
	return string(b)
}

func (f archiveFixture) listingJSON() string {
	prs := make([]map[string]any, len(f.prs))
	for i, state := range f.prs {
		prs[i] = map[string]any{"url": archivePRURL(i), "number": i + 9, "state": state, "headSha": archiveHead, "sourceBranch": archiveBranch, "stateChangedAt": archiveClockNow.Add(-time.Minute)}
	}
	linked := make([]map[string]any, len(f.linked))
	for i, state := range f.linked {
		linked[i] = map[string]any{"url": archivePRURL(len(f.prs) + i), "number": len(f.prs) + i + 9, "state": state}
	}
	b, _ := json.Marshal(map[string]any{"sessionId": f.id, "prs": prs, "linkedPrs": linked})
	return string(b)
}

// archiveDaemon serves the session reads the dry-run makes and records every
// request. A request that could change anything is counted and refused.
type archiveDaemon struct {
	mu             sync.Mutex
	requests       []string
	mutations      int
	list           []string
	byID           map[string]string
	prReads        map[string][]string
	failPRs        map[string]bool
	workspaceReads map[string][]string
	// onPRRead runs before a pull-request listing is answered.
	onPRRead func()
}

// archiveMutation reports whether a request could change anything. The root
// command's own telemetry ping, which every ao invocation sends before its
// command runs, is the one non-read it lets through.
func archiveMutation(request string) bool {
	return !strings.HasPrefix(request, "GET ") && !strings.Contains(request, "/internal/telemetry/")
}

func newArchiveDaemon(t *testing.T, fixtures ...archiveFixture) (*archiveDaemon, *httptest.Server) {
	t.Helper()
	d := &archiveDaemon{byID: map[string]string{}, prReads: map[string][]string{}, failPRs: map[string]bool{}, workspaceReads: map[string][]string{}}
	for _, f := range fixtures {
		d.list = append(d.list, f.sessionJSON())
		d.byID[f.id] = f.sessionJSON()
		d.prReads[f.id] = []string{f.listingJSON()}
		d.workspaceReads[f.id] = []string{archiveWorkspaceJSON(f.id, archiveHead, false)}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.requests = append(d.requests, requestLogEntry(r))
		mutating := archiveMutation(requestLogEntry(r))
		if mutating {
			d.mutations++
		}
		body, status := d.response(r)
		onPRRead := d.onPRRead
		d.mu.Unlock()
		if mutating {
			http.Error(w, "a dry-run must not mutate", http.StatusInternalServerError)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/pr") && onPRRead != nil {
			onPRRead()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return d, srv
}

// response answers one read under the daemon lock. Successive reads of a
// session's pull requests step through what the test queued, and the last one
// repeats.
func (d *archiveDaemon) response(r *http.Request) (string, int) {
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/api/v1/sessions") {
		return http.StatusText(http.StatusNotFound), http.StatusNotFound
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/sessions")
	if id == "" {
		return `{"sessions":[` + strings.Join(d.list, ",") + `]}`, http.StatusOK
	}
	id = strings.TrimPrefix(id, "/")
	if strings.HasSuffix(id, "/workspace/archive-proof") {
		id = strings.TrimSuffix(id, "/workspace/archive-proof")
		reads := d.workspaceReads[id]
		if len(reads) == 0 {
			return `{"sessionId":"` + id + `"}`, http.StatusOK
		}
		if len(reads) > 1 {
			d.workspaceReads[id] = reads[1:]
		}
		return reads[0], http.StatusOK
	}
	if strings.HasSuffix(id, "/pr") {
		id = strings.TrimSuffix(id, "/pr")
		if d.failPRs[id] {
			return `{"error":"internal_error","code":"INTERNAL","message":"pull requests unavailable"}`, http.StatusInternalServerError
		}
		reads := d.prReads[id]
		if len(reads) == 0 {
			return `{"sessionId":"` + id + `","prs":[],"linkedPrs":[]}`, http.StatusOK
		}
		if len(reads) > 1 {
			d.prReads[id] = reads[1:]
		}
		return reads[0], http.StatusOK
	}
	row, ok := d.byID[id]
	if !ok {
		return `{"error":"not_found","code":"SESSION_NOT_FOUND","message":"Unknown session"}`, http.StatusNotFound
	}
	return `{"session":` + row + `}`, http.StatusOK
}

// change moves the daemon to the state a recheck should read.
func (d *archiveDaemon) change(apply func(*archiveDaemon)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	apply(d)
}

func (d *archiveDaemon) requestCount(request string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, seen := range d.requests {
		if seen == request {
			n++
		}
	}
	return n
}

func archiveRowsByID(t *testing.T, out string) map[string]archiveRow {
	t.Helper()
	var res archiveOutput
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode --json output %q: %v", out, err)
	}
	rows := make(map[string]archiveRow, len(res.Data))
	for _, row := range res.Data {
		if _, dup := rows[row.SessionID]; dup {
			t.Fatalf("session %s is listed twice: %s", row.SessionID, out)
		}
		rows[row.SessionID] = row
	}
	return rows
}

// The dry-run judges every live worker with a reason, confirms each candidate
// on a second read, and sends the daemon nothing but reads (fork issue #532).
func TestSessionArchive_DryRunJudgesWorkersAndMutatesNothing(t *testing.T) {
	cfg := setConfigEnv(t)
	d, srv := newArchiveDaemon(t,
		archiveWorker("w-done", "merged", "merged"),
		archiveWorker("w-vanished", "merged", "merged"),
		archiveWorker("w-idle-open", "pr_open", "open"),
		archiveWorker("w-idle-draft", "draft", "draft"),
		archiveWorker("w-idle-several", "pr_open", "merged", "open"),
		archiveWorker("w-reopened", "idle", "merged"),
		archiveWorker("w-started", "idle", "merged"),
		archiveFixture{"w-working", "worker", "active", "working", "ready", 0, nil, nil, false},
		archiveFixture{"w-waiting", "worker", "waiting_input", "needs_input", "ready", 0, nil, nil, false},
		archiveFixture{"w-unverified", "worker", "idle", "idle", "unavailable", 10 * time.Minute, nil, nil, false},
		archiveFixture{"w-unknown", "worker", "idle", "paused", "ready", 10 * time.Minute, nil, nil, false},
		archiveWorker("w-pr-failed", "merged", "merged"),
		archiveWorker("w-pr-partial", "merged", "merged"),
		archiveWorker("w-pr-missing", "merged", "merged"),
		archiveWorker("w-pr-swapped", "merged", "merged"),
		archiveFixture{"w-linked", "worker", "idle", "merged", "ready", 10 * time.Minute, []string{"merged"}, []string{""}, false},
		archiveFixture{"w-fresh", "worker", "idle", "idle", "ready", 30 * time.Second, nil, nil, false},
		archiveFixture{"w-no-prompt", "worker", "idle", "idle", "ready", 10 * time.Minute, nil, nil, true},
		archiveFixture{"o-1", "orchestrator", "idle", "idle", "ready", 10 * time.Minute, nil, nil, false},
	)
	d.change(func(d *archiveDaemon) {
		delete(d.byID, "w-vanished")
		d.failPRs["w-pr-failed"] = true
		// Successful HTTP reads still need both lists and the requested worker's ID.
		partial := d.prReads["w-pr-partial"][0]
		d.prReads["w-pr-partial"][0] = strings.Replace(partial, `"linkedPrs":[],`, "", 1)
		d.prReads["w-pr-missing"][0] = `{"sessionId":"w-pr-missing","linkedPrs":[]}`
		d.prReads["w-pr-swapped"] = append(d.prReads["w-pr-swapped"], d.prReads["w-done"][0])
		d.prReads["w-reopened"] = []string{archiveWorker("w-reopened", "idle", "merged").listingJSON(), archiveWorker("w-reopened", "pr_open", "open").listingJSON()}
		d.byID["w-started"] = archiveFixture{"w-started", "worker", "active", "working", "ready", 0, nil, nil, false}.sessionJSON()
	})
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, Deps{Now: func() time.Time { return archiveClockNow }},
		"session", "archive", "--dry-run", "--json", "--project", "demo")
	if err != nil {
		t.Fatalf("session archive --dry-run failed: %v\nstderr=%s", err, errOut)
	}
	want := map[string]string{
		"w-done":         "eligible",
		"w-vanished":     "snapshot_stale",
		"w-idle-open":    "open_pr",
		"w-idle-draft":   "draft_pr",
		"w-idle-several": "open_pr",
		"w-reopened":     "open_pr",
		"w-started":      "active",
		"w-working":      "active",
		"w-waiting":      "waiting",
		"w-unverified":   "status_unverified",
		"w-unknown":      "unknown",
		"w-pr-failed":    "prs_incomplete",
		"w-pr-partial":   "prs_incomplete",
		"w-pr-missing":   "prs_incomplete",
		"w-pr-swapped":   "prs_incomplete",
		"w-linked":       "pr_state_unknown",
		"w-fresh":        "not_settled",
		"w-no-prompt":    "no_prompt",
		"o-1":            "not_worker",
	}
	rows := archiveRowsByID(t, out)
	if len(rows) != len(want) {
		t.Fatalf("%d rows, want %d:\n%s", len(rows), len(want), out)
	}
	for id, reason := range want {
		if rows[id].Reason != reason {
			t.Errorf("%s: reason = %q (%s), want %q", id, rows[id].Reason, rows[id].Detail, reason)
		}
	}
	eligible, rechecked := 0, 0
	for id, row := range rows {
		if row.Eligible {
			eligible++
			if row.Reason != "eligible" {
				t.Errorf("%s is eligible with reason %q", id, row.Reason)
			}
		}
		if row.Rechecked {
			rechecked++
		}
	}
	// The positive control is eligible exactly once, and only a candidate that
	// passed the first read is read again.
	if eligible != 1 || rows["w-done"].Eligible != true || rechecked != 5 {
		t.Fatalf("eligible = %d, rechecked = %d; want 1 and 5:\n%s", eligible, rechecked, out)
	}
	if detail := rows["w-idle-open"].Detail; detail != archivePRURL(0) {
		t.Errorf("open_pr detail = %q, want the open pull request's URL", detail)
	}

	d.mu.Lock()
	requests, mutations := append([]string(nil), d.requests...), d.mutations
	d.mu.Unlock()
	if mutations != 0 {
		t.Fatalf("dry-run sent %d mutating request(s): %q", mutations, requests)
	}
	for _, request := range requests {
		if archiveMutation(request) {
			t.Errorf("dry-run sent %q, which is not a read", request)
		}
	}
	for request, n := range map[string]int{
		"GET /api/v1/sessions?active=true&project=demo": 1,
		"GET /api/v1/sessions/w-working/pr":             1,
		"GET /api/v1/sessions/w-working":                0,
		"GET /api/v1/sessions/w-done/pr":                2,
		"GET /api/v1/sessions/w-done":                   1,
	} {
		if got := d.requestCount(request); got != n {
			t.Errorf("%s sent %d times, want %d", request, got, n)
		}
	}
}

// A decision may not rest on an old read: when the clock has moved past the
// snapshot's max age, every candidate is stale and nothing is read again.
func TestSessionArchive_DryRunRefusesAStaleSnapshot(t *testing.T) {
	cfg := setConfigEnv(t)
	_, srv := newArchiveDaemon(t, archiveWorker("w-done", "merged", "merged"), archiveWorker("w-open", "pr_open", "open"))
	writeRunFileFor(t, cfg, srv)

	calls := 0
	clock := func() time.Time {
		calls++
		return archiveClockNow.Add(time.Duration(calls) * (domain.ArchiveSnapshotMaxAge + time.Second))
	}
	out, errOut, err := executeCLI(t, Deps{Now: clock}, "session", "archive", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("session archive --dry-run failed: %v\nstderr=%s", err, errOut)
	}
	rows := archiveRowsByID(t, out)
	for id, row := range rows {
		if row.Reason != "snapshot_stale" || row.Rechecked || row.Eligible {
			t.Errorf("%s: %+v, want a stale snapshot that is not read again", id, row)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("%d rows, want 2:\n%s", len(rows), out)
	}
}

// A run interrupted after the candidate list fails; it does not report every
// worker as incomplete.
func TestSessionArchive_InterruptedRunFails(t *testing.T) {
	cfg := setConfigEnv(t)
	d, srv := newArchiveDaemon(t, archiveWorker("w-done", "merged", "merged"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.change(func(d *archiveDaemon) { d.onPRRead = cancel })
	writeRunFileFor(t, cfg, srv)

	deps := Deps{Now: func() time.Time { return archiveClockNow }}.withDefaults()
	rows, err := (&commandContext{deps: deps}).archivePlan(ctx, "")
	if !errors.Is(err, context.Canceled) || rows != nil {
		t.Fatalf("rows = %v, err = %v; want the canceled run reported as an error", rows, err)
	}
}

func TestSessionArchive_DryRunListsReasonsAsText(t *testing.T) {
	cfg := setConfigEnv(t)
	_, srv := newArchiveDaemon(t,
		archiveWorker("w-done", "merged", "merged"),
		archiveWorker("w-open", "pr_open", "open"),
		archiveFixture{"w-work", "worker", "active", "working", "ready", 0, nil, nil, false},
	)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, Deps{Now: func() time.Time { return archiveClockNow }}, "session", "archive", "--dry-run")
	if err != nil {
		t.Fatalf("session archive --dry-run failed: %v\nstderr=%s", err, errOut)
	}
	want := []string{
		"auto-archive dry-run: 3 live sessions checked, 1 eligible, 2 skipped; nothing was archived",
		"eligible, read again and confirmed:",
		"  w-done  eligible  demo",
		"skipped:",
		"  w-open  open_pr  " + archivePRURL(0),
		"  w-work  active   activity=active",
	}
	if lines := strings.Split(strings.TrimRight(out, "\n"), "\n"); !reflect.DeepEqual(lines, want) {
		t.Fatalf("output = %q, want %q", lines, want)
	}
}

func TestSessionArchive_DryRunWithNoLiveSession(t *testing.T) {
	cfg := setConfigEnv(t)
	_, srv := newArchiveDaemon(t)
	writeRunFileFor(t, cfg, srv)

	out, _, err := executeCLI(t, Deps{}, "session", "archive", "--dry-run")
	if err != nil || out != "no live sessions; nothing was archived\n" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

// Only the dry-run exists: without the flag the command is a usage error and
// reaches no session route at all.
func TestSessionArchive_WithoutDryRunIsAUsageError(t *testing.T) {
	cfg := setConfigEnv(t)
	d, srv := newArchiveDaemon(t, archiveWorker("w-done", "merged", "merged"))
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{}, "session", "archive")
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--dry-run") {
		t.Fatalf("err = %v (exit %d), want a usage error naming --dry-run", err, ExitCode(err))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, request := range d.requests {
		if strings.HasPrefix(request, "GET /api/v1/") {
			t.Fatalf("a refused run reached the daemon: %q in %q", request, d.requests)
		}
	}
}

func archiveWorkspaceJSON(id, head string, dirty bool) string {
	b, _ := json.Marshal(map[string]any{"sessionId": id, "archiveGit": map[string]any{"headSha": head, "branch": archiveBranch, "dirty": dirty, "originRepository": "github://github.com/acme/widgets", "verifiedPrUrl": archivePRURL(0)}})
	return string(b)
}

// #577: local work must not be stranded by an idle/old-PR verdict.
func TestSessionArchive_DirtyWorktreeCannotBeEligible(t *testing.T) {
	cfg := setConfigEnv(t)
	d, srv := newArchiveDaemon(t,
		archiveWorker("w-dirty", "idle"), archiveWorker("w-new-commit", "merged", "merged"),
		archiveWorker("w-unknown", "idle", "merged"), archiveWorker("w-empty", "idle"),
		archiveWorker("w-clean", "merged", "merged"), archiveWorker("w-race", "merged", "merged"),
		archiveWorker("w-missing-dirty", "merged", "merged"))
	d.workspaceReads["w-dirty"] = []string{archiveWorkspaceJSON("w-dirty", archiveHead, true)}
	d.workspaceReads["w-new-commit"] = []string{archiveWorkspaceJSON("w-new-commit", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", false)}
	delete(d.workspaceReads, "w-unknown")
	d.workspaceReads["w-race"] = []string{archiveWorkspaceJSON("w-race", archiveHead, false), archiveWorkspaceJSON("w-race", archiveHead, true)}
	d.workspaceReads["w-missing-dirty"] = []string{`{"sessionId":"w-missing-dirty","archiveGit":{"headSha":"` + archiveHead + `","branch":"` + archiveBranch + `"}}`}
	writeRunFileFor(t, cfg, srv)
	out, errOut, err := executeCLI(t, Deps{Now: func() time.Time { return archiveClockNow }}, "session", "archive", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("dry run: %v %s", err, errOut)
	}
	rows := archiveRowsByID(t, out)
	for id, want := range map[string]string{"w-dirty": "dirty_worktree", "w-new-commit": "result_unverified", "w-unknown": "workspace_unverified", "w-empty": "result_unverified", "w-clean": "eligible", "w-race": "dirty_worktree", "w-missing-dirty": "workspace_unverified"} {
		if row := rows[id]; row.Reason != want || row.Eligible != (want == "eligible") {
			t.Errorf("%s: %+v, want %s", id, row, want)
		}
	}
	if !rows["w-race"].Rechecked {
		t.Fatal("dirty race was not rechecked")
	}
}
