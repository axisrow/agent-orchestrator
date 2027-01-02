package access

import (
	"context"
	"testing"
	"time"
)

var batchNow = time.Date(2027, 1, 2, 8, 54, 0, 0, time.UTC)

func authority(principal, session, incarnation, project string, action BatchAction) BatchAuthority {
	subject := Subject{PrincipalID: principal, SessionID: session, Incarnation: incarnation}
	return BatchAuthority{
		Caller:  subject,
		Session: SessionAuthority{Subject: subject, ProjectID: project, Kind: "orchestrator", Active: true},
		Grant: BatchGrant{
			ID:      "grant-" + principal,
			Subject: subject, ProjectID: project, Action: action,
			ValidFrom: batchNow.Add(-time.Hour), ExpiresAt: batchNow.Add(time.Hour),
		},
	}
}

// These are inert counters, not a real queue or status API. They demonstrate
// the intended caller contract; actual atomic enforcement remains unwired.
type batchSink struct{ enqueued, disclosed int }

func (s *batchSink) attempt(ctx context.Context, resolve ResolveBatchAuthority, action BatchAction, project string, now time.Time) BatchDecision {
	d := CheckBatch(ctx, resolve, action, project, now)
	if d.Allowed() {
		switch action {
		case BatchSubmit:
			s.enqueued++
		case BatchStatus:
			s.disclosed++
		}
	}
	return d
}

func resolver(a BatchAuthority, ok bool) ResolveBatchAuthority {
	return func(context.Context, BatchAction) (BatchAuthority, bool) { return a, ok }
}

func TestBatchExactInternalIdentities(t *testing.T) {
	ctx := context.Background()
	a := authority("principal-a", "session-a", "incarnation-a", "project-a", BatchSubmit)
	b := authority("principal-b", "session-b", "incarnation-b", "project-a", BatchStatus)
	sink := batchSink{}
	if d := sink.attempt(ctx, resolver(a, true), BatchSubmit, "project-a", batchNow); !d.Allowed() {
		t.Fatal(d)
	}
	if d := sink.attempt(ctx, resolver(b, true), BatchStatus, "project-a", batchNow); !d.Allowed() {
		t.Fatal(d)
	}
	for _, attempt := range []struct {
		actual  BatchAuthority
		action  BatchAction
		project string
	}{
		{a, BatchStatus, "project-a"},
		{b, BatchSubmit, "project-a"},
		{a, BatchSubmit, "project-b"},
		{b, BatchStatus, "project-b"},
	} {
		if d := sink.attempt(ctx, resolver(attempt.actual, true), attempt.action, attempt.project, batchNow); d.Allowed() {
			t.Fatal("foreign project or ungranted action", d)
		}
	}
	// Even a different authenticated caller in the same project cannot borrow
	// A's grant. Preserve the current B session, substitute only A's grant.
	b.Grant = a.Grant
	if d := sink.attempt(ctx, resolver(b, true), BatchSubmit, "project-a", batchNow); d.Allowed() {
		t.Fatal("borrowed grant")
	}
	if sink != (batchSink{enqueued: 1, disclosed: 1}) {
		t.Fatal(sink)
	}
}

func TestBatchFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*BatchAuthority)
		want   BatchDecision
	}{
		{"missing caller", func(a *BatchAuthority) { a.Caller = Subject{} }, BatchNoAuthority},
		{"blank incarnation", func(a *BatchAuthority) { a.Caller.Incarnation = "" }, BatchNoAuthority},
		{"wildcard principal", func(a *BatchAuthority) { a.Caller.PrincipalID = "*" }, BatchNoAuthority},
		{"control in session", func(a *BatchAuthority) { a.Caller.SessionID += "\x00" }, BatchNoAuthority},
		{"stale session", func(a *BatchAuthority) { a.Session.Subject.Incarnation = "new-incarnation" }, BatchStaleSession},
		{"foreign current principal", func(a *BatchAuthority) { a.Session.Subject.PrincipalID = "principal-b" }, BatchStaleSession},
		{"inactive session", func(a *BatchAuthority) { a.Session.Active = false }, BatchStaleSession},
		{"worker", func(a *BatchAuthority) { a.Session.Kind = "worker" }, BatchWrongRole},
		{"review only", func(a *BatchAuthority) { a.Session.ReviewOnly = true }, BatchWrongRole},
		{"qa role", func(a *BatchAuthority) { a.Session.TaskRole = "qa" }, BatchWrongRole},
		{"unknown task role", func(a *BatchAuthority) { a.Session.TaskRole = "unknown" }, BatchWrongRole},
		{"unknown role", func(a *BatchAuthority) { a.Session.Kind = "" }, BatchWrongRole},
		{"foreign session project", func(a *BatchAuthority) { a.Session.ProjectID = "project-b" }, BatchWrongProject},
		{"missing grant", func(a *BatchAuthority) { a.Grant = BatchGrant{} }, BatchNoGrant},
		{"foreign grant", func(a *BatchAuthority) { a.Grant.Subject.PrincipalID = "principal-b" }, BatchNoGrant},
		{"grant stale incarnation", func(a *BatchAuthority) { a.Grant.Subject.Incarnation = "old-incarnation" }, BatchNoGrant},
		{"grant wildcard scope", func(a *BatchAuthority) { a.Grant.ProjectID = "*" }, BatchNoGrant},
		{"grant empty scope", func(a *BatchAuthority) { a.Grant.ProjectID = "" }, BatchNoGrant},
		{"grant operate", func(a *BatchAuthority) { a.Grant.Action = "operate" }, BatchNoGrant},
		{"grant read", func(a *BatchAuthority) { a.Grant.Action = "read" }, BatchNoGrant},
		{"revoked", func(a *BatchAuthority) { a.Grant.Revoked = true }, BatchInactiveGrant},
		{"expired exact boundary", func(a *BatchAuthority) { a.Grant.ExpiresAt = batchNow }, BatchInactiveGrant},
		{"missing expiration", func(a *BatchAuthority) { a.Grant.ExpiresAt = time.Time{} }, BatchInactiveGrant},
		{"missing start", func(a *BatchAuthority) { a.Grant.ValidFrom = time.Time{} }, BatchInactiveGrant},
		{"future start", func(a *BatchAuthority) { a.Grant.ValidFrom = batchNow.Add(time.Second) }, BatchInactiveGrant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, action := range []BatchAction{BatchSubmit, BatchStatus} {
				a := authority("principal-a", "session-a", "incarnation-a", "project-a", action)
				tc.mutate(&a)
				sink := batchSink{}
				if d := sink.attempt(context.Background(), resolver(a, true), action, "project-a", batchNow); d != tc.want || d.Allowed() {
					t.Fatalf("action %s: got %q; want refusal %q", action, d, tc.want)
				}
				if sink != (batchSink{}) {
					t.Fatal("denied action caused a side effect", sink)
				}
			}
		})
	}
}

func TestBatchMissingLookupAndUnknownActions(t *testing.T) {
	ctx := context.Background()
	a := authority("principal-a", "session-a", "incarnation-a", "project-a", BatchSubmit)
	sink := batchSink{}
	calls := 0
	resolve := func(context.Context, BatchAction) (BatchAuthority, bool) { calls++; return a, true }
	for _, action := range []BatchAction{"", "batch.*", "batch.submit ", "operate", "pr.merge", "shell"} {
		if d := sink.attempt(ctx, resolve, action, "project-a", batchNow); d != BatchUnknownAction {
			t.Fatal(action, d)
		}
	}
	for _, project := range []string{"", "*", "\xff", " project-a", "project-a ", "project-a\n"} {
		if d := sink.attempt(ctx, resolve, BatchStatus, project, batchNow); d != BatchUnknownScope {
			t.Fatal(project, d)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, d := range []BatchDecision{
		sink.attempt(canceled, resolve, BatchSubmit, "project-a", batchNow),
		sink.attempt(ctx, nil, BatchSubmit, "project-a", batchNow),
		sink.attempt(nil, resolve, BatchSubmit, "project-a", batchNow), //nolint:staticcheck // Deliberately test the missing-context refusal.
		sink.attempt(ctx, resolve, BatchSubmit, "project-a", time.Time{}),
		sink.attempt(ctx, resolver(a, false), BatchSubmit, "project-a", batchNow),
	} {
		if d != BatchNoAuthority {
			t.Fatal(d)
		}
	}
	if calls != 0 || sink != (batchSink{}) || (BatchDecision("")).Allowed() {
		t.Fatalf("unknown inputs reached trusted lookup or sink: %d %+v", calls, sink)
	}
}

func TestBatchRechecksAuthorityEveryCall(t *testing.T) {
	ctx := context.Background()
	a := authority("principal-a", "session-a", "incarnation-a", "project-a", BatchSubmit)
	calls := 0
	current := func(context.Context, BatchAction) (BatchAuthority, bool) { calls++; return a, true }
	sink := batchSink{}
	if d := sink.attempt(ctx, current, BatchSubmit, "project-a", batchNow); !d.Allowed() {
		t.Fatal(d)
	}
	a.Grant.Revoked = true
	if d := sink.attempt(ctx, current, BatchSubmit, "project-a", batchNow); d != BatchInactiveGrant {
		t.Fatal(d)
	}
	a.Grant.Revoked = false
	a.Session.Subject.Incarnation = "replacement"
	if d := sink.attempt(ctx, current, BatchSubmit, "project-a", batchNow); d != BatchStaleSession {
		t.Fatal(d)
	}
	if calls != 3 || sink != (batchSink{enqueued: 1}) {
		t.Fatal(calls, sink)
	}
	// Cancel during lookup, after pre-check, before any use.
	canceled, cancel := context.WithCancel(ctx)
	a.Session.Subject = a.Caller
	if d := sink.attempt(canceled, func(context.Context, BatchAction) (BatchAuthority, bool) {
		cancel()
		return a, true
	}, BatchSubmit, "project-a", batchNow); d != BatchNoAuthority || sink.enqueued != 1 {
		t.Fatal(d, sink)
	}
}
