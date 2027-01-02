package controllers_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
)

type fakeQAService struct {
	listErr    error
	triggerErr error
	submitErr  error
	list       qasvc.SessionQA
	trigger    qasvc.TriggerResult
	run        domain.QARun
	triggered  []string
	submitted  []string
	scenarios  []domain.QAScenario
}

func (f *fakeQAService) List(_ context.Context, _ domain.SessionID) (qasvc.SessionQA, error) {
	return f.list, f.listErr
}

func (f *fakeQAService) Trigger(_ context.Context, workerID domain.SessionID, prURL string, source domain.ReviewTriggerSource) (qasvc.TriggerResult, error) {
	f.triggered = []string{string(workerID), prURL, string(source)}
	return f.trigger, f.triggerErr
}

func (f *fakeQAService) Submit(_ context.Context, workerID domain.SessionID, runID, prURL, targetSHA string, scenarios []domain.QAScenario) (domain.QARun, error) {
	f.submitted = []string{string(workerID), runID, prURL, targetSHA}
	f.scenarios = scenarios
	return f.run, f.submitErr
}

func newQATestServer(t *testing.T, svc qasvc.Manager) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{QA: svc}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	return srv
}

func TestQARoutesWithoutServiceReturnNotImplemented(t *testing.T) {
	srv := newQATestServer(t, nil)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/sessions/mer-1/qa"},
		{http.MethodPost, "/api/v1/sessions/mer-1/qa/trigger"},
		{http.MethodPost, "/api/v1/sessions/mer-1/qa/submit"},
	} {
		body, status, headers := doRequest(t, srv, route.method, route.path, "")
		assertJSON(t, headers)
		if status != http.StatusNotImplemented {
			t.Fatalf("%s %s status = %d, want 501\nbody=%s", route.method, route.path, status, body)
		}
	}
}

func TestQATriggerStartsAPassOrNamesTheGate(t *testing.T) {
	svc := &fakeQAService{}
	srv := newQATestServer(t, svc)

	run := domain.QARun{ID: "qa-1", PRURL: "https://github.com/example/repo/pull/7", TargetSHA: "1111", Status: domain.ReviewRunRunning}
	svc.trigger = qasvc.TriggerResult{PR: qacore.PRQAState{PRURL: run.PRURL, TargetSHA: run.TargetSHA, Reason: qacore.QAReasonRunExists}, Run: run, Created: true}
	body, status, headers := doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/trigger", `{"prUrl":"https://github.com/example/repo/pull/7"}`)
	assertJSON(t, headers)
	if status != http.StatusCreated || !strings.Contains(string(body), `"created":true`) || !strings.Contains(string(body), `"id":"qa-1"`) {
		t.Fatalf("created trigger status=%d body=%s", status, body)
	}
	if strings.Join(svc.triggered, "|") != "mer-1|https://github.com/example/repo/pull/7|manual" {
		t.Fatalf("service got %v, want the worker, the PR and a manual source", svc.triggered)
	}

	svc.trigger.Created = false
	_, status, _ = doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/trigger", "")
	if status != http.StatusOK || svc.triggered[1] != "" {
		t.Fatalf("reused trigger status=%d forwarded=%v, want 200 and an empty PR", status, svc.triggered)
	}

	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"gate closed", &qasvc.GateError{Reason: qacore.QAReasonNotApproved}, http.StatusConflict, "QA_GATE_CLOSED"},
		{"stale", &qasvc.GateError{Reason: qacore.QAReasonDisabled}, http.StatusConflict, "QA_GATE_CLOSED"},
		{"invalid", qasvc.ErrQAInvalid, http.StatusUnprocessableEntity, "QA_INVALID"},
		{"not found", qasvc.ErrQANotFound, http.StatusNotFound, "QA_NOT_FOUND"},
		{"authentication", qasvc.ErrQAAuthRequired, http.StatusConflict, "QA_AUTH_REQUIRED"},
		{"unavailable", qasvc.ErrQAUnavailable, http.StatusConflict, "QA_UNAVAILABLE"},
	} {
		svc.triggerErr = tc.err
		body, status, _ := doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/trigger", "")
		assertErrorCode(t, body, status, tc.status, tc.code)
		if tc.name == "gate closed" && !strings.Contains(string(body), qacore.QAReasonNotApproved) {
			t.Fatalf("gate error body = %s, want the reason %q", body, qacore.QAReasonNotApproved)
		}
	}

	_, status, _ = doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/trigger", `{`)
	if status != http.StatusBadRequest {
		t.Fatalf("malformed trigger body status = %d, want 400", status)
	}
}

func TestQASubmitRecordsTheReportForTheNamedPass(t *testing.T) {
	svc := &fakeQAService{}
	srv := newQATestServer(t, svc)

	svc.run = domain.QARun{ID: "qa-1", PRURL: "https://github.com/example/repo/pull/7", TargetSHA: "1111", Status: domain.ReviewRunComplete, Verdict: domain.QAVerdictFailed}
	body, status, headers := doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/submit",
		`{"runId":" qa-1 ","prUrl":" https://github.com/example/repo/pull/7 ","targetSha":" 1111 ","scenarios":[{"action":"click","expected":"opens","actual":"nothing","evidence":"a.png","outcome":"failed"}]}`)
	assertJSON(t, headers)
	if status != http.StatusOK || !strings.Contains(string(body), `"verdict":"failed"`) {
		t.Fatalf("submit status=%d body=%s", status, body)
	}
	if strings.Join(svc.submitted, "|") != "mer-1|qa-1|https://github.com/example/repo/pull/7|1111" {
		t.Fatalf("service got %v, want the trimmed run, PR and commit", svc.submitted)
	}
	if len(svc.scenarios) != 1 || svc.scenarios[0].Evidence != "a.png" || svc.scenarios[0].Outcome != domain.QAVerdictFailed {
		t.Fatalf("service got scenarios %+v", svc.scenarios)
	}

	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{qasvc.ErrQAStale, http.StatusConflict, "QA_STALE"},
		{qasvc.ErrQAConflict, http.StatusConflict, "QA_CONFLICT"},
		{qasvc.ErrQAInvalid, http.StatusUnprocessableEntity, "QA_INVALID"},
		{qasvc.ErrQANotFound, http.StatusNotFound, "QA_NOT_FOUND"},
	} {
		svc.submitErr = tc.err
		body, status, _ := doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/submit", `{}`)
		assertErrorCode(t, body, status, tc.status, tc.code)
	}
	svc.submitErr = errors.New("database is locked")
	_, status, _ = doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/qa/submit", `{}`)
	if status != http.StatusInternalServerError {
		t.Fatalf("unexpected error status = %d, want 500", status)
	}
}

func TestQAListReturnsModeDecisionsAndPasses(t *testing.T) {
	svc := &fakeQAService{list: qasvc.SessionQA{Mode: qacore.ModeManual}}
	srv := newQATestServer(t, svc)
	body, status, headers := doRequest(t, srv, http.MethodGet, "/api/v1/sessions/mer-1/qa", "")
	assertJSON(t, headers)
	if status != http.StatusOK || !strings.Contains(string(body), `"mode":"manual"`) ||
		!strings.Contains(string(body), `"prs":[]`) || !strings.Contains(string(body), `"runs":[]`) {
		t.Fatalf("list status=%d body=%s", status, body)
	}

	svc.listErr = qasvc.ErrQANotFound
	body, status, _ = doRequest(t, srv, http.MethodGet, "/api/v1/sessions/mer-1/qa", "")
	assertErrorCode(t, body, status, http.StatusNotFound, "QA_NOT_FOUND")
}
