package httpd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

const sshInputTTL = 5 * time.Minute

func supportsSSHInputOS(goos string) bool { return goos == "linux" || goos == "windows" }

var sshInputID = regexp.MustCompile(`^[a-zA-Z0-9_-]+(?:\.[a-zA-Z0-9_-]+)*$`)

type sshInputGrant struct {
	Session    string    `json:"session"`
	Generation string    `json:"generation"`
	GrantID    string    `json:"grantId"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// One transient host-local consent, never a reusable credential. Revocation,
// expiry, disconnect or daemon restart ends the capability. No key data or
// terminal bytes are stored here. A new consent revokes the previous one.
type sshInputGrants struct {
	mu       sync.Mutex
	grant    sshInputGrant
	consumed bool
	cancel   context.CancelFunc
}

func (g *sshInputGrants) revokeLocked() {
	if g.cancel != nil {
		g.cancel()
	}
	g.cancel = nil
	g.grant = sshInputGrant{}
	g.consumed = false
}
func (g *sshInputGrants) revoke() { g.mu.Lock(); defer g.mu.Unlock(); g.revokeLocked() }
func (g *sshInputGrants) issue(session, generation string, now time.Time) sshInputGrant {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.revokeLocked()
	g.grant = sshInputGrant{Session: session, Generation: generation, GrantID: uuid.NewString(), ExpiresAt: now.Add(sshInputTTL)}
	return g.grant
}
func (g *sshInputGrants) available(now time.Time) (sshInputGrant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.grant.ExpiresAt.After(now) {
		g.revokeLocked()
		return sshInputGrant{}, false
	}
	return g.grant, !g.consumed
}
func (g *sshInputGrants) consume(parent context.Context, session, generation, grantID string, now time.Time) (context.Context, context.CancelFunc, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.consumed || g.grant.Session != session || g.grant.Generation != generation || g.grant.GrantID != grantID || grantID == "" || !g.grant.ExpiresAt.After(now) {
		return nil, nil, false
	}
	ctx, cancel := context.WithDeadline(parent, g.grant.ExpiresAt)
	g.cancel = cancel
	g.consumed = true
	return ctx, cancel, true
}
func sshInputCaller(r *http.Request, deps APIDeps) bool {
	return localControlRequest(r) && terminalMuxRequestAllowed(r, nil) && deps.HostID != "" && r.Header.Get("X-AO-Expected-Host-ID") == deps.HostID
}
func validSSHInputID(id string) bool { return len(id) <= 128 && sshInputID.MatchString(id) }

func validSSHInputRef(ref ports.FencedRuntimeRef, id, generation string) bool {
	return string(ref.SessionID) == id && ref.Generation == generation && ref.Handle.ID != ""
}

func mountSSHInput(r chi.Router, mgr *terminal.Manager, deps APIDeps) {
	grants := &sshInputGrants{}
	r.Get("/internal/ssh-input", func(w http.ResponseWriter, r *http.Request) {
		if !sshInputCaller(r, deps) {
			http.Error(w, "remote input refused", http.StatusForbidden)
			return
		}
		grant, ok := grants.available(time.Now())
		if !ok {
			envelope.WriteJSON(w, http.StatusOK, map[string]bool{"available": false})
			return
		}
		envelope.WriteJSON(w, http.StatusOK, grant)
	})
	r.Post("/internal/ssh-input", func(w http.ResponseWriter, r *http.Request) {
		if !sshInputCaller(r, deps) {
			http.Error(w, "remote input refused", http.StatusForbidden)
			return
		}
		var req struct {
			Session    string `json:"session"`
			Generation string `json:"generation"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || !validSSHInputID(req.Session) || !validSSHInputID(req.Generation) {
			http.Error(w, "remote input refused", http.StatusBadRequest)
			return
		}
		ref, err := deps.OpenRemoteInput(r.Context(), domain.SessionID(req.Session), req.Generation)
		if err != nil || !validSSHInputRef(ref, req.Session, req.Generation) {
			http.Error(w, "worker unavailable", http.StatusConflict)
			return
		}
		envelope.WriteJSON(w, http.StatusOK, grants.issue(req.Session, req.Generation, time.Now()))
	})
	r.Delete("/internal/ssh-input", func(w http.ResponseWriter, r *http.Request) {
		if !sshInputCaller(r, deps) {
			http.Error(w, "remote input refused", http.StatusForbidden)
			return
		}
		grants.revoke()
		envelope.WriteJSON(w, http.StatusOK, map[string]bool{"available": false})
	})
	r.Get("/internal/ssh-input/{sessionId}/mux", func(w http.ResponseWriter, r *http.Request) {
		id, gen := chi.URLParam(r, "sessionId"), r.Header.Get("X-AO-Terminal-Generation")
		grantID := r.Header.Get("X-AO-Input-Grant-ID")
		if !sshInputCaller(r, deps) || !validSSHInputID(id) || !validSSHInputID(gen) || !validSSHInputID(grantID) {
			http.Error(w, "remote input refused", http.StatusForbidden)
			return
		}
		ctx, cancel, ok := grants.consume(r.Context(), id, gen, grantID, time.Now())
		if !ok {
			http.Error(w, "remote input grant unavailable", http.StatusForbidden)
			return
		}
		defer cancel()
		ref, err := deps.OpenRemoteInput(ctx, domain.SessionID(id), gen)
		if err != nil || !validSSHInputRef(ref, id, gen) || ctx.Err() != nil {
			http.Error(w, "worker unavailable", http.StatusConflict)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(terminalMuxReadLimit)
		if err := wsjson.Write(ctx, c, map[string]string{"ch": "system", "type": "ready", "generation": gen}); err != nil {
			return
		}
		mgr.ServeRevocableBound(ctx, &terminalMuxConn{c: c}, ref)
	})
}
