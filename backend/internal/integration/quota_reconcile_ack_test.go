package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	rc "github.com/aoagents/agent-orchestrator/backend/internal/review"
	rs "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	ss "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	sm "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
)

type agents679 struct{}

func (agents679) Agent(h domain.AgentHarness) (ports.Agent, bool) {
	if h == domain.HarnessCodex {
		return codex.New(), true
	}
	return claudecode.New(), true
}

type receiver679 struct {
	s       *quotaStack
	w       domain.SessionRecord
	now     time.Time
	writes  []string
	ack     int
	lost    bool
	cancels int
}

func (r *receiver679) Send(ctx context.Context, id domain.SessionID, msg string) error {
	if msg == "" {
		return nil
	}
	key, ok := domain.CoordinationDeliveryID(msg)
	if !ok || id != r.w.ID {
		r.s.t.Fatalf("bad envelope %q %v", key, id)
	}
	r.writes = append(r.writes, key)
	if r.lost {
		return errors.New("simulated lost ACK after native receive")
	}
	r.ack++
	r.http(map[string]any{"observedAt": r.now, "event": "user-prompt-submit", "state": "active", "launchId": r.w.Metadata.RuntimeLaunchID, "conversationCheckpointOrigin": "coordination", "coordinationId": key})
	return nil
}

type launcher679 struct {
	rc.Launcher
	r *receiver679
}

func (l launcher679) Cancel(context.Context, string, domain.ReviewerHarness) error {
	l.r.cancels++
	return nil
}
func (r *receiver679) wire() {
	s := r.s
	clock := func() time.Time { return r.now }
	s.lcm = lifecycle.New(s.store, r, lifecycle.WithClock(clock), lifecycle.WithQuotaVerifier(lifecycle.NewSiblingQuotaEvidence(s.store, clock)), lifecycle.WithQuotaHeadSource(func(context.Context, domain.SessionRecord) (ports.WorkspaceObservation, error) { return s.head, nil }))
	delivery := sm.New(sm.Deps{Runtime: &stubRuntime{}, Agents: agents679{}, Workspace: s.ws, Store: s.store, Messenger: r, Lifecycle: s.lcm, LookPath: func(string) (string, error) { return "/usr/bin/true", nil }})
	s.lcm.SetSemanticResumer(delivery)
	svc := rs.New(rc.New(rc.Deps{Store: s.store, Sessions: s.store, PRs: s.store, Projects: s.store, Launcher: launcher679{r: r}}), s.store)
	s.lcm.SetStaleReviewRetirer(func(ctx context.Context, id domain.SessionID) error { _, err := svc.Cancel(ctx, id); return err })
}
func (r *receiver679) restart() {
	if err := r.s.store.Close(); err != nil {
		r.s.t.Fatal(err)
	}
	r.s.open()
	r.wire()
}
func (r *receiver679) status() domain.Session {
	r.http(nil)
	v, err := ss.New(r.s.mgr, r.s.store).Get(context.Background(), r.w.ID)
	if err != nil {
		r.s.t.Fatal(err)
	}
	r.s.t.Logf("status=%s display=%s scm=%s receipt=%+v writes=%v ack=%d", v.Status, v.DisplayStatus, v.SCMStatus, r.s.receipt(r.w.ID), r.writes, r.ack)
	return v
}
func (r *receiver679) fail() {
	at := r.now
	reset := at.Add(time.Minute)
	r.http(map[string]any{"observedAt": at, "event": "stop-failure", "state": "waiting_input", "launchId": r.w.Metadata.RuntimeLaunchID, "errorClass": "api_error", "errorStatus": 429, "errorReason": "usage_limit", "errorProviderCode": 1308, "errorResetAt": reset})
	r.pr(false, "h1")
}
func (r *receiver679) pr(merged bool, head string) {
	pr := domain.PullRequest{URL: quotaPRURL, SessionID: r.w.ID, Number: 7, HeadSHA: head, Merged: merged}
	if merged {
		pr.MergedAtProvider = r.now
		pr.MergeCommitSHA = "m1"
	}
	r.s.observePR(pr, r.now.Add(time.Second))
}
func setup679(t *testing.T) *receiver679 {
	s := newQuotaStack(t, "h1")
	r := &receiver679{s: s, w: s.worker("w679"), now: time.Now().UTC().Truncate(time.Millisecond).Add(time.Second)}
	r.wire()
	r.fail()
	return r
}
func TestProbe679Ack(t *testing.T) {
	r := setup679(t)
	s := r.s
	r.status()
	s.poll()
	r.now = r.now.Add(2 * time.Minute)
	s.poll()
	if len(r.writes) != 0 || s.receipt(r.w.ID) != nil {
		t.Fatal("early")
	}
	s.served(r.now.Add(-time.Second))
	s.poll()
	s.poll()
	v := r.status()
	if r.ack != 1 || len(r.writes) != 1 || v.Status != domain.StatusWorking {
		t.Fatal("missing accepted continuation")
	}
	r.restart()
	s.poll()
	r.status()
	if len(r.writes) != 1 {
		t.Fatal("duplicate after ACK")
	}
	r.now = r.now.Add(time.Second)
	r.fail()
	r.now = r.now.Add(2 * time.Minute)
	sib := s.worker("another")
	s.hook(sib, domain.ActivityIdle, r.now.Add(-time.Second), "stop", nil)
	s.poll()
	r.status()
	if len(r.writes) > 1 {
		t.Error("second automatic resume in same episode")
	}
}

type neverSent679 struct{}

func (neverSent679) SendSemantic(context.Context, domain.SessionID, string, string) error {
	return ports.ErrSemanticNotSent
}
func TestProbe679Recovery(t *testing.T) {
	for _, kind := range []string{"before", "merge", "moved", "unknown", "quota_unknown", "lost", "lost_merge"} {
		t.Run(kind, func(t *testing.T) {
			r := setup679(t)
			s := r.s
			r.now = r.now.Add(2 * time.Minute)
			s.served(r.now.Add(-time.Second))
			if kind == "lost" || kind == "lost_merge" {
				r.lost = true
			} else {
				s.lcm.SetSemanticResumer(neverSent679{})
			}
			s.poll()
			s.poll()
			r.status()
			d := s.receipt(r.w.ID)
			if d == nil || d.AcceptedAt != nil || d.Attempts != 1 {
				t.Fatal("bad intent")
			}
			if kind == "lost" && len(r.writes) != 1 {
				t.Fatal("lost fixture did not deliver")
			}
			r.lost = false
			r.restart()
			r.now = r.now.Add(time.Second)
			switch kind {
			case "merge", "lost_merge":
				r.pr(true, "h1")
			case "moved":
				r.pr(false, "h2")
			case "unknown":
				s.head.HeadSHA = ""
			case "quota_unknown":
				rec, _, _ := s.store.GetSession(context.Background(), r.w.ID)
				rec.Metadata.ProviderBaseURL = ""
				if err := s.store.UpdateSession(context.Background(), rec); err != nil {
					t.Fatal(err)
				}
				current, _, _ := s.store.GetSession(context.Background(), r.w.ID)
				if lifecycle.NewSiblingQuotaEvidence(s.store, func() time.Time { return r.now }).VerifyQuota(context.Background(), current) != ports.QuotaStateUnknown {
					t.Fatal("not unknown")
				}
			}
			s.poll()
			s.poll()
			r.status()
			switch kind {
			case "before":
				if len(r.writes) != 1 || r.writes[0] != d.DeliveryID || r.ack != 1 {
					t.Fatal("missing recovery")
				}
			case "lost", "lost_merge":
				if len(r.writes) > 1 {
					t.Error("uncertain delivery replayed")
				}
				if kind == "lost_merge" {
					d2 := s.receipt(r.w.ID)
					if d2 == nil || d2.Outcome != domain.TurnReconcileMergedExternally || r.status().Status == domain.StatusNeedsInput {
						t.Fatal("merged uncertain delivery not retired")
					}
				}
			default:
				if d2 := s.receipt(r.w.ID); d2 != nil && d2.Attempts > 1 {
					t.Error("retry attempted despite changed evidence")
				}
				if len(r.writes) != 0 {
					t.Error("recovery ignored SCM")
				}
			}
		})
	}
}
func TestProbe679Merge(t *testing.T) {
	r := setup679(t)
	s := r.s
	ctx := context.Background()
	at := r.now
	id := r.w.ID
	if err := s.store.UpsertReview(ctx, domain.Review{ID: "rev", SessionID: id, ProjectID: r.w.ProjectID, Harness: domain.ReviewerCodex, PRURL: quotaPRURL, ReviewerHandleID: "fake", ReviewerLaunchID: "launch", ReviewerActivityState: domain.ActivityActive, CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.InsertReviewRun(ctx, domain.ReviewRun{ID: "run", ReviewID: "rev", SessionID: id, Harness: domain.ReviewerCodex, PRURL: quotaPRURL, TargetSHA: "h1", Status: domain.ReviewRunRunning, CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Second)
	r.pr(true, "h1")
	s.poll()
	r.status()
	r.restart()
	s.poll()
	v := r.status()
	run, ok, err := s.store.GetReviewRun(ctx, "run")
	t.Logf("review=%s cancels=%d", run.Status, r.cancels)
	d := s.receipt(id)
	if err != nil || !ok || run.Status != domain.ReviewRunCancelled || d == nil || d.ReviewRetiredAt == nil || d.Outcome != domain.TurnReconcileMergedExternally || r.cancels != 1 || len(r.writes) != 0 || s.ws.destroyed != 0 {
		t.Fatal("retirement failed")
	}
	if v.Status == domain.StatusNeedsInput {
		t.Error("still needs input after merge")
	}
}
func (r *receiver679) http(body map[string]any) {
	s := r.s
	router := httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Sessions: ss.New(s.mgr, s.store), Activity: s.lcm}, httpd.ControlDeps{})
	url := "/api/v1/sessions/" + string(r.w.ID)
	method := "GET"
	if body != nil {
		method = "POST"
		url += "/activity"
	}
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, url, bytes.NewReader(b))
	req.Host = "localhost"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		s.t.Fatalf("%s failed %d %.300s", method, rec.Code, rec.Body.String())
	}
	if body == nil {
		var v map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			s.t.Fatal(err)
		}
		v = v["session"].(map[string]any)
		s.t.Logf("GET status=%v display=%v scm=%v failure=%v", v["status"], v["displayStatus"], v["scmStatus"], v["turnFailure"])
	}
}

func TestProbe679Codex(t *testing.T) {
	s := newQuotaStack(t, "h1")
	w := s.worker("codex679")
	w.Harness = domain.HarnessCodex
	if err := s.store.UpdateSession(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	r := &receiver679{s: s, w: w, now: time.Now().UTC().Truncate(time.Millisecond).Add(time.Second)}
	r.wire()
	r.fail()
	r.now = r.now.Add(2 * time.Minute)
	s.served(r.now.Add(-time.Second))
	r.status()
	s.poll()
	v := r.status()
	if v.Harness != domain.HarnessCodex {
		t.Fatal("wrong harness")
	}
	if r.ack != 0 || len(r.writes) != 0 {
		t.Error("unsafe codex continuation")
	}
	if d := s.receipt(r.w.ID); d == nil || d.Outcome != domain.TurnReconcileBlocked || d.AcceptedAt != nil {
		t.Fatal("Codex unsupported native acceptance not reported")
	}
}

type afterAck679 struct{ inner ports.SemanticMessenger }

func (a afterAck679) SendSemantic(ctx context.Context, id domain.SessionID, msg, key string) error {
	if err := a.inner.SendSemantic(ctx, id, msg, key); err != nil {
		return err
	}
	return errors.New("simulated interruption after recorded hook before reducer returns")
}
func TestProbe679AfterAck(t *testing.T) {
	r := setup679(t)
	s := r.s
	mgr := sm.New(sm.Deps{Runtime: &stubRuntime{}, Agents: agents679{}, Workspace: s.ws, Store: s.store, Messenger: r, Lifecycle: s.lcm, LookPath: func(string) (string, error) { return "/usr/bin/true", nil }})
	s.lcm.SetSemanticResumer(afterAck679{mgr})
	r.now = r.now.Add(2 * time.Minute)
	s.served(r.now.Add(-time.Second))
	s.poll()
	r.status()
	r.restart()
	s.poll()
	s.poll()
	v := r.status()
	if r.ack != 1 || len(r.writes) != 1 || v.Status != domain.StatusWorking {
		t.Fatal("lost or repeated ACK")
	}
}
func TestProbe679Fresh(t *testing.T) {
	for _, kind := range []string{"no_evidence", "moved", "unknown", "closed", "stale", "prompt_only", "before_reset", "old_merge", "different_account", "default_moved", "unbound"} {
		t.Run(kind, func(t *testing.T) {
			r := setup679(t)
			s := r.s
			r.now = r.now.Add(2 * time.Minute)
			switch kind {
			case "moved":
				r.pr(false, "h2")
			case "unknown":
				s.head.HeadSHA = ""
			case "closed":
				s.observePR(domain.PullRequest{URL: quotaPRURL, SessionID: r.w.ID, Number: 7, HeadSHA: "h1", Closed: true}, r.now)
			case "stale":
				r.now = r.now.Add(72 * time.Hour)
			case "prompt_only":
				sib := s.worker("other")
				s.hook(sib, domain.ActivityActive, r.now.Add(-time.Second), "user-prompt-submit", nil)
			case "old_merge":
				s.observePR(domain.PullRequest{URL: quotaPRURL, SessionID: r.w.ID, Number: 7, HeadSHA: "h1", Merged: true, MergeCommitSHA: "old", MergedAtProvider: r.now.Add(-4 * time.Minute)}, r.now)
			case "different_account", "default_moved", "unbound":
				account := "quota-fixture-b"
				if kind != "different_account" {
					account = ""
				}
				if kind == "default_moved" {
					if err := s.store.SetAgentAccountDefault(context.Background(), domain.AgentAccountProviderClaude, "quota-fixture-a"); err != nil {
						t.Fatal(err)
					}
				}
				sib := s.workerForAccount("other-account", account)
				s.hook(sib, domain.ActivityIdle, r.now.Add(-time.Second), "stop", nil)
				if kind == "default_moved" {
					if err := s.store.SetAgentAccountDefault(context.Background(), domain.AgentAccountProviderClaude, "quota-fixture-b"); err != nil {
						t.Fatal(err)
					}
				}
			case "before_reset":
				r.now = r.now.Add(-90 * time.Second)
			}
			if kind != "no_evidence" && kind != "prompt_only" && kind != "old_merge" && kind != "different_account" && kind != "default_moved" && kind != "unbound" {
				s.served(r.now.Add(-time.Second))
			}
			s.poll()
			s.poll()
			r.status()
			if len(r.writes) > 0 {
				t.Error("sent without sufficient evidence")
			}
			if d := s.receipt(r.w.ID); d != nil && d.Outcome == domain.TurnReconcileMergedExternally {
				t.Error("false completion")
			}
		})
	}
}

// An observed merge cannot have happened after the observation or in the future.
func TestQuotaReconcileMergeTimestampConsistency(t *testing.T) {
	for _, kind := range []string{"past", "absent", "future", "after_observation"} {
		t.Run(kind, func(t *testing.T) {
			r := setup679(t)
			s := r.s
			ctx := context.Background()
			at := r.now
			id := r.w.ID
			if err := s.store.UpsertReview(ctx, domain.Review{ID: "rev", SessionID: id, ProjectID: r.w.ProjectID, Harness: domain.ReviewerCodex, PRURL: quotaPRURL, ReviewerHandleID: "fake", ReviewerLaunchID: "launch", ReviewerActivityState: domain.ActivityActive, CreatedAt: at, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.InsertReviewRun(ctx, domain.ReviewRun{ID: "run", ReviewID: "rev", SessionID: id, Harness: domain.ReviewerCodex, PRURL: quotaPRURL, TargetSHA: "h1", Status: domain.ReviewRunRunning, CreatedAt: at}); err != nil {
				t.Fatal(err)
			}
			r.now = r.now.Add(2 * time.Minute)
			merged := r.now.Add(-time.Minute)
			if kind == "absent" {
				merged = time.Time{}
			}
			if kind == "future" {
				merged = r.now.Add(24 * time.Hour)
			}
			seenAt := r.now
			if kind == "after_observation" {
				merged = r.now.Add(-time.Second)
				seenAt = r.now.Add(-2 * time.Second)
			}
			s.observePR(domain.PullRequest{SessionID: id, URL: quotaPRURL, Number: 7, Merged: true, HeadSHA: "h1", MergeCommitSHA: "m1", MergedAtProvider: merged}, seenAt)
			prs, err := s.store.ListPRsBySession(ctx, id)
			if err != nil || len(prs) != 1 || !prs[0].MergedAtProvider.Equal(merged) || !prs[0].LastSeenAt.Equal(seenAt) {
				t.Fatalf("invalid fixture %+v %v", prs, err)
			}
			t.Logf("now=%v seen=%v merged=%v", r.now, prs[0].LastSeenAt, prs[0].MergedAtProvider)
			s.poll()
			r.status()
			r.restart()
			s.poll()
			v := r.status()
			run, ok, err := s.store.GetReviewRun(ctx, "run")
			t.Logf("review=%s cancels=%d", run.Status, r.cancels)
			d := s.receipt(id)
			if kind != "past" {
				if err != nil || !ok || run.Status != domain.ReviewRunRunning || d != nil || r.cancels != 0 || len(r.writes) != 0 || v.Status == domain.StatusMerged {
					t.Errorf("untrusted merge changed review=%v cancels=%d status=%s receipt=%+v", run.Status, r.cancels, v.Status, d)
				}
				return
			}
			if err != nil || !ok || run.Status != domain.ReviewRunCancelled || d == nil || d.ReviewRetiredAt == nil || d.Outcome != domain.TurnReconcileMergedExternally || r.cancels != 1 || len(r.writes) != 0 || s.ws.destroyed != 0 {
				t.Fatal("retirement failed")
			}
			if v.Status != domain.StatusMerged || v.SCMStatus != domain.StatusMerged || v.DisplayStatus != "Merged" {
				t.Error("still needs input after merge")
			}
		})
	}
}
