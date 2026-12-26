package lifecycle

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type mockNetwork struct {
	probes    int
	received  map[domain.SessionID]int
	eligible  map[domain.SessionID]bool
	ready     bool
	permanent bool
	uncertain bool
	mutate    func()
}

func (p *mockNetwork) EligibleRoute(r domain.SessionRecord) string {
	if !p.eligible[r.ID] {
		return ""
	}
	return "provider.invalid/proxy.invalid"
}
func (p *mockNetwork) Probe(ctx context.Context, route string) NetworkResult {
	if _, ok := ctx.Deadline(); !ok || route != "provider.invalid/proxy.invalid" {
		panic("wrong or unbounded probe")
	}
	p.probes++
	if p.mutate != nil {
		p.mutate()
	}
	if p.permanent {
		return RoutePermanent
	}
	if p.ready {
		return RouteReady
	}
	return RouteTransient
}
func (p *mockNetwork) Continue(ctx context.Context, r domain.SessionRecord) bool {
	if r.Metadata.RuntimeLaunchID != "launch-1" || r.Metadata.WorkspacePath != "/synthetic/"+string(r.ID) || string(r.IssueID) != "task-"+string(r.ID) || r.Metadata.AgentSessionID != "native-"+string(r.ID) {
		panic("wrong target")
	}
	p.received[r.ID]++
	return r.ID != "1" && !p.uncertain
}

func TestNetworkFailureFleet(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager()
	p := &mockNetwork{received: map[domain.SessionID]int{}, eligible: map[domain.SessionID]bool{}}
	m.networkProvider = p
	for i := range 104 {
		id := domain.SessionID(fmt.Sprint(i))
		r := turnFailureSession(st, id, now.Add(-3*time.Hour))
		r.Kind = domain.KindWorker
		r.Mode = domain.SessionModeTUI
		r.Harness = domain.HarnessClaudeCode
		r.IssueID = domain.IssueID("task-" + string(id))
		r.Metadata.WorkspacePath = "/synthetic/" + string(id)
		r.Metadata.AgentSessionID = "native-" + string(id)
		r.Metadata.AgentSessionIDLaunchID = "launch-1"
		r.Metadata.RuntimeHandleID = "handle"
		st.sessions[id] = r
		if err := m.ApplyActivitySignal(ctx, id, unknownFailureSignal(now, 0, "enotfound")); err != nil {
			t.Fatal(err)
		}
		p.eligible[id] = i < 100 || i >= 102
		if i >= 102 {
			current := st.sessions[id]
			if i == 102 {
				current.Metadata.RuntimeLaunchID = "new-launch"
			} else {
				current.Metadata.LatestUserPromptAt = now.Add(time.Second)
			}
			st.sessions[id] = current
		}
	}
	poll := func() {
		var rows []domain.SessionRecord
		for _, r := range st.sessions {
			rows = append(rows, r)
		}
		if err := m.recoverNetworkTurns(ctx, rows, p, now); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	poll()
	if p.probes != 1 || len(p.received) != 0 {
		t.Fatalf("offline: probes=%d deliveries=%d", p.probes, len(p.received))
	}
	// Repeated transport loss cannot exceed the budget or continue on DNS alone.
	for attempt := 2; attempt <= 7; attempt++ {
		now = now.Add(time.Minute)
		poll()
		f := st.sessions["2"].Metadata.TurnFailure
		if f.NetworkAttempts != attempt || f.NextCheckAt == nil || f.NextCheckAt.Sub(now) > time.Minute || len(p.received) > 0 {
			t.Fatalf("backoff: %+v", f)
		}
	}
	now = now.Add(time.Minute)
	p.ready = true
	p.mutate = func() {
		r := st.sessions["0"]
		r.Revision++
		r.Activity.State = domain.ActivityActive
		st.sessions["0"] = r
	}
	poll()
	poll()
	if p.probes != 8 || len(p.received) != 99 {
		t.Fatalf("ready: probes=%d deliveries=%d", p.probes, len(p.received))
	}
	for i := range 104 {
		want := 1
		if i == 0 || i >= 100 {
			want = 0
		}
		if p.received[domain.SessionID(fmt.Sprint(i))] != want {
			t.Fatalf("worker %d replay or omission", i)
		}
	}
	if st.sessions["1"].Metadata.TurnFailure.NetworkState != "Delivery unverified" || st.sessions["2"].Metadata.TurnFailure.NetworkState != "Started" {
		t.Fatal("receipt confused with confirmed start")
	}
}

func TestNetworkFailureReopen(t *testing.T) {
	for _, mode := range []string{"started", "uncertain", "permanent", "exhausted"} {
		t.Run(mode, func(t *testing.T) { testReopen(t, mode) })
	}
}
func testReopen(t *testing.T, mode string) {
	dir := t.TempDir()
	db, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.UpsertProject(ctx, domain.ProjectRecord{ID: "demo", Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	r, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: "demo", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now.Add(-time.Minute)}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	r.Metadata.RuntimeLaunchID = "launch-1"
	r.Metadata.RuntimeHandleID = "handle"
	r.Metadata.AgentSessionID = "native-" + string(r.ID)
	r.Metadata.AgentSessionIDLaunchID = "launch-1"
	r.Metadata.WorkspacePath = "/synthetic/" + string(r.ID)
	r.IssueID = domain.IssueID("task-" + string(r.ID))
	if err := db.UpdateSession(ctx, r); err != nil {
		t.Fatal(err)
	}
	p := &mockNetwork{received: map[domain.SessionID]int{}, eligible: map[domain.SessionID]bool{r.ID: true}}
	if New(db, nil).NetworkPoll(db.ListAllSessions) != nil {
		t.Fatal("unconfigured daemon must not probe")
	}
	m := New(db, nil, WithNetworkProvider(p))
	if err := m.ApplyActivitySignal(ctx, r.ID, unknownFailureSignal(now, 0, "enotfound")); err != nil {
		t.Fatal(err)
	}
	p.uncertain = mode == "uncertain"
	for step := range 4 {
		m.clock = func() time.Time { return now }
		if err := m.NetworkPoll(db.ListAllSessions)(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = sqlite.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		m = New(db, nil, WithNetworkProvider(p))
		current, ok, err := db.GetSession(ctx, r.ID)
		if err != nil || !ok || current.Metadata.TurnFailure == nil {
			t.Fatalf("missing failure on reopen: %v", err)
		}
		f := current.Metadata.TurnFailure
		if step < 2 && (f.NetworkState != waitingNetwork || f.NextCheckAt == nil || !f.NextCheckAt.After(now) || f.NetworkAttempts != 1) {
			t.Fatalf("missing backoff: %+v", f)
		}
		wantState := map[string]string{"started": "Started", "uncertain": "Delivery unverified", "permanent": "Route needs attention", "exhausted": "Route needs attention"}[mode]
		if step >= 2 && (f.NetworkState != wantState || f.NextCheckAt != nil) {
			t.Fatalf("unconfirmed start: %+v", f)
		}
		if step == 2 {
			if err := m.ApplyActivitySignal(ctx, r.ID, unknownFailureSignal(now, 0, "enotfound")); err != nil {
				t.Fatal(err)
			}
		}
		if step == 1 {
			now = now.Add(time.Minute)
			p.ready = mode == "started" || mode == "uncertain"
			p.permanent = mode == "permanent"
			if mode == "exhausted" {
				for range 6 {
					m.clock = func() time.Time { return now }
					if err := m.NetworkPoll(db.ListAllSessions)(ctx); err != nil {
						t.Fatal(err)
					}
					now = now.Add(time.Minute)
				}
			}
		}
	}
	if err := m.ApplyActivitySignal(ctx, r.ID, ports.ActivitySignal{Valid: true, State: domain.ActivityActive, Timestamp: now.Add(time.Second), Event: "user-prompt-submit", LaunchID: "launch-1"}); err != nil {
		t.Fatal(err)
	}
	current, ok, err := db.GetSession(ctx, r.ID)
	if err != nil || !ok || current.Metadata.TurnFailure != nil {
		t.Fatalf("failure survived new prompt: %+v %v", current.Metadata.TurnFailure, err)
	}
	wantProbes, wantSends := 2, 1
	if mode == "exhausted" {
		wantProbes = 8
	}
	if !p.ready {
		wantSends = 0
	}
	if p.probes != wantProbes || p.received[r.ID] != wantSends {
		t.Fatalf("probes=%d delivery=%v", p.probes, p.received)
	}
}
