// Package stateaudit checks AO's reported session states against independent
// evidence from the sessions' own terminals. It is a check of the state
// detector, not a detector: it reconciles AO's session list with the terminal
// inventory, reads each in-scope session's rendered screen, and names every
// disagreement for human triage. It never sends input, never changes a
// session, and never resolves a disagreement itself.
//
// A run takes the session list and the terminal inventory, reads the screens,
// then takes both again. Whatever changed across the run is reported as
// unverified instead of being silently kept or dropped. Reports carry reason
// codes only, never terminal text.
//
// Reason codes of unverified rows:
//
//	terminal_inventory_unavailable  the pty-host registry could not be read
//	no_runtime_handle               AO holds no terminal handle for the session
//	pty_not_registered              a direct handle with no registry entry
//	tmux_session_missing            a tmux handle with no session where the runtime would look for it
//	tmux_unavailable                tmux could not be asked
//	tmux_socket_unknown             neither the daemon nor the environment names the tmux server
//	chat_mode, provisioning         the session has no terminal state to compare
//	host_not_live                   the registered pty-host process is gone
//	duplicate_terminals             more than one terminal claims the session
//	host_unreachable                nothing listens at the pty-host address
//	host_probe_failed               the pty-host did not answer its status probe
//	styled_output_unsupported       the pty-host is too old to render a screen
//	screen_read_timeout             the screen read timed out
//	screen_read_failed              the screen could not be read
//	tmux_unreadable                 capture-pane failed
//	screen_empty                    the rendered screen is empty
//	screen_not_read                 no screen was read for the session
//	screen_reader_unsupported       no reader for the session's harness
//	no_composer, screen_unrecognized  the reader found no state on the screen
//	advertised_unknown              AO itself reports no state for the session
//	listed_during_scan, delisted_during_scan, state_changed_during_scan,
//	activity_changed_during_scan, registered_during_scan,
//	released_during_scan, terminal_changed_during_scan
//	                                the session moved while it was audited
package stateaudit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const (
	schemaVersion = 1
	// readTimeout bounds one screen read, so a hung terminal cannot stall the run.
	readTimeout = 10 * time.Second
)

const (
	modeChat         = "chat"
	kindOrchestrator = "orchestrator"
	provisionReady   = "ready"
	// statusNoSignal is AO saying it has heard nothing from the session's hooks.
	statusNoSignal = "no_signal"
	// reviewerHandlePrefix starts the handle of an AO reviewer pane. It is the
	// prefix review/launcher.go gives those panes, which is never a session id.
	reviewerHandlePrefix = "review-"
)

// Sentinel errors of a terminal inventory that could be read only in part.
// The rows that depended on the missing part are then unverified, never "no
// terminal". ErrTmuxSocketUnknown means the inventory could not learn which
// tmux server the daemon runs sessions on, so tmux was not asked at all.
var (
	ErrRegistryUnreadable = errors.New("pty-host registry unreadable")
	ErrTmuxUnavailable    = errors.New("tmux panes unavailable")
	ErrTmuxSocketUnknown  = errors.New("tmux socket unknown")
)

// Session is one row of AO's advertised state at a snapshot instant.
type Session struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"projectId,omitempty"`
	Kind           string    `json:"kind"`
	Mode           string    `json:"mode,omitempty"`
	Harness        string    `json:"harness,omitempty"`
	Status         string    `json:"status"`
	Activity       string    `json:"activity"`
	IsTerminated   bool      `json:"isTerminated"`
	Handle         string    `json:"terminalHandleId,omitempty"`
	ProvisionState string    `json:"provisionState,omitempty"`
	LastActivityAt time.Time `json:"lastActivityAt"`

	TurnFailure *domain.TurnFailure `json:"-"`
}

// State is a working state. Both sides of a comparison are expressed in it.
type State string

// States. Unknown is never matched against another state.
const (
	StateWorking    State = "working"
	StateNeedsInput State = "needs_input"
	StateIdle       State = "idle"
	StateExited     State = "exited"
	StateUnknown    State = "unknown"
)

// Result is the audit's verdict for one session.
type Result string

// Results. A state only the terminal shows is a missed state; a state only AO
// claims is a false status.
const (
	ResultMatch       Result = "match"
	ResultMissedState Result = "missed_state"
	ResultFalseStatus Result = "false_status"
	ResultUnverified  Result = "unverified"
	ResultOutOfScope  Result = "out_of_scope"
)

// Class sorts sessions into the groups the report counts separately.
type Class string

// Classes. Only the first three are compared: an exited or archived session is
// reconciled but never counted as a working agent.
const (
	ClassWorker       Class = "worker"
	ClassStandalone   Class = "standalone"
	ClassOrchestrator Class = "orchestrator"
	ClassExited       Class = "exited"
)

// TerminalKind names where a terminal was found.
type TerminalKind string

// Terminal kinds.
const (
	KindPTY  TerminalKind = "pty"
	KindTMux TerminalKind = "tmux"
)

// Terminal is one AO-hosted terminal as an independent inventory found it.
// SessionID is the stable identity the audit joins on and Ref is what a person
// cross-checks it by. A window title is never identity.
type Terminal struct {
	SessionID string       `json:"sessionId"`
	Kind      TerminalKind `json:"kind"`
	Ref       string       `json:"ref"`
	// Addr, Socket and Name locate the terminal for reading. They are not reported.
	Addr   string `json:"-"`
	Socket string `json:"-"`
	Name   string `json:"-"`
	// Live reports whether the terminal is really there: the pty-host process
	// exists, the tmux session exists.
	Live bool `json:"live"`
}

// Screen is one read of a terminal's rendered viewport. Text is evidence for
// the reader only and is never copied into a report.
type Screen struct {
	Text string
	// ChildAlive is false when a pty-host reported that the command it runs
	// has exited. True when the source cannot say.
	ChildAlive bool
	// Source names where the screen was read: "pty-host" or "tmux".
	Source string
	ReadAt time.Time
}

// ReadError says why a terminal could not be read. Reason is one of the
// report's reason codes.
type ReadError struct {
	Reason string
	Err    error
}

// Error renders the reason code and, when there is one, the transport error.
func (e *ReadError) Error() string {
	if e.Err == nil {
		return e.Reason
	}
	return e.Reason + ": " + e.Err.Error()
}

// Unwrap exposes the transport error behind a failed read.
func (e *ReadError) Unwrap() error { return e.Err }

// Sources supplies what a run reads. Every function must be read-only.
type Sources struct {
	// Sessions lists AO's non-terminated sessions as the daemon reports them.
	Sessions func(ctx context.Context) ([]Session, error)
	// Terminals enumerates the terminals AO hosts for those sessions,
	// independently of their reported state. It may return the terminals it did
	// read together with ErrRegistryUnreadable or ErrTmuxUnavailable.
	Terminals func(ctx context.Context, sessions []Session) ([]Terminal, error)
	// Read renders a terminal's current viewport without sending input. A
	// terminal it cannot read is a *ReadError.
	Read func(ctx context.Context, terminal Terminal) (Screen, error)
	// Now is the clock; nil selects time.Now.
	Now func() time.Time
}

// Advertised is what AO says about a session.
type Advertised struct {
	// Status is AO's derived display status, which an open PR can supply.
	Status string `json:"status"`
	// State is the hook-derived activity state, which is what the audit compares.
	State      State     `json:"state"`
	ActivityAt time.Time `json:"activityAt"`
}

// Observed is what the terminal showed.
type Observed struct {
	State State `json:"state"`
	// Code is the evidence code behind State.
	Code   string    `json:"code"`
	Source string    `json:"source,omitempty"`
	ReadAt time.Time `json:"readAt,omitzero"`
}

// TerminalRef names the terminal a row's evidence came from.
type TerminalRef struct {
	Kind TerminalKind `json:"kind"`
	Ref  string       `json:"ref"`
	Live bool         `json:"live"`
}

// Row is one audited session.
type Row struct {
	SessionID  string       `json:"sessionId"`
	Class      Class        `json:"class"`
	Harness    string       `json:"harness,omitempty"`
	Advertised Advertised   `json:"advertised"`
	Observed   Observed     `json:"observed"`
	Terminal   *TerminalRef `json:"terminal,omitempty"`
	Result     Result       `json:"result"`
	// Reasons lists why an unverified row is unverified.
	Reasons []string `json:"reasons,omitempty"`
}

// UnmatchedTerminal is a terminal no listed session claims.
type UnmatchedTerminal struct {
	SessionID string       `json:"sessionId"`
	Kind      TerminalKind `json:"kind"`
	Ref       string       `json:"ref"`
	Live      bool         `json:"live"`
	// Reviewer marks the pane of an AO reviewer, whose handle is never a session.
	Reviewer bool `json:"reviewer,omitempty"`
	// Late marks a terminal that appeared only in the closing inventory.
	Late bool `json:"late,omitempty"`
}

// TerminalCounts reconciles the inventory against the session list.
type TerminalCounts struct {
	// Found counts each distinct terminal once.
	Found int `json:"found"`
	Live  int `json:"live"`
	// Joined counts the terminals of listed sessions; Unmatched the rest.
	Joined    int `json:"joined"`
	Unmatched int `json:"unmatched"`
	// Reviewer counts the unmatched terminals that are AO reviewer panes.
	Reviewer int `json:"reviewer"`
}

// Summary totals a report. InScope counts the rows whose state is compared;
// Results counts every row.
type Summary struct {
	Sessions         map[Class]int  `json:"sessions"`
	Terminals        TerminalCounts `json:"terminals"`
	InScope          int            `json:"inScope"`
	WithLiveTerminal int            `json:"withLiveTerminal"`
	Results          map[Result]int `json:"results"`
	// UnverifiedReasons counts each reason over the unverified rows.
	UnverifiedReasons map[string]int `json:"unverifiedReasons"`
}

// Report is the machine-readable result of one run.
type Report struct {
	SchemaVersion int       `json:"schemaVersion"`
	StartedAt     time.Time `json:"startedAt"`
	FinishedAt    time.Time `json:"finishedAt"`
	// Sources says whether each snapshot could be read: "ok" or the error.
	Sources   map[string]string   `json:"sources"`
	Summary   Summary             `json:"summary"`
	Rows      []Row               `json:"rows"`
	Unmatched []UnmatchedTerminal `json:"unmatchedTerminals"`
}

type readResult struct {
	screen Screen
	err    error
}

// Run audits the sessions the sources describe. It fails only when AO's
// session list cannot be read at all: without it there is nothing to audit
// against. Every other gap is reported inside the report.
func Run(ctx context.Context, src Sources) (*Report, error) {
	return scan(ctx, src, nil)
}

// scan keeps raw screens inside the package and joins both snapshots before
// any consumer can use a terminal as evidence.
func scan(ctx context.Context, src Sources, visit func(Row, *Session, Screen)) (*Report, error) {
	now := src.Now
	if now == nil {
		now = time.Now
	}
	report := &Report{SchemaVersion: schemaVersion, StartedAt: now(), Sources: map[string]string{"sessions": "ok"}}

	open, err := src.Sessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	openTerminals, openErr := src.Terminals(ctx, open)
	openIndex := indexTerminals(openTerminals)
	report.Sources["terminals"] = sourceState(openErr)

	// Every screen is read between the two snapshots.
	reads := make(map[string]readResult, len(open))
	for i := range open {
		s := &open[i]
		terminal, found := primary(s, openIndex[s.ID])
		if !found || !terminal.Live || !screenRead(*s) {
			continue
		}
		reads[s.ID] = readTerminal(ctx, src.Read, terminal)
	}

	closed, closedTerminals, closedErr, closedIndex := open, openTerminals, openErr, openIndex
	boundary := false
	if list, err := src.Sessions(ctx); err != nil {
		report.Sources["sessionsClose"] = err.Error()
	} else {
		closed, boundary = list, true
		if closedTerminals, closedErr = src.Terminals(ctx, closed); closedErr != nil {
			report.Sources["terminalsClose"] = sourceState(closedErr)
		}
		closedIndex = indexTerminals(closedTerminals)
	}
	report.FinishedAt = now()

	ids := sessionIDs(open, closed)
	report.Rows = make([]Row, 0, len(ids))
	for _, id := range ids {
		opened, closing := sessionIn(open, id), sessionIn(closed, id)
		read, readOK := reads[id]
		row := newRow(first(opened, closing))
		row.evaluate(evidence{
			open:            opened,
			closed:          closing,
			boundary:        boundary,
			terminalsStable: openErr == nil && closedErr == nil,
			terminals:       openIndex[id],
			closing:         closedIndex[id],
			read:            read,
			readOK:          readOK,
			inventoryErr:    openErr,
		})
		if visit != nil {
			if !boundary {
				closing = nil
			}
			visit(row, closing, read.screen)
		}
		report.Rows = append(report.Rows, row)
	}
	report.Unmatched = unmatchedTerminals(openTerminals, closedTerminals, report.Rows)
	report.Summary = summarize(report, openTerminals, closedTerminals)
	return report, nil
}

func sourceState(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

func readTerminal(ctx context.Context, read func(context.Context, Terminal) (Screen, error), terminal Terminal) readResult {
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	screen, err := read(readCtx, terminal)
	return readResult{screen: screen, err: err}
}

// screenRead reports whether the audit reads the session's screen: only a
// compared session that has a terminal to read can have screen evidence.
func screenRead(s Session) bool {
	return compared(s) && s.Mode != modeChat && (s.ProvisionState == "" || s.ProvisionState == provisionReady)
}

func classify(s Session) Class {
	switch {
	case s.IsTerminated || s.Activity == string(StateExited):
		return ClassExited
	case s.Kind == kindOrchestrator:
		return ClassOrchestrator
	case s.ProjectID == "":
		return ClassStandalone
	default:
		return ClassWorker
	}
}

// compared reports whether the session's state is the audit's business.
func compared(s Session) bool { return classify(s) != ClassExited }

// advertised maps AO's activity state onto the compared state. An open PR
// changes Status, never State.
func advertised(s Session) State {
	switch {
	case s.Status == statusNoSignal:
		return StateUnknown
	case s.Activity == "active":
		return StateWorking
	case s.Activity == "idle":
		return StateIdle
	case s.Activity == "waiting_input" || s.Activity == "blocked":
		return StateNeedsInput
	case s.Activity == string(StateExited):
		return StateExited
	default:
		return StateUnknown
	}
}

// compare names a disagreement: the more urgent state is the one the other
// side failed to report.
func compare(advertised, observed State) Result {
	switch {
	case advertised == StateUnknown || observed == StateUnknown:
		return ResultUnverified
	case advertised == observed:
		return ResultMatch
	case urgency(observed) > urgency(advertised):
		return ResultMissedState
	default:
		return ResultFalseStatus
	}
}

func urgency(s State) int {
	switch s {
	case StateNeedsInput:
		return 3
	case StateWorking:
		return 2
	case StateIdle:
		return 1
	case StateExited:
		return 0
	default:
		return -1
	}
}

func first(sessions ...*Session) *Session {
	for _, s := range sessions {
		if s != nil {
			return s
		}
	}
	return nil
}

func sessionIn(sessions []Session, id string) *Session {
	for i := range sessions {
		if sessions[i].ID == id {
			return &sessions[i]
		}
	}
	return nil
}

// sessionIDs is the union of both snapshots, each identity once.
func sessionIDs(snapshots ...[]Session) []string {
	size := 0
	for _, sessions := range snapshots {
		size += len(sessions)
	}
	seen := make(map[string]bool, size)
	ids := make([]string, 0, size)
	for _, sessions := range snapshots {
		for _, s := range sessions {
			if !seen[s.ID] {
				seen[s.ID] = true
				ids = append(ids, s.ID)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

// terminalID is a terminal's identity in the inventory: its kind and place.
func terminalID(t Terminal) string { return string(t.Kind) + "\x00" + t.Ref }

// indexTerminals groups an inventory by session id. A terminal listed twice
// is one identity, in inventory order.
func indexTerminals(terminals []Terminal) map[string][]Terminal {
	index := make(map[string][]Terminal, len(terminals))
	seen := make(map[string]bool, len(terminals))
	for _, t := range terminals {
		id := terminalID(t)
		if !seen[id] {
			seen[id] = true
			index[t.SessionID] = append(index[t.SessionID], t)
		}
	}
	return index
}

// primary picks the terminal a session's evidence is read from. A session
// with more than one terminal is still one identity: the kind its handle
// routes to wins, then a live one, then the first listed.
func primary(s *Session, terminals []Terminal) (Terminal, bool) {
	var best Terminal
	found := false
	for _, t := range terminals {
		routed, bestRouted := routes(*s, t), routes(*s, best)
		if !found || (routed && !bestRouted) || (routed == bestRouted && t.Live && !best.Live) {
			best, found = t, true
		}
	}
	return best, found
}

// routes reports whether the terminal is the kind the session's handle names.
func routes(s Session, t Terminal) bool {
	return (t.Kind == KindPTY) == directHandle(s.Handle)
}

func liveCount(terminals []Terminal) int {
	n := 0
	for _, t := range terminals {
		if t.Live {
			n++
		}
	}
	return n
}

// sameTerminals reports whether both inventories hold the same terminals in
// the same state. Liveness counts: a host that died inside the run moved.
func sameTerminals(a, b []Terminal) bool {
	if len(a) != len(b) {
		return false
	}
	for _, t := range a {
		if !slices.Contains(b, t) {
			return false
		}
	}
	return true
}

func newRow(session *Session) Row {
	if session == nil {
		return Row{Class: ClassExited, Observed: Observed{State: StateUnknown}}
	}
	return Row{
		SessionID:  session.ID,
		Class:      classify(*session),
		Harness:    session.Harness,
		Observed:   Observed{State: StateUnknown},
		Advertised: Advertised{Status: session.Status, State: advertised(*session), ActivityAt: session.LastActivityAt},
	}
}

func (row *Row) unverified(reason string) {
	row.Result = ResultUnverified
	row.Reasons = append(row.Reasons, reason)
}

type evidence struct {
	open, closed *Session
	// terminals and closing are the session's terminals in each inventory.
	terminals, closing []Terminal
	// boundary is false when the closing session snapshot could not be read,
	// terminalsStable when either inventory came back incomplete.
	boundary, terminalsStable bool
	read                      readResult
	readOK                    bool
	inventoryErr              error
}

func (row *Row) evaluate(ev evidence) {
	if terminal, found := primary(first(ev.open, ev.closed), slices.Concat(ev.terminals, ev.closing)); found {
		row.Terminal = &TerminalRef{Kind: terminal.Kind, Ref: terminal.Ref, Live: terminal.Live}
	}
	if row.Class == ClassExited {
		row.Result, row.Reasons = ResultOutOfScope, []string{"exited_not_compared"}
		return
	}
	if ev.open == nil {
		row.unverified("listed_during_scan")
		return
	}
	if reason := boundary(ev.open, ev.closed, ev.boundary); reason != "" {
		row.unverified(reason)
		return
	}
	if ev.terminalsStable && !sameTerminals(ev.terminals, ev.closing) {
		switch {
		case liveCount(ev.terminals) == 0:
			row.unverified("registered_during_scan")
		case liveCount(ev.closing) == 0:
			row.unverified("released_during_scan")
		default:
			row.unverified("terminal_changed_during_scan")
		}
		return
	}

	terminal, found := primary(ev.open, ev.terminals)
	switch {
	// A chat session is driven by a controller, not a terminal: it has no
	// screen by design, whether or not it holds a handle.
	case ev.open.Mode == modeChat:
		row.unverified("chat_mode")
	case !found:
		row.unverified(missingTerminalReason(*ev.open, ev.inventoryErr))
	case !terminal.Live:
		row.unverified("host_not_live")
	case len(ev.terminals) > 1:
		row.unverified("duplicate_terminals")
	case ev.open.ProvisionState != "" && ev.open.ProvisionState != provisionReady:
		row.unverified("provisioning")
	case !ev.readOK:
		row.unverified("screen_not_read")
	case ev.read.err != nil:
		row.unverified(readReason(ev.read.err))
	default:
		row.observe(*ev.open, ev.read.screen)
	}
}

// boundary names how the session moved between the two snapshots, or "" when
// it held still. A screen read in between cannot be pinned to either side of a
// move, so the row is left unverified instead of guessed.
func boundary(open, closed *Session, read bool) string {
	if !read {
		return ""
	}
	switch {
	case closed == nil:
		return "delisted_during_scan"
	case advertised(*open) != advertised(*closed):
		return "state_changed_during_scan"
	// A working session advances its activity all the time; a quiet one that
	// signalled again may have run a whole turn between the snapshots.
	case advertised(*open) != StateWorking && !open.LastActivityAt.Equal(closed.LastActivityAt):
		return "activity_changed_during_scan"
	default:
		return ""
	}
}

// missingTerminalReason says why a listed session has no terminal, without
// guessing when the inventory itself is incomplete.
func missingTerminalReason(s Session, inventoryErr error) string {
	switch {
	case s.Handle == "":
		return "no_runtime_handle"
	case directHandle(s.Handle):
		if errors.Is(inventoryErr, ErrRegistryUnreadable) {
			return "terminal_inventory_unavailable"
		}
		return "pty_not_registered"
	case errors.Is(inventoryErr, ErrTmuxUnavailable):
		return "tmux_unavailable"
	case errors.Is(inventoryErr, ErrTmuxSocketUnknown):
		return "tmux_socket_unknown"
	default:
		return "tmux_session_missing"
	}
}

func readReason(err error) string {
	var readErr *ReadError
	if errors.As(err, &readErr) && readErr.Reason != "" {
		return readErr.Reason
	}
	return "screen_read_failed"
}

// observe reads the screen's state and compares it with what AO advertises.
func (row *Row) observe(session Session, screen Screen) {
	row.Observed.Source, row.Observed.ReadAt = screen.Source, screen.ReadAt
	observed := Observed{State: StateExited, Code: "process_exited"}
	switch {
	case !screen.ChildAlive:
	case strings.TrimSpace(screen.Text) == "":
		observed = Observed{State: StateUnknown, Code: "screen_empty"}
	default:
		observed = ReadScreen(session.Harness, screen.Text)
	}
	row.Observed.State, row.Observed.Code = observed.State, observed.Code
	if row.Advertised.State == StateUnknown {
		row.unverified("advertised_unknown")
		return
	}
	if observed.State == StateUnknown {
		row.unverified(observed.Code)
		return
	}
	row.Result = compare(row.Advertised.State, observed.State)
}

func unmatchedTerminals(open, closed []Terminal, rows []Row) []UnmatchedTerminal {
	listed := make(map[string]bool, len(rows))
	for _, row := range rows {
		listed[row.SessionID] = true
	}
	inOpening := make(map[string]bool, len(open))
	for _, t := range open {
		inOpening[terminalID(t)] = true
	}
	out := make([]UnmatchedTerminal, 0, len(open)+len(closed))
	seen := make(map[string]bool, len(open)+len(closed))
	for _, t := range slices.Concat(open, closed) {
		id := terminalID(t)
		if listed[t.SessionID] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, UnmatchedTerminal{
			SessionID: t.SessionID,
			Kind:      t.Kind,
			Ref:       t.Ref,
			Live:      t.Live,
			Reviewer:  strings.HasPrefix(t.SessionID, reviewerHandlePrefix),
			Late:      !inOpening[id],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out
}

func summarize(report *Report, open, closed []Terminal) Summary {
	summary := Summary{
		Sessions:          map[Class]int{ClassWorker: 0, ClassStandalone: 0, ClassOrchestrator: 0, ClassExited: 0},
		Results:           map[Result]int{ResultMatch: 0, ResultMissedState: 0, ResultFalseStatus: 0, ResultUnverified: 0, ResultOutOfScope: 0},
		UnverifiedReasons: map[string]int{},
	}
	listed := make(map[string]bool, len(report.Rows))
	for _, row := range report.Rows {
		listed[row.SessionID] = true
		summary.Sessions[row.Class]++
		summary.Results[row.Result]++
		if row.Class == ClassExited {
			continue
		}
		summary.InScope++
		if row.Terminal != nil && row.Terminal.Live {
			summary.WithLiveTerminal++
		}
		if row.Result == ResultUnverified {
			for _, reason := range row.Reasons {
				summary.UnverifiedReasons[reason]++
			}
		}
	}
	seen := make(map[string]bool)
	for _, t := range slices.Concat(open, closed) {
		id := terminalID(t)
		if seen[id] {
			continue
		}
		seen[id] = true
		summary.Terminals.Found++
		if t.Live {
			summary.Terminals.Live++
		}
		if listed[t.SessionID] {
			summary.Terminals.Joined++
			continue
		}
		summary.Terminals.Unmatched++
		if strings.HasPrefix(t.SessionID, reviewerHandlePrefix) {
			summary.Terminals.Reviewer++
		}
	}
	return summary
}
