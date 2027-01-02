package githubapp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type botRef struct {
	SHA, Ref string
	Repo     botRepo
}

type botPull struct {
	Number             int
	User               botUser
	State, Title, Body string
	HTMLURL            string `json:"html_url"`
	Base, Head         botRef
	Draft              bool
	Changed            int `json:"changed_files"`
	Labels             []struct{ Name string }
}

func (p botPull) target() bot.Target {
	t := bot.Target{Number: p.Number, Head: p.Head.SHA, HeadRef: p.Head.Ref, Base: p.Base.SHA, RepoID: p.Base.Repo.ID, HeadRepoID: p.Head.Repo.ID, BaseRef: p.Base.Ref, DefaultBranch: p.Base.Repo.Default, Open: p.State == "open", Draft: p.Draft}
	for _, l := range p.Labels {
		t.Labels = append(t.Labels, l.Name)
	}
	return t
}

func (b botReader) pull(ctx context.Context, n int) (botPull, error) {
	var p botPull
	if err := b.get(ctx, fmt.Sprintf("/pulls/%d", n), &p); err != nil {
		return p, err
	}
	scope := b.app.scope
	if p.Number != n || p.HTMLURL != scope.URL(n) || p.Base.Repo.FullName != scope.Repository || !p.target().Valid(scope) {
		return p, bot.ErrDenied
	}
	return p, nil
}

type comparison struct {
	MergeBase struct{ SHA string } `json:"merge_base_commit"`
	Files     []bot.File
}

var objectID = regexp.MustCompile("^[0-9a-f]{40}$")
var linked = regexp.MustCompile(`(?i)\b(?:fix(?:es|ed)?|clos(?:es?|ed)|resolv(?:es?|ed))\s+#([1-9][0-9]{0,8})\b`)

func (b botReader) snapshot(ctx context.Context, p botPull, previous string, decision bot.ReviewDecision) (bot.Snapshot, error) {
	var s bot.Snapshot
	var d comparison
	if err := b.get(ctx, "/compare/"+p.Base.SHA+"..."+p.Head.SHA, &d); err != nil {
		return s, err
	}
	s.Files = d.Files
	s.MergeBase = d.MergeBase.SHA
	if len(d.Files) != p.Changed {
		return s, bot.ErrIncomplete
	}
	if _, err := s.Index(); err != nil {
		return s, err
	}
	if !decision.AllowSnapshot || decision.Head != p.Head.SHA {
		// Triage cannot select another comparison or follow links in PR text.
		return s, nil
	}
	if previous != "" && objectID.MatchString(previous) && previous != p.Head.SHA {
		var delta comparison
		if err := b.get(ctx, "/compare/"+previous+"..."+p.Head.SHA, &delta); err == nil && delta.MergeBase.SHA == previous && len(delta.Files) > 0 && len(delta.Files) < 300 {
			s.DeltaFrom = previous
			for _, f := range delta.Files {
				s.Changed = append(s.Changed, f.Filename)
				if f.Previous != "" {
					s.Changed = append(s.Changed, f.Previous)
				}
			}
		}
	}
	if len(p.Title)+len(p.Body) > 32<<10 {
		return s, bot.ErrIncomplete
	}
	s.Title, s.Description = p.Title, p.Body
	var file struct{ Content, Encoding, Type string }
	err := b.get(ctx, "/contents/AGENTS.md?ref="+p.Base.SHA, &file)
	var he *HTTPError
	if err == nil {
		raw, err := base64.StdEncoding.DecodeString(file.Content)
		if err != nil || file.Type != "file" || file.Encoding != "base64" || len(raw) > 64<<10 {
			return s, bot.ErrIncomplete
		}
		s.Rules = string(raw)
	} else if !errors.As(err, &he) || he.StatusCode != 404 {
		return s, err
	}
	seen := map[int]bool{}
	for _, m := range linked.FindAllStringSubmatch(p.Title+"\n"+p.Body, -1) {
		n, _ := strconv.Atoi(m[1])
		if seen[n] {
			continue
		}
		if len(seen) >= 3 {
			return s, bot.ErrIncomplete
		}
		seen[n] = true
		var issue struct {
			Number      int
			Title, Body string
			Pull        *struct{} `json:"pull_request"`
		}
		if err := b.get(ctx, fmt.Sprintf("/issues/%d", n), &issue); err != nil {
			// Closing keywords in PR text can reference a missing issue.
			if errors.As(err, &he) && he.StatusCode == http.StatusNotFound {
				continue
			}
			return s, err
		}
		if issue.Number != n {
			return s, bot.ErrIncomplete
		}
		if issue.Pull != nil { // GitHub shares the number space with pull requests.
			continue
		}
		if len(issue.Body) > 16<<10 {
			return s, bot.ErrIncomplete
		}
		s.Issues = append(s.Issues, fmt.Sprintf("#%d %s\n%s", n, issue.Title, issue.Body))
	}
	return s, nil
}

type botReview struct {
	ID          int64
	NodeID      string `json:"node_id"`
	Commit      string `json:"commit_id"`
	URL         string `json:"html_url"`
	User        botUser
	State, Body string
}

func (r botReview) proof() bot.Proof {
	if r.ID < 1 || r.User.Type != "Bot" {
		return bot.Proof{}
	}
	return bot.Proof{ID: strconv.FormatInt(r.ID, 10), NodeID: r.NodeID, Commit: r.Commit, ActorID: r.User.ID, URL: r.URL, State: r.State}
}

func validPublication(p bot.Publication) bool {
	return deliveryPattern.MatchString(p.RunID) && p.Valid()
}

// A forged marker in another actor's review is not an approval. A manually
// pasted report blocks re-posting but cannot confer any provider verdict.
func (b botReader) lookup(ctx context.Context, q bot.Request) (bot.Proof, error) {
	p := q.Publication
	var found bot.Proof
	for page := 1; ; page++ {
		if page > 100 {
			return found, bot.ErrUnavailable
		}
		var reviews []botReview
		if err := b.get(ctx, fmt.Sprintf("/pulls/%d/reviews?per_page=100&page=%d", q.Target.Number, page), &reviews); err != nil {
			return found, err
		}
		for _, r := range reviews {
			if !strings.Contains(r.Body, p.Marker()) || r.User.ID != b.app.scope.ActorID {
				continue
			}
			proof := r.proof()
			if r.User.Login != b.app.scope.Login+"[bot]" || !proof.Verified(b.app.scope, q.Target) || found.ID != "" {
				return bot.Proof{}, bot.ErrUnavailable
			}
			found = proof
		}
		if len(reviews) < 100 {
			break
		}
	}
	if found.ID != "" {
		return found, nil
	}
	for page := 1; ; page++ {
		if page > 100 {
			return found, bot.ErrUnavailable
		}
		var comments []botComment
		if err := b.get(ctx, fmt.Sprintf("/issues/%d/comments?per_page=100&page=%d", q.Target.Number, page), &comments); err != nil {
			return found, err
		}
		for _, c := range comments {
			if strings.Contains(c.Body, p.Marker()) || strings.TrimSpace(c.Body) == p.Body {
				return bot.Proof{Manual: true}, nil
			}
		}
		if len(comments) < 100 {
			return found, nil
		}
	}
}

func (b botReader) publish(ctx context.Context, q bot.Request) (bot.Proof, error) {
	var none bot.Proof
	p := q.Publication
	if !validPublication(p) {
		return none, bot.ErrDenied
	}
	found, err := b.lookup(ctx, q)
	if err != nil || found.ID != "" || found.Manual {
		return found, err
	}
	a := b.app
	// Do not trust caller-supplied path/line coordinates across the RPC boundary.
	var cmp comparison
	if err := b.get(ctx, "/compare/"+q.Target.Base+"..."+q.Target.Head, &cmp); err != nil {
		return none, err
	}
	lines, err := (bot.Snapshot{Files: cmp.Files, MergeBase: cmp.MergeBase.SHA}).Index()
	if err != nil {
		return none, err
	}
	for _, f := range p.Findings {
		if _, ok := lines[f.Path][f.Line]; !ok {
			return none, bot.ErrEvidence
		}
	}
	token, err := a.token(ctx, true)
	if err != nil {
		return none, err
	}
	pr, err := b.pull(ctx, q.Target.Number)
	if err != nil {
		return none, err
	}
	if len(cmp.Files) != pr.Changed || !pr.target().Same(q.Target) || !pr.target().Eligible() {
		return none, bot.ErrStale
	}
	if !a.decide(ctx, pr).AllowSnapshot {
		return none, bot.ErrDenied
	}
	comments := make([]map[string]any, 0, len(p.Findings))
	for _, f := range p.Findings {
		comments = append(comments, map[string]any{"path": f.Path, "line": f.Line, "side": "RIGHT", "body": f.Body})
	}
	body := map[string]any{"body": p.Body + "\n\n" + p.Marker(), "event": p.Event, "commit_id": q.Target.Head, "comments": comments}
	encoded, err := json.Marshal(body)
	if err != nil {
		return none, err
	}
	key := a.scope.Key()
	revoked, err := a.store.ReviewRevoked(ctx, key)
	if err != nil || revoked {
		return none, bot.ErrDenied
	}
	revision := fmt.Sprintf("%d:%s:%s", q.Target.Number, q.Target.Head, q.Target.Base)
	if err := a.store.ReserveReview(ctx, key, revision, p.RunID, fmt.Sprintf("%x", sha256.Sum256(encoded))); err != nil {
		return none, err
	}
	var created botReview
	err = a.client.userJSON(ctx, token, "POST", fmt.Sprintf("/repos/%s/pulls/%d/reviews", a.scope.Repository, q.Target.Number), body, &created)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.StatusCode >= 400 && he.StatusCode < 500 && !he.RateLimited && he.StatusCode != http.StatusRequestTimeout {
			return none, bot.ErrRejected
		}
		return none, err
	}
	proof := created.proof()
	if created.User.Login != a.scope.Login+"[bot]" || !proof.Verified(a.scope, q.Target) || !strings.Contains(created.Body, p.Marker()) {
		return none, bot.ErrUnavailable
	}
	return proof, nil
}
