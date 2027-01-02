package githubapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

var botScope = bot.Scope{AppID: 1234, InstallationID: 9, RepositoryID: 10, ActorID: 11, Repository: bot.PilotRepository, Login: "aomate"}

type testInbox struct {
	events   []bot.Event
	revoked  bool
	reserved int
}

func (i *testInbox) PutReviewEvent(_ context.Context, _ string, e bot.Event) error {
	i.events = append(i.events, e)
	if e.Action == "revoke" {
		i.revoked = true
	}
	return nil
}

func (i *testInbox) ReviewRevoked(context.Context, string) (bool, error) { return i.revoked, nil }
func (i *testInbox) NextReviewEvent(context.Context, string) (*bot.Event, error) {
	if len(i.events) == 0 {
		return nil, nil
	}
	return &i.events[0], nil
}

func (i *testInbox) AckReviewEvent(context.Context, string, string) error { return nil }
func (i *testInbox) ReserveReview(context.Context, string, string, string, string) error {
	if i.reserved > 0 {
		return bot.ErrUnavailable
	}
	i.reserved++
	return nil
}

func TestReviewBotSignedScopeAndCommands(t *testing.T) {
	inbox := &testInbox{}
	a := ReviewApp{scope: botScope, secret: "fixture", store: inbox}
	payload := `{"action":"created","installation":{"id":9},"repository":{"id":10,"full_name":"axisrow/agent-orchestrator"},"issue":{"number":40,"pull_request":{}},"sender":{"id":33,"type":"User"},"comment":{"id":90,"user":{"id":33},"body":"@aomate review","created_at":"2020-01-02T00:00:00Z"}}`
	send := func(kind, body string, signed bool) int {
		r := httptest.NewRequest("POST", "/hooks/github", strings.NewReader(body))
		r.Header.Set("X-GitHub-Delivery", "delivery-id")
		r.Header.Set("X-GitHub-Event", kind)
		if signed {
			h := hmac.New(sha256.New, []byte(a.secret))
			_, _ = h.Write([]byte(body))
			r.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", h.Sum(nil)))
		}
		w := httptest.NewRecorder()
		a.Webhook(w, r)
		return w.Code
	}
	if send("issue_comment", payload, false) != 403 {
		t.Fatal("unsigned event")
	}
	// Keep the payload valid but sign it with the wrong secret.
	bad := httptest.NewRequest("POST", "/hooks/github", strings.NewReader(payload))
	bad.Header.Set("X-GitHub-Delivery", "bad-signature")
	bad.Header.Set("X-GitHub-Event", "issue_comment")
	h := hmac.New(sha256.New, []byte("different-fixture"))
	_, _ = h.Write([]byte(payload))
	bad.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", h.Sum(nil)))
	w := httptest.NewRecorder()
	a.Webhook(w, bad)
	if w.Code != 403 {
		t.Fatal("wrong signature", w.Code)
	}
	for _, tc := range []struct {
		from, to string
		want     int
	}{
		{`"id":9}`, `"id":8}`, 403},
		{`"id":10,`, `"id":12,`, 403},
		{"axisrow", "OrchestratorInc", 403},
		{"created", "edited", 204},
		{"pull_request", "regular_issue", 204},
		{"@aomate review", "@ao-review review", 204},
		{"User", "Bot", 204},
		{"@aomate review", "@aomate merge", 204},
	} {
		if got := send("issue_comment", strings.Replace(payload, tc.from, tc.to, 1), true); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	if len(inbox.events) != 0 {
		t.Fatal("unexpected event", inbox.events)
	}
	for i, cmd := range []string{bot.Review, bot.Full, bot.Pause, bot.Resume} {
		if send("issue_comment", strings.Replace(payload, "@aomate review", "@ao "+cmd, 1), true) != 204 {
			t.Fatal("legacy command", cmd)
		}
		if send("issue_comment", strings.Replace(payload, "@aomate review", "@aomate "+cmd, 1), true) != 202 {
			t.Fatal("rejected command", cmd)
		}
		if len(inbox.events) != i+1 || inbox.events[i].SenderID != 33 || inbox.events[i].Command != cmd {
			t.Fatal(inbox.events)
		}
	}
	for _, action := range []string{"opened", "ready_for_review", "synchronize", "converted_to_draft", "closed"} {
		body := fmt.Sprintf(`{"action":%q,"installation":{"id":9},"repository":{"id":10,"full_name":"axisrow/agent-orchestrator"},"number":20,"pull_request":{"number":20,"base":{"repo":{"id":10}}}}`, action)
		if send("pull_request", body, true) != 202 {
			t.Fatal(action)
		}
	}
	if send("installation_repositories", `{"action":"removed","installation":{"id":9},"repositories_removed":[{"id":10}]}`, true) != 202 || !inbox.revoked {
		t.Fatal("removal")
	}
	if _, err := a.Call(t.Context(), bot.Request{Scope: botScope, Op: "next"}); err != bot.ErrDenied {
		t.Fatal(err)
	}
}

func TestReviewBotRPCRequiresPinnedMTLSAndScope(t *testing.T) {
	leaf := &x509.Certificate{Raw: []byte("fixture")}
	a := ReviewApp{scope: botScope, daemonFingerprint: sha256.Sum256(leaf.Raw), store: &testInbox{}}
	call := func(chain, peer *x509.Certificate, scope bot.Scope) int {
		q, _ := json.Marshal(bot.Request{Scope: scope, Op: "next"})
		r := httptest.NewRequest("POST", "/review/v1", strings.NewReader(string(q)))
		if chain != nil {
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{chain}}, PeerCertificates: []*x509.Certificate{peer}}
		}
		w := httptest.NewRecorder()
		a.RPC(w, r)
		return w.Code
	}
	if call(nil, nil, botScope) != 403 || call(leaf, &x509.Certificate{}, botScope) != 403 || call(leaf, leaf, bot.Scope{}) != 400 || call(leaf, leaf, botScope) != 200 {
		t.Fatal("RPC caller validation")
	}
}

type botTransport func(*http.Request) (string, int)

func (f botTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, status := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

func TestReviewBotAuthoritativeRoles(t *testing.T) {
	role := "read"
	updated := "2020-01-02T00:00:00Z"
	api := "https://api.github.test"
	httpClient := &http.Client{Transport: botTransport(func(r *http.Request) (string, int) {
		if r.Method != "GET" {
			t.Fatal("role check wrote")
		}
		if strings.HasSuffix(r.URL.Path, "/issues/comments/90") {
			return fmt.Sprintf(`{"id":90,"body":"@aomate review","user":{"id":33,"type":"User","login":"alice"},"created_at":"2020-01-02T00:00:00Z","updated_at":%q,"issue_url":"https://api.github.test/repos/axisrow/agent-orchestrator/issues/40"}`, updated), 200
		}
		if !strings.HasSuffix(r.URL.Path, "/collaborators/alice/permission") {
			t.Fatal(r.URL)
		}
		return fmt.Sprintf(`{"permission":%q,"user":{"id":33}}`, role), 200
	})}
	b := botReader{&ReviewApp{scope: botScope, client: newAppTestClient(t, api, httpClient)}, "test"}
	e := bot.Event{Command: bot.Review, CommentID: 90, Number: 40, SenderID: 33, Created: time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)}
	for _, p := range []string{"read", "triage", "write", "admin"} {
		role = p
		ok, err := b.commandAllowed(t.Context(), e)
		if err != nil || ok != (p == "write" || p == "admin") {
			t.Fatal(p, ok, err)
		}
	}
	updated = "2020-01-02T01:00:00Z"
	if ok, _ := b.commandAllowed(t.Context(), e); ok {
		t.Fatal("edited command accepted")
	}
}

func TestReviewBotSnapshotLinkedIssues(t *testing.T) {
	base, head := strings.Repeat("b", 40), strings.Repeat("a", 40)
	pr := botPull{Base: botRef{SHA: base}, Head: botRef{SHA: head}, Changed: 1,
		Title: "Fixes #20", Body: "Keep this description. Closes #21. Resolves #20."}
	const valid = `{"number":20,"title":"task","body":"criteria"}`
	const other = "#21 other\nmore criteria"

	snapshot := func(t *testing.T, status int, body string) (bot.Snapshot, error) {
		t.Helper()
		var reads []string
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				t.Fatalf("unexpected method %s", r.Method)
			}
			code, data := http.StatusOK, ""
			switch path := strings.TrimPrefix(r.URL.Path, "/repos/"+botScope.Repository); path {
			case "/compare/" + base + "..." + head:
				data = fmt.Sprintf(`{"merge_base_commit":{"sha":%q},"files":[{"filename":"x","changes":1,"patch":"@@ -0,0 +1 @@\n+ok"}]}`, base)
			case "/contents/AGENTS.md":
				data = `{"content":"cnVsZXM=","encoding":"base64","type":"file"}`
			case "/issues/20":
				reads = append(reads, path)
				if status == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				code, data = status, body
			case "/issues/21":
				reads = append(reads, path)
				data = `{"number":21,"title":"other","body":"more criteria"}`
			case "/issues/22":
				code = http.StatusNotFound
			default:
				t.Fatalf("unexpected path %s", path)
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{}, Request: r}, nil
		})
		client := &Client{apiBaseURL: "https://api.github.test", httpClient: &http.Client{Transport: tr}}
		reader := botReader{app: &ReviewApp{scope: botScope, client: client}, token: "fixture"}
		s, err := reader.snapshot(t.Context(), pr, "", bot.ReviewDecision{Head: head, AllowSnapshot: true})
		if err == nil && !slices.Equal(reads, []string{"/issues/20", "/issues/21"}) {
			t.Fatalf("expected one read per distinct reference, got %v", reads)
		}
		return s, err
	}

	for _, tc := range []struct {
		name   string
		code   int
		data   string
		issues []string
	}{
		{"missing", 404, `{"message":"Not Found"}`, []string{other}},
		{"pull request", 200, `{"number":20,"pull_request":{},"body":"not an issue"}`, []string{other}},
		{"valid", 200, valid, []string{"#20 task\ncriteria", other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := snapshot(t, tc.code, tc.data)
			if err != nil || !slices.Equal(s.Issues, tc.issues) || s.Title != pr.Title || s.Description != pr.Body ||
				s.Rules != "rules" || s.MergeBase != base || len(s.Files) != 1 || s.Files[0].Patch != "@@ -0,0 +1 @@\n+ok" {
				t.Fatalf("unexpected snapshot %+v, err %v", s, err)
			}
		})
	}
	for _, status := range []int{401, 403, 429, 503} {
		var he *HTTPError
		if _, err := snapshot(t, status, "{}"); !errors.As(err, &he) || he.StatusCode != status {
			t.Fatalf("HTTP %d was not propagated: %v", status, err)
		}
	}
	if _, err := snapshot(t, 0, ""); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("network error was not propagated", err)
	}
	for _, body := range []string{`{"number":99,"pull_request":{}}`, `{"number":20,"body":"` + strings.Repeat("x", (16<<10)+1) + `"}`} {
		if _, err := snapshot(t, 200, body); !errors.Is(err, bot.ErrIncomplete) {
			t.Fatal("invalid issue should fail closed", err)
		}
	}
	pr.Body += " Fixes #22. Closes #23."
	if _, err := snapshot(t, 404, "{}"); !errors.Is(err, bot.ErrIncomplete) {
		t.Fatal("missing issues must still count toward the lookup limit", err)
	}
}

func approvedEvidence(target bot.Target) reviewEvidence {
	expires := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	return reviewEvidence{
		Policy:   bot.ReviewPolicy{Scope: botScope, OwnerID: 31, AuthenticatedID: 31, AuthExpiresAt: expires, TrustedAuthors: map[int64]time.Time{32: expires}},
		Approval: bot.ReviewApproval{Scope: botScope, Target: target, OwnerID: 31, HeadOwnerID: 30, AuthorID: 32, ApproverID: 31, ExpiresAt: expires},
		Author:   bot.ReviewActor{ID: 32, PermissionID: 32, RepositoryID: 10, Type: "User", Permission: "write"},
		Approver: bot.ReviewActor{ID: 31, PermissionID: 31, RepositoryID: 10, Type: "User", Permission: "admin"},
	}
}

func TestReviewBotExactReadAndSingleWriteShape(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := bot.Target{Number: 40, RepoID: 10, HeadRepoID: 10, HeadRef: "worker", BaseRef: "main", DefaultBranch: "main", Open: true, Head: head, Base: base}
	q := bot.Request{Scope: botScope, Target: target, Op: "snapshot"}
	writes, issueReads, ruleReads := 0, 0, 0
	authorID, headOwnerID, headRepoID := 32, 30, 10
	reviews := "[]"
	extra := ""
	manual := "[]"
	var tokenGrants []map[string]string
	reviewed := fmt.Sprintf(`{"user":{"id":11,"login":"aomate[bot]","type":"Bot"},"id":80,"node_id":"NODE","state":"COMMENTED","commit_id":%q,"body":"summary\n\n<!-- ao-review-run:run-1 -->"}`, head)
	tr := botTransport(func(r *http.Request) (string, int) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/"+botScope.Repository)
		if r.Method == "POST" {
			switch path {
			case "/app/installations/9/access_tokens":
				var req struct {
					Repositories []int64           `json:"repository_ids"`
					Permissions  map[string]string `json:"permissions"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Repositories) != 1 || req.Repositories[0] != 10 {
					t.Fatal("unscoped token")
				}
				tokenGrants = append(tokenGrants, req.Permissions)
				return `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`, 201
			case "/pulls/40/reviews":
				writes++
				var p struct {
					Commit      string `json:"commit_id"`
					Event, Body string
					Comments    []struct {
						Path, Side string
						Line       int
					}
				}
				if json.NewDecoder(r.Body).Decode(&p) != nil || p.Commit != head || p.Event != "REQUEST_CHANGES" || !strings.Contains(p.Body, "<!-- ao-review-run:run-1 -->") || len(p.Comments) != 1 || p.Comments[0].Line != 1 || p.Comments[0].Side != "RIGHT" {
					t.Fatal("wrong native review", p)
				}
				return reviewed, 201
			default:
				t.Fatalf("forbidden POST %s", path)
			}
		}
		if r.Method != "GET" {
			t.Fatalf("unexpected method %s", r.Method)
		}
		switch path {
		case "/app/installations/9":
			return fmt.Sprintf(`{"id":9,"app_id":1234,"app_slug":"aomate","repository_selection":"selected","permissions":{"metadata":"read","pull_requests":"write","contents":"read","issues":"read"%s}}`, extra), 200
		case "/pulls/40":
			return fmt.Sprintf(`{"number":40,"state":"open","title":"Fixes #20","body":"Closes #22. Fixes #20.","html_url":"https://github.com/axisrow/agent-orchestrator/pull/40","changed_files":1,"user":{"id":%d,"type":"User"},"base":{"ref":"main","sha":%q,"repo":{"owner":{"id":30},"id":10,"full_name":"axisrow/agent-orchestrator","default_branch":"main"}},"head":{"ref":"worker","sha":%q,"repo":{"owner":{"id":%d},"id":%d}}}`, authorID, base, head, headOwnerID, headRepoID), 200
		case "/compare/" + base + "..." + head:
			return fmt.Sprintf(`{"merge_base_commit":{"sha":%q},"files":[{"filename":"x","changes":1,"patch":"@@ -0,0 +1 @@\n+ok"}]}`, base), 200
		case "/contents/AGENTS.md":
			ruleReads++
			if r.URL.Query().Get("ref") != base {
				t.Fatal("untrusted head rules")
			}
			return `{"content":"cnVsZXM=","encoding":"base64","type":"file"}`, 200
		case "/issues/20":
			return `{"number":20,"title":"task","body":"criteria"}`, 200
		case "/issues/22":
			issueReads++
			if issueReads == 1 {
				return "{}", http.StatusServiceUnavailable
			}
			return "{}", http.StatusNotFound
		case "/pulls/40/reviews":
			return reviews, 200
		case "/issues/40/comments":
			return manual, 200
		default:
			t.Fatalf("unexpected path %s", path)
			return "", 404
		}
	})
	inbox := &testInbox{}
	a := ReviewApp{scope: botScope, client: newAppTestClient(t, "https://api.github.test", &http.Client{Transport: tr}), store: inbox}
	// Exercise the actual gateway before permitting any context reads.
	triage := func(reason string) {
		t.Helper()
		request := q
		request.Previous = strings.Repeat("c", 40)
		request.Target.HeadRepoID = int64(headRepoID)
		got, err := a.Call(t.Context(), request)
		snap := got.Snapshot
		if err != nil || got.Decision.AllowSnapshot || got.Decision.Reason != reason || got.Decision.Head != head || got.Decision.ObservedAt.IsZero() ||
			len(snap.Files) != 1 || snap.Files[0].Filename != "x" || snap.MergeBase != base || snap.DeltaFrom != "" ||
			snap.Title != "" || snap.Description != "" || snap.Rules != "" || len(snap.Issues) != 0 || ruleReads != 0 || issueReads != 0 || writes != 0 {
			t.Fatalf("expected diff only (%s), got %+v, err=%v", reason, got, err)
		}
	}
	triage("missing_provenance")
	e := approvedEvidence(target)
	var evidenceErr error
	a.evidence = func(context.Context, bot.Target, int64) (reviewEvidence, error) { return e, evidenceErr }
	evidenceErr = io.ErrUnexpectedEOF
	triage("missing_provenance")
	evidenceErr = nil
	authorID = 0
	triage("missing_provenance")
	authorID = 99
	triage("missing_provenance")
	authorID = 32
	headOwnerID = 99
	triage("fork_or_owner_mismatch")
	headOwnerID = 30
	headRepoID = 99
	triage("fork_or_owner_mismatch")
	headRepoID = 10
	e.Policy.TrustedAuthors = nil
	triage("author_not_granted")
	exactTarget := bot.Request{Scope: botScope, Target: target, Op: "target"}
	denied, err := a.Call(t.Context(), exactTarget)
	if err != nil || denied.Decision.AllowSnapshot || denied.Decision.Reason != "author_not_granted" || !denied.Target.Same(target) {
		t.Fatal("revoked exact target origin was not denied", denied, err)
	}
	e = approvedEvidence(target)
	allowed, err := a.Call(t.Context(), exactTarget)
	if err != nil || !allowed.Decision.AllowSnapshot || allowed.Decision.Head != head || !allowed.Target.Same(target) || writes != 0 || ruleReads != 0 || issueReads != 0 {
		t.Fatal("exact target must only return current origin evidence", allowed, err)
	}
	e = approvedEvidence(target)
	e.Approval.Target.Head = base
	triage("invalid_approval")
	e = approvedEvidence(target)
	e.Approver.Permission = "read"
	triage("unverified_approver")
	a.allowPublish = true
	for _, op := range []string{"publish", "retry"} {
		request := q
		request.Op = op
		request.Publication = bot.Publication{RunID: "run-1", Body: "summary", Event: "APPROVE"}
		if _, err := a.Call(t.Context(), request); err != bot.ErrDenied || writes != 0 || inbox.reserved != 0 {
			t.Fatal("denied origin reached publication", err)
		}
	}
	a.allowPublish = false
	e = approvedEvidence(target)
	// A transient error must abort the snapshot. A fresh read of the same
	// revision can then succeed without the missing issue from the PR body.
	var he *HTTPError
	if _, err := a.Call(t.Context(), q); !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable || writes != 0 {
		t.Fatal("snapshot should stop on a transient error", err, writes)
	}
	data, err := a.Call(t.Context(), q)
	if err != nil || !data.Decision.AllowSnapshot || data.Decision.Reason != "approved_read_only" || data.Snapshot.Rules != "rules" || data.Snapshot.Description != "Closes #22. Fixes #20." ||
		!slices.Equal(data.Snapshot.Issues, []string{"#20 task\ncriteria"}) || issueReads != 2 {
		t.Fatal(data, err)
	}
	q.Op = "publish"
	if _, err = a.Call(t.Context(), q); err != bot.ErrDenied {
		t.Fatal("server allowed publishing by default")
	}
	a.allowPublish = true
	q.Publication = bot.Publication{RunID: "run-1", Body: "summary", Event: "REQUEST_CHANGES", Findings: []bot.Finding{{Path: "x", Line: 2, Body: "fix"}}}
	if _, err = a.Call(t.Context(), q); err != bot.ErrEvidence || writes > 0 {
		t.Fatal("off-diff", err)
	}
	q.Publication.Findings[0].Line = 1
	reviews = "[" + strings.Replace(reviewed, "\"id\":11", "\"id\":33", 1) + "]"
	manual = `[{"body":"summary"}]`
	got, err := a.Call(t.Context(), q)
	if err != nil || !got.Proof.Manual || writes != 0 {
		t.Fatal(got, err)
	}
	manual = "[]"
	// Simulate a grant revoked between admission and the final PR re-fetch.
	source := a.evidence
	checks := 0
	a.evidence = func(context.Context, bot.Target, int64) (reviewEvidence, error) {
		checks++
		current := e
		if checks > 1 {
			current.Approver.Permission = "read"
		}
		return current, nil
	}
	if _, err := a.Call(t.Context(), q); err != bot.ErrDenied || checks != 2 || writes != 0 || inbox.reserved != 0 {
		t.Fatal("revoked approval reached publication", err, checks)
	}
	a.evidence = source
	got, err = a.Call(t.Context(), q)
	if err != nil || got.Proof.State != "COMMENTED" || writes != 1 || inbox.reserved != 1 {
		t.Fatal(got, err, writes)
	}
	grants := tokenGrants[len(tokenGrants)-1]
	if len(grants) != 1 || grants["pull_requests"] != "write" {
		t.Fatal(grants)
	}
	q.Op = "retry"
	// The earlier POST is still invisible to GET. The RPC must not post again.
	reviews = "[]"
	if _, err := a.Call(t.Context(), q); err != bot.ErrUnavailable || writes != 1 {
		t.Fatal("invisible POST was retried", err, writes)
	}
	reviews = "[" + reviewed + "]"
	got, err = a.Call(t.Context(), q)
	if err != nil || got.Proof.ID != "80" || writes != 1 || inbox.reserved != 1 {
		t.Fatal("duplicate", err)
	}
	q.Target.Head = base
	if _, err = a.Call(t.Context(), q); err != bot.ErrStale {
		t.Fatal("stale", err)
	}
	extra = `,"administration":"read"`
	if _, err = a.Call(t.Context(), q); err != bot.ErrDenied {
		t.Fatal("overprivileged installation", err)
	}
}
