package githubapp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type ReviewInbox interface {
	PutReviewEvent(context.Context, string, bot.Event) error
	ReviewRevoked(context.Context, string) (bool, error)
	NextReviewEvent(context.Context, string) (*bot.Event, error)
	AckReviewEvent(context.Context, string, string) error
	ReserveReview(context.Context, string, string, string, string) error
}

// ReviewApp has no push, merge, checkout, OAuth or worker-claim surface.
type ReviewApp struct {
	scope        bot.Scope
	secret       string
	store        ReviewInbox
	client       *Client
	allowPublish bool
	// Only the gateway can supply current operator evidence. An unconfigured
	// gateway serves metadata and the exact diff, never a full snapshot.
	evidence          func(context.Context, bot.Target, int64) (reviewEvidence, error)
	daemonFingerprint [32]byte
}

func NewReviewApp(scope bot.Scope, secret, pem string, fingerprint [32]byte, store ReviewInbox, allowPublish bool) (*ReviewApp, error) {
	if !scope.Valid() || strings.TrimSpace(secret) == "" || store == nil || fingerprint == [32]byte{} {
		return nil, bot.ErrDenied
	}
	key, err := parsePrivateKey(pem)
	if err != nil {
		return nil, err
	}
	client := &Client{appID: scope.AppID, privateKey: key, apiBaseURL: defaultAPIBaseURL, now: time.Now, httpClient: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	return &ReviewApp{allowPublish: allowPublish, scope: scope, secret: secret, store: store, client: client, daemonFingerprint: fingerprint}, nil
}

type botRepo struct {
	ID       int64
	Owner    botUser
	FullName string `json:"full_name"`
	Default  string `json:"default_branch"`
}

type botUser struct {
	ID          int64
	Login, Type string
}

type botComment struct {
	ID       int64
	Body     string
	User     botUser
	Created  time.Time `json:"created_at"`
	Updated  time.Time `json:"updated_at"`
	IssueURL string    `json:"issue_url"`
}

type botWebhook struct {
	Action       string
	Installation struct{ ID int64 }
	Repository   botRepo
	Removed      []botRepo `json:"repositories_removed"`
	Sender       botUser
	Comment      botComment
	Issue        struct {
		Number int
		PR     *struct{} `json:"pull_request"`
	}
	Pull *struct {
		Number int
		Base   struct{ Repo botRepo }
	} `json:"pull_request"`
	Number int
}

var deliveryPattern = regexp.MustCompile("^[A-Za-z0-9-]{1,100}$")

func (a *ReviewApp) Webhook(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	if a.secret == "" || !VerifyWebhook(a.secret, raw, r.Header.Get("X-Hub-Signature-256")) {
		w.WriteHeader(403)
		return
	}
	e := bot.Event{Delivery: r.Header.Get("X-GitHub-Delivery"), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
	var p botWebhook
	if !deliveryPattern.MatchString(e.Delivery) || json.Unmarshal(raw, &p) != nil {
		w.WriteHeader(400)
		return
	}
	if p.Installation.ID != a.scope.InstallationID {
		w.WriteHeader(403)
		return
	}
	kind := r.Header.Get("X-GitHub-Event")
	switch kind {
	case "installation":
		if p.Action != "deleted" && p.Action != "suspend" {
			w.WriteHeader(204)
			return
		}
		e.Action = "revoke"
	case "installation_repositories":
		if p.Action == "removed" {
			for _, repo := range p.Removed {
				if repo.ID == a.scope.RepositoryID {
					e.Action = "revoke"
				}
			}
		}
	default:
		if p.Repository.ID != a.scope.RepositoryID || !strings.EqualFold(p.Repository.FullName, a.scope.Repository) {
			w.WriteHeader(403)
			return
		}
		if p.Sender.ID == a.scope.ActorID {
			w.WriteHeader(204)
			return
		}
		switch kind {
		case "pull_request":
			if p.Pull == nil || p.Number < 1 || p.Pull.Number != p.Number || p.Pull.Base.Repo.ID != a.scope.RepositoryID {
				w.WriteHeader(400)
				return
			}
			switch p.Action {
			case "opened", "synchronize", "reopened", "ready_for_review", "converted_to_draft", "edited", "labeled", "unlabeled", "closed":
				e.Number, e.Action = p.Number, p.Action
			}
		case "issue_comment":
			if p.Action == "created" && p.Issue.PR != nil && p.Issue.Number > 0 && p.Comment.ID > 0 && p.Sender.ID > 0 && p.Sender.Type == "User" && p.Comment.User.ID == p.Sender.ID {
				if command := bot.Command(p.Comment.Body); command != "" {
					e.Action = "command"
					e.Command = command
					e.Number = p.Issue.Number
					e.CommentID = p.Comment.ID
					e.SenderID = p.Sender.ID
					e.Created = p.Comment.Created
				}
			}
		}
	}
	if e.Action == "" {
		w.WriteHeader(204)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := a.store.PutReviewEvent(ctx, a.scope.Key(), e); err != nil {
		if errors.Is(err, bot.ErrDenied) {
			w.WriteHeader(409)
		} else {
			w.WriteHeader(503)
		}
		return
	}
	w.WriteHeader(202)
}

// RPC runs behind a TLS listener requesting client certificates. Public
// GitHub webhooks do not present one. Pin the verified leaf to one daemon.
func (a *ReviewApp) RPC(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 || sha256.Sum256(r.TLS.PeerCertificates[0].Raw) != a.daemonFingerprint {
		w.WriteHeader(403)
		return
	}
	var q bot.Request
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || q.Scope != a.scope {
		w.WriteHeader(400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	out, err := a.Call(ctx, q)
	if err != nil {
		out = bot.Response{Error: bot.ErrUnavailable.Error()}
		for _, known := range []error{bot.ErrDenied, bot.ErrStale, bot.ErrIncomplete, bot.ErrRate, bot.ErrRejected} {
			if errors.Is(err, known) {
				out.Error = known.Error()
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

func (a *ReviewApp) token(ctx context.Context, write bool) (string, error) {
	var installation struct {
		Installation
		AppID   int64  `json:"app_id"`
		AppSlug string `json:"app_slug"`
	}
	if err := a.client.appJSON(ctx, "GET", fmt.Sprintf("/app/installations/%d", a.scope.InstallationID), nil, &installation); err != nil {
		return "", err
	}
	if installation.AppID != a.scope.AppID || installation.AppSlug != a.scope.Login || installation.ID != a.scope.InstallationID || installation.SuspendedAt != nil || installation.RepositorySelection != "selected" {
		return "", bot.ErrDenied
	}
	allowed := map[string]string{"metadata": "read", "contents": "read", "pull_requests": "write", "issues": "read"}
	for permission, value := range installation.Permissions {
		if allowed[permission] != value {
			return "", bot.ErrDenied
		}
	}
	for k, v := range allowed {
		if installation.Permissions[k] != v {
			return "", bot.ErrDenied
		}
	}
	grants := map[string]string{"contents": "read", "pull_requests": "read", "issues": "read"}
	if write {
		grants = map[string]string{"pull_requests": "write"}
	}
	t, err := a.client.createInstallationToken(ctx, a.scope.InstallationID, map[string]any{"repository_ids": []int64{a.scope.RepositoryID}, "permissions": grants})
	if err != nil {
		return "", err
	}
	if !t.ExpiresAt.After(a.client.now()) {
		return "", bot.ErrDenied
	}
	return t.Token, nil
}

type botReader struct {
	app   *ReviewApp
	token string
}

func (b botReader) get(ctx context.Context, path string, out any) error {
	return b.app.client.userJSON(ctx, b.token, "GET", "/repos/"+b.app.scope.Repository+path, nil, out)
}

func (b botReader) commandAllowed(ctx context.Context, e bot.Event) (bool, error) {
	var c botComment
	err := b.get(ctx, fmt.Sprintf("/issues/comments/%d", e.CommentID), &c)
	var he *HTTPError
	if errors.As(err, &he) && he.StatusCode == 404 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if c.ID != e.CommentID || c.User.ID != e.SenderID || c.User.Type != "User" || !deliveryPattern.MatchString(c.User.Login) || !c.Created.Equal(e.Created) || !c.Created.Equal(c.Updated) || bot.Command(c.Body) != e.Command || c.IssueURL != fmt.Sprintf("%s/repos/%s/issues/%d", b.app.client.apiBaseURL, b.app.scope.Repository, e.Number) {
		return false, nil
	}
	var auth struct {
		Permission string
		User       botUser
	}
	if err = b.get(ctx, "/collaborators/"+c.User.Login+"/permission", &auth); err != nil {
		return false, err
	}
	return bot.HasWritePermission(e.SenderID, auth.User.ID, auth.Permission), nil
}

type reviewEvidence struct {
	Policy           bot.ReviewPolicy
	Approval         bot.ReviewApproval
	Author, Approver bot.ReviewActor
}

// Bind the server-side permission evidence to the freshly fetched PR. Neither
// webhook senders nor RPC callers can assert an author, policy or approval.
func (a *ReviewApp) decide(ctx context.Context, pr botPull) bot.ReviewDecision {
	t := pr.target()
	o := bot.ReviewOrigin{
		Target: t, RepoOwnerID: pr.Base.Repo.Owner.ID, HeadOwnerID: pr.Head.Repo.Owner.ID,
		ObservedAt: a.client.now(),
	}
	denied := bot.ReviewDecision{Head: t.Head, ObservedAt: o.ObservedAt, Origin: "unknown", Reason: "missing_provenance"}
	if a.evidence == nil || pr.User.ID <= 0 || pr.User.Type != "User" {
		return denied
	}
	e, err := a.evidence(ctx, t, pr.User.ID)
	if err != nil || e.Policy.Scope != a.scope || e.Author.ID != pr.User.ID || e.Author.Type != pr.User.Type {
		return denied
	}
	o.Author, o.Approver = e.Author, e.Approver
	return e.Policy.DecideReview(a.client.now(), o, e.Approval)
}

func (a *ReviewApp) Call(ctx context.Context, q bot.Request) (out bot.Response, err error) {
	defer func() {
		var he *HTTPError
		if errors.As(err, &he) && he.RateLimited {
			err = bot.ErrRate
		}
	}()
	if !a.scope.Valid() || q.Scope != a.scope {
		return out, bot.ErrDenied
	}
	switch q.Op {
	case "publish", "retry":
		if !a.allowPublish {
			return out, bot.ErrDenied
		}
	case "next", "ack", "target", "scan", "snapshot", "find":
	default:
		return out, bot.ErrDenied
	}
	key := a.scope.Key()
	revoked, err := a.store.ReviewRevoked(ctx, key)
	if err != nil || revoked {
		return out, bot.ErrDenied
	}
	switch q.Op {
	case "ack":
		return out, a.store.AckReviewEvent(ctx, key, q.Delivery)
	case "next":
		out.Event, err = a.store.NextReviewEvent(ctx, key)
		if err != nil || out.Event == nil || out.Event.Command == "" {
			return out, err
		}
	}
	token, err := a.token(ctx, false)
	if err != nil {
		return out, err
	}
	b := botReader{a, token}
	if q.Op == "next" {
		allowed, err := b.commandAllowed(ctx, *out.Event)
		if err != nil {
			return out, err
		}
		if !allowed {
			out.Event.Action = "ignore"
			out.Event.Command = ""
		}
		return out, nil
	}
	if q.Op == "scan" {
		for page := 1; page <= 10; page++ {
			var prs []struct{ Number int }
			if err = b.get(ctx, fmt.Sprintf("/pulls?state=open&per_page=100&page=%d", page), &prs); err != nil {
				return out, err
			}
			for _, pr := range prs {
				out.Numbers = append(out.Numbers, pr.Number)
			}
			if len(prs) < 100 {
				return out, nil
			}
		}
		return out, bot.ErrIncomplete
	}
	if q.Target.Number < 1 {
		return out, bot.ErrDenied
	}
	if q.Op == "find" {
		if !q.Target.Valid(a.scope) || !validPublication(q.Publication) {
			return out, bot.ErrDenied
		}
		out.Proof, err = b.lookup(ctx, q)
		return out, err
	}
	pr, err := b.pull(ctx, q.Target.Number)
	if err != nil {
		return out, err
	}
	out.Target = pr.target()
	if q.Op == "target" {
		// A full exact target requests fresh origin evidence. Number-only
		// metadata lookups retain their existing behavior.
		if q.Target.Valid(a.scope) && out.Target.Same(q.Target) && out.Target.Eligible() {
			out.Decision = a.decide(ctx, pr)
		}
		return out, nil
	}
	if !out.Target.Same(q.Target) || !out.Target.Eligible() {
		return out, bot.ErrStale
	}
	out.Decision = a.decide(ctx, pr)
	switch q.Op {
	case "snapshot":
		out.Snapshot, err = b.snapshot(ctx, pr, q.Previous, out.Decision)
	case "publish", "retry":
		// Keep the separate publication gate above, including on retries.
		if !out.Decision.AllowSnapshot {
			return out, bot.ErrDenied
		}
		out.Proof, err = b.publish(ctx, q)
	default:
		err = bot.ErrDenied
	}
	return out, err
}
