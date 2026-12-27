package reviewbot

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// Origin is a trusted execution receipt supplied by the operator. The broker,
// model, PR text, HTTP caller and a later reassignment cannot choose a worker.
type Origin struct {
	Number                   int
	Head, Base, Branch       string
	SessionID                domain.SessionID
	Conversation, Generation string
}

// Ownership reads the session and PR facts required to validate an origin receipt.
type Ownership interface {
	PROwner(context.Context, string) (domain.SessionID, bool, error)
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error)
}

// Messenger sends a correlated message to an existing session.
type Messenger interface {
	SendSemantic(context.Context, domain.SessionID, string, string) error
}

// LocalExecutor checks local ownership against an operator-supplied receipt.
type LocalExecutor struct {
	Scope   bot.Scope
	Origins []Origin
	Store   Ownership
	Sender  Messenger
}

// Resolve requires one matching original worker, launch, conversation and revision.
func (x LocalExecutor) Resolve(ctx context.Context, t bot.Target) (string, error) {
	if !t.Valid(x.Scope) || !t.Eligible() || t.HeadRepoID != t.RepoID || x.Store == nil || x.Sender == nil {
		return "", ErrOwner
	}
	var receipt Origin
	for _, o := range x.Origins {
		if o.Number != t.Number || o.Head != t.Head || o.Base != t.Base || o.Branch != t.HeadRef {
			continue
		}
		if receipt.SessionID != "" || o.SessionID == "" || o.Conversation == "" || o.Generation == "" {
			return "", ErrOwner
		}
		receipt = o
	}
	if receipt.SessionID == "" {
		return "", ErrOwner
	}
	url := x.Scope.URL(t.Number)
	id, ok, err := x.Store.PROwner(ctx, url)
	if err != nil || !ok || id != receipt.SessionID {
		return "", ErrOwner
	}
	session, ok, err := x.Store.GetSession(ctx, id)
	if err != nil || !ok || id != session.ID || session.Kind != domain.KindWorker || session.ReviewOnly || session.IsTerminated || session.HibernatedAt != nil || !session.AutoInjectReview || session.Activity.State != domain.ActivityIdle || session.Metadata.Branch != t.HeadRef {
		return "", ErrOwner
	}
	meta := session.Metadata
	if domain.NormalizeSessionMode(session.Mode) == domain.SessionModeChat {
		if meta.ProviderConversationID != receipt.Conversation || meta.ControllerGeneration != receipt.Generation {
			return "", ErrOwner
		}
	} else if meta.AgentSessionID != receipt.Conversation || meta.RuntimeLaunchID != receipt.Generation || meta.AgentSessionIDLaunchID != receipt.Generation {
		return "", ErrOwner
	}
	prs, err := x.Store.ListPRsBySession(ctx, id)
	if err != nil {
		return "", ErrOwner
	}
	for _, pr := range prs {
		if pr.URL == url && pr.Number == t.Number && pr.SessionID == id && pr.HeadSHA == t.Head && pr.BaseSHA == t.Base && pr.SourceBranch == t.HeadRef && !pr.Draft && !pr.Merged && !pr.Closed {
			return string(id), nil
		}
	}
	return "", ErrOwner
}

// Deliver revalidates the recipient immediately before sending the findings.
func (x LocalExecutor) Deliver(ctx context.Context, t bot.Target, id, key, body string) error {
	current, err := x.Resolve(ctx, t)
	if err != nil || current != id || key == "" || body == "" {
		return ErrOwner
	}
	return x.Sender.SendSemantic(ctx, domain.SessionID(id), body, key)
}
