package stateaudit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var auditNow = time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

// world is an in-memory AO: the session snapshots and terminal inventories in
// call order, and one screen per terminal.
type world struct {
	sessions  [][]Session
	terminals [][]Terminal
	screens   map[string]string // terminal ref -> viewport
	// exitedHosts and readErrs are keyed by terminal ref.
	exitedHosts map[string]bool
	readErrs    map[string]error
	// sessionErrs and inventoryErrs are keyed by the call's index.
	sessionErrs   map[int]error
	inventoryErrs map[int]error
	// tmuxPanes holds the handle of every session that has a tmux pane.
	tmuxPanes map[string]bool

	sessionCalls, inventoryCalls int
	reads                        []string // terminal refs read, in call order
}

// sources wires the world the way the live collector behaves: a session whose
// handle routes to tmux has a tmux pane when the world says so.
func (w *world) sources() Sources {
	sessions, terminals := w.sessions, w.terminals
	return Sources{
		Sessions: func(context.Context) ([]Session, error) {
			call := w.sessionCalls
			w.sessionCalls++
			if err := w.sessionErrs[call]; err != nil {
				return nil, err
			}
			return slices.Clone(pop(&sessions)), nil
		},
		Terminals: func(_ context.Context, list []Session) ([]Terminal, error) {
			call := w.inventoryCalls
			w.inventoryCalls++
			if err := w.inventoryErrs[call]; err != nil {
				return nil, err
			}
			all := slices.Clone(pop(&terminals))
			for _, s := range list {
				if w.tmuxPanes[s.Handle] {
					all = append(all, tmux(s.ID, s.Handle))
				}
			}
			return all, nil
		},
		Read: func(_ context.Context, t Terminal) (Screen, error) {
			w.reads = append(w.reads, t.Ref)
			if err := w.readErrs[t.Ref]; err != nil {
				return Screen{}, err
			}
			screen, ok := w.screens[t.Ref]
			if !ok {
				return Screen{}, &ReadError{Reason: "screen_not_read"}
			}
			return Screen{Text: screen, ChildAlive: !w.exitedHosts[t.Ref], Source: sourcePTY, ReadAt: auditNow}, nil
		},
		Now: func() time.Time { return auditNow },
	}
}

func worker(id, activity string) Session {
	status := map[string]string{"active": "working", "waiting_input": "needs_input", "blocked": "needs_input"}[activity]
	if status == "" {
		status = activity
	}
	return Session{
		ID: id, ProjectID: "demo", Kind: "worker", Mode: "tui", Harness: "claude-code",
		Handle: "ptyhost-v1:" + id, Status: status, Activity: activity, LastActivityAt: auditNow,
	}
}

func orchestrator(id, activity string) Session {
	s := worker(id, activity)
	s.Kind = kindOrchestrator
	return s
}

// standalone is a projectless session that holds no terminal handle.
func standalone(id, activity string) Session {
	s := worker(id, activity)
	s.ProjectID, s.Handle = "", ""
	return s
}

func withStatus(s Session, status string) Session { s.Status = status; return s }

func withHandle(s Session, handle string) Session { s.Handle = handle; return s }

func pty(id string) Terminal {
	return Terminal{SessionID: id, Kind: KindPTY, Ref: "pty " + id, Live: true}
}

// deadHost is a registry entry whose pty-host process is gone.
func deadHost(id string) Terminal {
	t := pty(id)
	t.Ref, t.Live = "pty dead "+id, false
	return t
}

func tmux(id, handle string) Terminal {
	return Terminal{SessionID: id, Kind: KindTMux, Ref: "tmux " + handle, Name: handle, Live: true}
}

// pop returns the next snapshot and holds the last one for further calls.
func pop[T any](snapshots *[][]T) []T {
	if len(*snapshots) == 0 {
		return nil
	}
	if len(*snapshots) > 1 {
		out := (*snapshots)[0]
		*snapshots = (*snapshots)[1:]
		return out
	}
	return (*snapshots)[0]
}

func runAudit(t *testing.T, w *world) *Report {
	t.Helper()
	report, err := Run(context.Background(), w.sources())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return report
}

func rowFor(t *testing.T, report *Report, id string) Row {
	t.Helper()
	for _, row := range report.Rows {
		if row.SessionID == id {
			return row
		}
	}
	t.Fatalf("no row for %q in %+v", id, report.Rows)
	return Row{}
}

// assertReconciled checks the totals a reader of the report relies on: every
// listed session is exactly one row, every row is counted once, and every
// terminal is either joined to a row or listed as unmatched.
func assertReconciled(t *testing.T, report *Report) {
	t.Helper()
	s := report.Summary
	seen, classRows := make(map[string]bool), 0
	for _, row := range report.Rows {
		if seen[row.SessionID] {
			t.Fatalf("session %q has two rows", row.SessionID)
		}
		seen[row.SessionID] = true
	}
	for class, n := range s.Sessions {
		classRows += n
		if n != countRows(report.Rows, func(r Row) bool { return r.Class == class }) {
			t.Fatalf("sessions[%s] = %d, rows of that class = %d", class, n, countRows(report.Rows, func(r Row) bool { return r.Class == class }))
		}
	}
	if len(s.Sessions) != 4 || classRows != len(report.Rows) {
		t.Fatalf("class counts %v do not add up to %d rows", s.Sessions, len(report.Rows))
	}
	total := 0
	for result, n := range s.Results {
		total += n
		if n != countRows(report.Rows, func(r Row) bool { return r.Result == result }) {
			t.Fatalf("results[%s] = %d, rows with that result = %d", result, n, countRows(report.Rows, func(r Row) bool { return r.Result == result }))
		}
	}
	if len(s.Results) != 5 || total != len(report.Rows) {
		t.Fatalf("result counts %v do not add up to %d rows", s.Results, len(report.Rows))
	}
	if s.Terminals.Found != s.Terminals.Joined+s.Terminals.Unmatched || s.Terminals.Unmatched != len(report.Unmatched) {
		t.Fatalf("terminals do not reconcile: %+v, %d unmatched rows", s.Terminals, len(report.Unmatched))
	}
}

func countRows(rows []Row, keep func(Row) bool) int {
	n := 0
	for _, row := range rows {
		if keep(row) {
			n++
		}
	}
	return n
}

// assertCounts checks a summary counter against the wanted counts, treating a
// zero as absent: the summary names every bucket, the expectation only the
// ones that are used.
func assertCounts[K comparable](t *testing.T, what string, got, want map[K]int) {
	t.Helper()
	for key, n := range got {
		if n != want[key] {
			t.Fatalf("%s[%v] = %d, want %d (all %v)", what, key, n, want[key], got)
		}
	}
	for key, n := range want {
		if got[key] != n {
			t.Fatalf("%s[%v] = %d, want %d (all %v)", what, key, got[key], n, got)
		}
	}
}

// auditFixtures are the audit's own labeled cases: one session, what AO says
// about it, and what its terminal shows. The set is not shared with the
// detector's tests.
var auditFixtures = []struct {
	label   string
	session Session
	// terminal is the session's inventory entry; nil selects a live pty-host
	// unless noTerminal is set.
	terminal   *Terminal
	noTerminal bool
	// screen is the viewport the terminal rendered.
	screen   string
	exited   bool  // the pty-host reports that its command exited
	readErr  error // the terminal could not be read
	want     Result
	wantCode string
	wantWhy  []string
}{
	{
		label:   "real current 429 hidden by Idle and an open PR",
		session: withStatus(worker("s", "idle"), "mergeable"),
		screen:  idleViewport(limitBanner),
		want:    ResultMissedState, wantCode: codeLimitBanner,
	},
	{
		label:   "real current 429 while AO waits for the user",
		session: worker("s", "waiting_input"),
		screen:  idleViewport(limitBanner),
		want:    ResultMatch, wantCode: codeLimitBanner,
	},
	{
		label:   "active worker printing synthetic 429 test text",
		session: worker("s", "active"),
		screen:  activeViewport("⏺ Bash(go test -run 429)\n" + quotedBanner),
		want:    ResultMatch, wantCode: codeActiveTurn,
	},
	{
		label:   "cleared historical 429 followed by a new running turn",
		session: worker("s", "active"),
		screen:  limitBanner + "\n❯ quota is back, continue\n⏺ Checking the mergeability again.\n✻ Resending… (esc to interrupt · 2s)\n" + screenRule + "\n❯\n" + screenRule,
		want:    ResultMatch, wantCode: codeActiveTurn,
	},
	{
		label:   "cleared historical 429 followed by a new finished turn",
		session: worker("s", "idle"),
		screen:  idleViewport(limitBanner + "\n❯ quota is back, continue\n⏺ Done — the remaining tests pass."),
		want:    ResultMatch, wantCode: codeIdleComposer,
	},
	{
		label:   "Idle worker that already delivered its report",
		session: withStatus(worker("s", "idle"), "mergeable"),
		screen:  idleViewport("❯ finish the task\n⏺ Report delivered. The PR is ready for review."),
		want:    ResultMatch, wantCode: codeIdleComposer,
	},
	{
		label:   "confirmed gate and test wait",
		session: worker("s", "active"),
		screen:  activeViewport("⏺ Bash(gh pr checks 7 --watch)\n  ⎿  ✓ build (12s)\n  ⎿  * e2e (running)"),
		want:    ResultMatch, wantCode: codeActiveTurn,
	},
	{
		label:   "pending check on an idle worker is not a wait",
		session: withStatus(worker("s", "idle"), "pr_open"),
		screen:  idleViewport("⏺ Opened the PR. CI is running."),
		want:    ResultMatch, wantCode: codeIdleComposer,
	},
	{
		label:   "ambiguous: an error frame that is not a limit",
		session: worker("s", "idle"),
		screen:  idleViewport(serverBanner),
		want:    ResultUnverified, wantCode: codeErrorBanner, wantWhy: []string{codeErrorBanner},
	},
	{
		label:   "ambiguous: a composer the reader cannot place",
		session: worker("s", "idle"),
		screen:  claudeViewport("", idleStatus, "❯ ", idleFooter) + strings.Repeat("  statusline row\n", 9),
		want:    ResultUnverified, wantCode: codeUnrecognized, wantWhy: []string{codeUnrecognized},
	},
	{
		label:   "unavailable: nothing listens at the pty-host",
		session: worker("s", "idle"),
		readErr: &ReadError{Reason: "host_unreachable"},
		want:    ResultUnverified, wantWhy: []string{"host_unreachable"},
	},
	{
		label:   "unavailable: the screen read timed out",
		session: worker("s", "idle"),
		readErr: &ReadError{Reason: "screen_read_timeout", Err: context.DeadlineExceeded},
		want:    ResultUnverified, wantWhy: []string{"screen_read_timeout"},
	},
	{
		label:   "unavailable: empty screen",
		session: worker("s", "idle"),
		screen:  "  \n\n",
		want:    ResultUnverified, wantCode: "screen_empty", wantWhy: []string{"screen_empty"},
	},
	{
		label:   "unavailable: harness without a screen reader",
		session: func() Session { s := worker("s", "idle"); s.Harness = "codex"; return s }(),
		screen:  activeViewport(""),
		want:    ResultUnverified, wantCode: codeReaderUnsupported, wantWhy: []string{codeReaderUnsupported},
	},
	{
		label:   "no terminal: listed idle session without a runtime",
		session: standalone("s", "idle"), noTerminal: true,
		want: ResultUnverified, wantWhy: []string{"no_runtime_handle"},
	},
	{
		label:   "no terminal: an idle chat session has no screen by design",
		session: func() Session { s := standalone("s", "idle"); s.Mode = modeChat; return s }(), noTerminal: true,
		want: ResultUnverified, wantWhy: []string{"chat_mode"},
	},
	{
		label:    "unreadable: the registered pty-host is gone",
		session:  worker("s", "idle"),
		terminal: func() *Terminal { t := deadHost("s"); return &t }(),
		screen:   idleViewport(""),
		want:     ResultUnverified, wantWhy: []string{"host_not_live"},
	},
	{
		label:   "injected false status: Working while the agent sits idle",
		session: worker("s", "active"),
		screen:  idleViewport(""),
		want:    ResultFalseStatus, wantCode: codeIdleComposer,
	},
	{
		label:   "injected missed state: Idle while the agent is working",
		session: worker("s", "idle"),
		screen:  activeViewport(""),
		want:    ResultMissedState, wantCode: codeActiveTurn,
	},
	{
		label:   "hosted command exited while AO says Idle",
		session: worker("s", "idle"),
		screen:  idleViewport(""), exited: true,
		want: ResultFalseStatus, wantCode: "process_exited",
	},
}

func TestAuditFixtures(t *testing.T) {
	terminal := pty("s")
	for _, fixture := range auditFixtures {
		t.Run(fixture.label, func(t *testing.T) {
			w := &world{sessions: [][]Session{{fixture.session}}, screens: map[string]string{"pty s": fixture.screen}}
			if fixture.terminal == nil && !fixture.noTerminal {
				fixture.terminal = &terminal
			}
			if fixture.terminal != nil {
				w.terminals = [][]Terminal{{*fixture.terminal}}
			}
			if fixture.readErr != nil {
				w.readErrs = map[string]error{terminal.Ref: fixture.readErr}
			}
			w.exitedHosts = map[string]bool{terminal.Ref: fixture.exited}

			report := runAudit(t, w)
			assertReconciled(t, report)
			if len(report.Rows) != 1 {
				t.Fatalf("want one row, got %+v", report.Rows)
			}
			row := report.Rows[0]
			if row.Result != fixture.want || row.Observed.Code != fixture.wantCode || strings.Join(row.Reasons, ",") != strings.Join(fixture.wantWhy, ",") {
				t.Fatalf("row = %+v, want result %q code %q reasons %q", row, fixture.want, fixture.wantCode, fixture.wantWhy)
			}
			if row.Result != ResultUnverified && len(row.Reasons) != 0 {
				t.Fatalf("a compared row carries reasons: %+v", row)
			}
			if fixture.readErr == nil && fixture.terminal != nil && fixture.terminal.Live && row.Observed.Source != sourcePTY {
				t.Fatalf("evidence source not reported: %+v", row.Observed)
			}
		})
	}
}

// TestAuditFixtureSetIsComplete fails when a case is removed or renamed
// without this list following, so one cannot silently drop out of CI.
func TestAuditFixtureSetIsComplete(t *testing.T) {
	want := []string{
		"real current 429 hidden by Idle and an open PR",
		"real current 429 while AO waits for the user",
		"active worker printing synthetic 429 test text",
		"cleared historical 429 followed by a new running turn",
		"cleared historical 429 followed by a new finished turn",
		"Idle worker that already delivered its report",
		"confirmed gate and test wait",
		"pending check on an idle worker is not a wait",
		"ambiguous: an error frame that is not a limit",
		"ambiguous: a composer the reader cannot place",
		"unavailable: nothing listens at the pty-host",
		"unavailable: the screen read timed out",
		"unavailable: empty screen",
		"unavailable: harness without a screen reader",
		"no terminal: listed idle session without a runtime",
		"no terminal: an idle chat session has no screen by design",
		"unreadable: the registered pty-host is gone",
		"injected false status: Working while the agent sits idle",
		"injected missed state: Idle while the agent is working",
		"hosted command exited while AO says Idle",
	}
	var got []string
	for _, fixture := range auditFixtures {
		got = append(got, fixture.label)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit fixture labels changed:\n got  %q\n want %q", got, want)
	}
}

// A missed state and a false status fed to one run come out as two rows with
// two results, and the summary counts each on its own.
func TestRunKeepsMissedStateAndFalseStatusApart(t *testing.T) {
	w := &world{
		sessions: [][]Session{{withStatus(worker("missed-1", "idle"), "mergeable"), worker("false-1", "active"), worker("ok-1", "idle")}},
		terminals: [][]Terminal{{
			pty("missed-1"), pty("false-1"), pty("ok-1"),
		}},
		screens: map[string]string{
			"pty missed-1": idleViewport(limitBanner),
			"pty false-1":  idleViewport(""),
			"pty ok-1":     idleViewport(""),
		},
	}
	report := runAudit(t, w)
	assertReconciled(t, report)

	missed, falseStatus := rowFor(t, report, "missed-1"), rowFor(t, report, "false-1")
	if missed.Result != ResultMissedState || missed.Observed.State != StateNeedsInput || missed.Advertised.Status != "mergeable" || missed.Advertised.State != StateIdle {
		t.Fatalf("missed state not reported on its own: %+v", missed)
	}
	if falseStatus.Result != ResultFalseStatus || falseStatus.Observed.State != StateIdle || falseStatus.Advertised.Status != "working" {
		t.Fatalf("false status not reported on its own: %+v", falseStatus)
	}
	if rowFor(t, report, "ok-1").Result != ResultMatch {
		t.Fatalf("the agreeing row should match: %+v", rowFor(t, report, "ok-1"))
	}
	s := report.Summary
	if s.Results[ResultMissedState] != 1 || s.Results[ResultFalseStatus] != 1 || s.Results[ResultMatch] != 1 || s.Results[ResultUnverified] != 0 {
		t.Fatalf("results = %v, want one of each", s.Results)
	}
	if s.InScope != 3 || s.WithLiveTerminal != 3 || s.Sessions[ClassWorker] != 3 {
		t.Fatalf("summary = %+v", s)
	}
	if !slices.Equal(w.reads, []string{"pty missed-1", "pty false-1", "pty ok-1"}) {
		t.Fatalf("screens read = %q", w.reads)
	}
}

// The shape the issue observed on macOS: live worker and orchestrator
// terminals, one idle standalone session with none, exited sessions, a
// reviewer pane, an unknown live host and a stale registry entry. Every
// identity lands in exactly one bucket and the totals add up.
func TestRunAccountsForEveryIdentity(t *testing.T) {
	chat := worker("chat-1", "idle")
	chat.Mode = modeChat
	w := &world{
		sessions: [][]Session{{
			worker("w-idle", "idle"), worker("w-busy", "active"), orchestrator("o-1", "idle"),
			standalone("s-1", "idle"), chat, worker("x-1", "exited"),
		}},
		terminals: [][]Terminal{{
			pty("w-idle"), pty("w-busy"), pty("o-1"), pty("chat-1"),
			pty("review-w-idle"), pty("ghost-7"), deadHost("old-1"),
		}},
		screens: map[string]string{
			"pty w-idle": idleViewport(""), "pty w-busy": activeViewport(""), "pty o-1": idleViewport(""), "pty chat-1": activeViewport(""),
		},
	}
	report := runAudit(t, w)
	assertReconciled(t, report)

	wantRows := map[string]Result{
		"w-busy": ResultMatch, "chat-1": ResultUnverified, "o-1": ResultMatch,
		"s-1": ResultUnverified, "w-idle": ResultMatch, "x-1": ResultOutOfScope,
	}
	gotRows := make(map[string]Result)
	for _, row := range report.Rows {
		gotRows[row.SessionID] = row.Result
	}
	if len(gotRows) != len(wantRows) {
		t.Fatalf("rows = %v, want %v", gotRows, wantRows)
	}
	for id, want := range wantRows {
		if gotRows[id] != want {
			t.Fatalf("row %s = %q, want %q (all rows %v)", id, gotRows[id], want, gotRows)
		}
	}
	if why := rowFor(t, report, "s-1").Reasons; len(why) != 1 || why[0] != "no_runtime_handle" {
		t.Fatalf("the idle standalone session should say why it is unverified: %q", why)
	}
	if why := rowFor(t, report, "chat-1").Reasons; len(why) != 1 || why[0] != "chat_mode" {
		t.Fatalf("a chat session has no screen to compare: %q", why)
	}
	// Orchestrators and exited sessions are never counted as working agents.
	s := report.Summary
	assertCounts(t, "sessions", s.Sessions, map[Class]int{ClassWorker: 3, ClassStandalone: 1, ClassOrchestrator: 1, ClassExited: 1})
	assertCounts(t, "results", s.Results, map[Result]int{ResultMatch: 3, ResultUnverified: 2, ResultOutOfScope: 1})
	if want := (TerminalCounts{Found: 7, Live: 6, Joined: 4, Unmatched: 3, Reviewer: 1}); s.Terminals != want {
		t.Fatalf("terminals = %+v, want %+v", s.Terminals, want)
	}
	if s.InScope != 5 || s.WithLiveTerminal != 4 {
		t.Fatalf("in scope = %d with terminal %d, want 5 and 4", s.InScope, s.WithLiveTerminal)
	}
	var unmatched []string
	for _, u := range report.Unmatched {
		unmatched = append(unmatched, fmt.Sprintf("%s:%v", u.Ref, u.Reviewer))
	}
	if want := []string{"pty dead old-1:false", "pty ghost-7:false", "pty review-w-idle:true"}; !slices.Equal(unmatched, want) {
		t.Fatalf("unmatched = %q, want %q", unmatched, want)
	}
	// Only a compared session with a live terminal has its screen read.
	if want := []string{"pty w-idle", "pty w-busy", "pty o-1"}; !slices.Equal(w.reads, want) {
		t.Fatalf("screens read = %q, want %q", w.reads, want)
	}
}

func TestRunDeduplicatesOneIdentity(t *testing.T) {
	t.Run("the same terminal listed twice", func(t *testing.T) {
		w := &world{
			sessions:  [][]Session{{worker("s", "idle")}},
			terminals: [][]Terminal{{pty("s"), pty("s")}},
			screens:   map[string]string{"pty s": idleViewport("")},
		}
		report := runAudit(t, w)
		assertReconciled(t, report)
		if len(report.Rows) != 1 || report.Summary.Terminals != (TerminalCounts{Found: 1, Live: 1, Joined: 1}) || len(w.reads) != 1 {
			t.Fatalf("one terminal must be one identity: %+v terminals=%+v reads=%q", report.Rows, report.Summary.Terminals, w.reads)
		}
	})
	t.Run("a pty host and a tmux pane for one session", func(t *testing.T) {
		s := worker("s", "idle")
		w := &world{
			sessions:  [][]Session{{s}},
			terminals: [][]Terminal{{pty("s"), tmux("s", s.ID)}},
			screens:   map[string]string{"pty s": idleViewport(""), "tmux " + s.ID: idleViewport("")},
		}
		report := runAudit(t, w)
		assertReconciled(t, report)
		if len(report.Rows) != 1 {
			t.Fatalf("two terminals for one session must stay one identity, got %+v", report.Rows)
		}
		row := rowFor(t, report, "s")
		if row.Result != ResultUnverified || strings.Join(row.Reasons, ",") != "duplicate_terminals" || row.Terminal == nil || row.Terminal.Kind != KindPTY {
			t.Fatalf("two terminals for one session is unverified, read from the routed one: %+v", row)
		}
		if !slices.Equal(w.reads, []string{"pty s"}) {
			t.Fatalf("only the routed terminal is read: %q", w.reads)
		}
		if report.Summary.Terminals != (TerminalCounts{Found: 2, Live: 2, Joined: 2}) || report.Summary.Sessions[ClassWorker] != 1 {
			t.Fatalf("terminals = %+v sessions = %v", report.Summary.Terminals, report.Summary.Sessions)
		}
	})
}

func TestRunNamesWhyAListedSessionHasNoTerminal(t *testing.T) {
	tests := []struct {
		name    string
		session Session
		err     error
		wantWhy string
	}{
		{name: "no runtime handle", session: standalone("s", "idle"), wantWhy: "no_runtime_handle"},
		{name: "direct handle not registered", session: worker("s", "idle"), wantWhy: "pty_not_registered"},
		{name: "registry unreadable", session: worker("s", "idle"), err: fmt.Errorf("%w: permission denied", ErrRegistryUnreadable), wantWhy: "terminal_inventory_unavailable"},
		{name: "tmux handle without a session", session: withHandle(worker("s", "idle"), "s"), wantWhy: "tmux_session_missing"},
		{name: "tmux could not be asked", session: withHandle(worker("s", "idle"), "s"), err: fmt.Errorf("%w: protocol version mismatch", ErrTmuxUnavailable), wantWhy: "tmux_unavailable"},
		{name: "tmux socket not known, so tmux was not asked", session: withHandle(worker("s", "idle"), "s"), err: ErrTmuxSocketUnknown, wantWhy: "tmux_socket_unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &world{sessions: [][]Session{{tt.session}}}
			if tt.err != nil {
				w.inventoryErrs = map[int]error{0: tt.err, 1: tt.err}
			}
			report := runAudit(t, w)
			assertReconciled(t, report)
			row := rowFor(t, report, "s")
			if row.Result != ResultUnverified || strings.Join(row.Reasons, ",") != tt.wantWhy {
				t.Fatalf("row = %+v, want unverified %q", row, tt.wantWhy)
			}
			if report.Summary.Results[ResultMatch] != 0 || report.Summary.UnverifiedReasons[tt.wantWhy] != 1 {
				t.Fatalf("a missing terminal is never a match: %+v", report.Summary)
			}
			if len(w.reads) != 0 {
				t.Fatalf("nothing to read: %q", w.reads)
			}
		})
	}
}

func TestRunTmuxPaneIsReadFromTmux(t *testing.T) {
	s := withHandle(worker("s", "idle"), "legacy-s")
	w := &world{
		sessions:  [][]Session{{s}},
		tmuxPanes: map[string]bool{"legacy-s": true},
		screens:   map[string]string{"tmux legacy-s": idleViewport("")},
	}
	report := runAudit(t, w)
	assertReconciled(t, report)
	row := rowFor(t, report, "s")
	if row.Result != ResultMatch || row.Terminal == nil || row.Terminal.Kind != KindTMux || report.Summary.Terminals != (TerminalCounts{Found: 1, Live: 1, Joined: 1}) {
		t.Fatalf("tmux pane not reconciled: %+v terminals=%+v", row, report.Summary.Terminals)
	}
}

func TestRunReportsWhatMovedDuringTheScan(t *testing.T) {
	live := pty("s")
	replaced := pty("s")
	replaced.Ref = "pty s-new"
	tests := []struct {
		name       string
		sessions   [][]Session
		terminals  [][]Terminal
		screen     string
		wantResult Result
		wantWhy    string
	}{
		{
			name: "registered while the screens were read", sessions: [][]Session{{worker("s", "idle")}},
			terminals: [][]Terminal{{}, {live}}, wantResult: ResultUnverified, wantWhy: "registered_during_scan",
		},
		{
			name: "reservation replaced by a live host", sessions: [][]Session{{worker("s", "idle")}},
			terminals: [][]Terminal{{deadHost("s")}, {live}}, wantResult: ResultUnverified, wantWhy: "registered_during_scan",
		},
		{
			name: "released while the screens were read", sessions: [][]Session{{worker("s", "idle")}},
			terminals: [][]Terminal{{live}, {}}, wantResult: ResultUnverified, wantWhy: "released_during_scan",
		},
		{
			name: "host died while the screens were read", sessions: [][]Session{{worker("s", "idle")}},
			terminals: [][]Terminal{{live}, {deadHost("s")}}, wantResult: ResultUnverified, wantWhy: "released_during_scan",
		},
		{
			name: "host replaced while the screens were read", sessions: [][]Session{{worker("s", "idle")}},
			terminals: [][]Terminal{{live}, {replaced}}, wantResult: ResultUnverified, wantWhy: "terminal_changed_during_scan",
		},
		{
			name: "listed while the screens were read", sessions: [][]Session{{}, {worker("s", "idle")}},
			wantResult: ResultUnverified, wantWhy: "listed_during_scan",
		},
		{
			name: "delisted while the screens were read", sessions: [][]Session{{worker("s", "idle")}, {}},
			terminals: [][]Terminal{{live}}, screen: idleViewport(""), wantResult: ResultUnverified, wantWhy: "delisted_during_scan",
		},
		{
			name: "state changed while the screens were read", sessions: [][]Session{{worker("s", "idle")}, {worker("s", "active")}},
			terminals: [][]Terminal{{live}}, screen: idleViewport(""), wantResult: ResultUnverified, wantWhy: "state_changed_during_scan",
		},
		{
			name: "a quiet session signalled again", sessions: [][]Session{{worker("s", "idle")}, {signalled(worker("s", "idle"))}},
			terminals: [][]Terminal{{live}}, screen: idleViewport(""), wantResult: ResultUnverified, wantWhy: "activity_changed_during_scan",
		},
		{
			name: "a working session advancing is not a move", sessions: [][]Session{{worker("s", "active")}, {signalled(worker("s", "active"))}},
			terminals: [][]Terminal{{live}}, screen: activeViewport(""), wantResult: ResultMatch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &world{sessions: tt.sessions, screens: map[string]string{"pty s": tt.screen}}
			if tt.terminals == nil {
				tt.terminals = [][]Terminal{{live}}
			}
			w.terminals = tt.terminals
			report := runAudit(t, w)
			assertReconciled(t, report)
			row := rowFor(t, report, "s")
			if row.Result != tt.wantResult || strings.Join(row.Reasons, ",") != tt.wantWhy {
				t.Fatalf("row = %+v, want %q %q", row, tt.wantResult, tt.wantWhy)
			}
		})
	}
}

func signalled(s Session) Session { s.LastActivityAt = auditNow.Add(time.Minute); return s }

// When a closing snapshot cannot be read the run still reports what it saw,
// and says that the boundary was not checked.
func TestRunSurvivesAnUnavailableClosingSnapshot(t *testing.T) {
	t.Run("session list", func(t *testing.T) {
		w := &world{
			sessions:    [][]Session{{worker("s", "idle")}},
			terminals:   [][]Terminal{{pty("s")}},
			screens:     map[string]string{"pty s": idleViewport("")},
			sessionErrs: map[int]error{1: errors.New("daemon gone")},
		}
		report := runAudit(t, w)
		if row := rowFor(t, report, "s"); row.Result != ResultMatch {
			t.Fatalf("the evidence stands: %+v", row)
		}
		if report.Sources["sessions"] != "ok" || report.Sources["sessionsClose"] != "daemon gone" {
			t.Fatalf("sources = %v", report.Sources)
		}
	})
	t.Run("terminal inventory", func(t *testing.T) {
		w := &world{
			sessions:      [][]Session{{worker("s", "idle")}},
			terminals:     [][]Terminal{{pty("s")}},
			screens:       map[string]string{"pty s": idleViewport("")},
			inventoryErrs: map[int]error{1: errors.New("registry busy")},
		}
		report := runAudit(t, w)
		if row := rowFor(t, report, "s"); row.Result != ResultMatch {
			t.Fatalf("the evidence stands: %+v", row)
		}
		if report.Sources["terminals"] != "ok" || report.Sources["terminalsClose"] != "registry busy" {
			t.Fatalf("sources = %v", report.Sources)
		}
	})
}

func TestRunNeedsTheSessionList(t *testing.T) {
	w := &world{sessionErrs: map[int]error{0: errors.New("daemon gone")}}
	if _, err := Run(context.Background(), w.sources()); err == nil {
		t.Fatal("Run must fail when AO's session list cannot be read")
	}
}

// A report carries codes, never what the terminal showed.
func TestRunNeverReportsTerminalText(t *testing.T) {
	const secret = "PRIVATE-PROJECT-SECRET-9f3a"
	w := &world{
		sessions:  [][]Session{{withStatus(worker("s", "idle"), "mergeable"), worker("t", "idle")}},
		terminals: [][]Terminal{{pty("s"), pty("t")}},
		screens: map[string]string{
			"pty s": idleViewport("⏺ Working on " + secret),
			"pty t": activeViewport("⏺ Bash(cat " + secret + ")"),
		},
	}
	out, err := json.Marshal(runAudit(t, w))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), secret) {
		t.Fatalf("report leaks terminal text: %s", out)
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		advertised, observed State
		want                 Result
	}{
		{StateIdle, StateIdle, ResultMatch},
		{StateWorking, StateWorking, ResultMatch},
		{StateNeedsInput, StateNeedsInput, ResultMatch},
		{StateExited, StateExited, ResultMatch},
		{StateIdle, StateWorking, ResultMissedState},
		{StateIdle, StateNeedsInput, ResultMissedState},
		{StateWorking, StateNeedsInput, ResultMissedState},
		{StateExited, StateIdle, ResultMissedState},
		{StateWorking, StateIdle, ResultFalseStatus},
		{StateNeedsInput, StateIdle, ResultFalseStatus},
		{StateNeedsInput, StateWorking, ResultFalseStatus},
		{StateIdle, StateExited, ResultFalseStatus},
		{StateWorking, StateExited, ResultFalseStatus},
		{StateUnknown, StateIdle, ResultUnverified},
		{StateIdle, StateUnknown, ResultUnverified},
	}
	for _, tt := range tests {
		if got := compare(tt.advertised, tt.observed); got != tt.want {
			t.Errorf("compare(%s, %s) = %q, want %q", tt.advertised, tt.observed, got, tt.want)
		}
	}
}

func TestAdvertisedFollowsActivityNotPRStatus(t *testing.T) {
	cases := map[string]struct {
		session Session
		want    State
	}{
		"open PR over an idle agent":     {withStatus(worker("s", "idle"), "pr_open"), StateIdle},
		"mergeable PR over a limit stop": {withStatus(worker("s", "waiting_input"), "mergeable"), StateNeedsInput},
		"blocked on a decision":          {worker("s", "blocked"), StateNeedsInput},
		"AO heard no signal":             {withStatus(worker("s", "idle"), statusNoSignal), StateUnknown},
		"unknown activity":               {worker("s", ""), StateUnknown},
	}
	for name, tt := range cases {
		if got := advertised(tt.session); got != tt.want {
			t.Errorf("%s: advertised = %q, want %q", name, got, tt.want)
		}
	}
}
