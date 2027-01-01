package persistenthost

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
)

type codexCall struct {
	session     *pooledSession
	id          json.RawMessage
	method      string
	thread      string
	resumeClaim int64
}

// A resume provisionally reserves a thread before its provider response.
// The claim generation survives overlapping resume IDs, but not a proven close.
type codexThreadClaim struct {
	generation int64
	confirmed  bool
}

// A logical thread cannot be assigned to a new controller until the provider
// acknowledges the old unsubscribe and confirms it closed (or was not loaded).
// A timeout retains the tombstone while this pool lives.
type codexRetirement struct {
	owner                *pooledSession
	acknowledged, closed bool
}

func (p *providerPool) isRetired(id string) bool { _, ok := p.retired[id]; return ok }
func (p *providerPool) settleRetirement(id string, acknowledge, closed bool) {
	if old, ok := p.retired[id]; ok {
		old.acknowledged = old.acknowledged || acknowledge
		old.closed = old.closed || closed
		if old.acknowledged && old.closed {
			delete(p.retired, id)
			p.maybeDrainedLocked(old.owner)
		} else {
			p.retired[id] = old
		}
	}
}

type codexApproval struct {
	session *pooledSession
	thread  string
}

func (p *providerPool) releaseThreads(s *pooledSession) []byte {
	for id, call := range p.calls {
		if call.session == s && call.method != "thread/start" && call.method != "thread/fork" && call.method != "thread/resume" {
			delete(p.calls, id)
		}
	}
	var frames bytes.Buffer
	for id, approval := range p.approvals {
		if approval.session == s {
			delete(p.approvals, id)
			_ = json.NewEncoder(&frames).Encode(map[string]any{"id": json.RawMessage(id), "error": map[string]any{"code": -32603, "message": "Owning session closed"}})
		}
	}
	for thread, owner := range p.threads {
		if owner == s {
			p.releaseThreadWhenSettledLocked(&frames, thread, s)
		}
	}
	return frames.Bytes()
}

// Do not unsubscribe a thread before an already-issued resume settles. An
// earlier notLoaded is not proof that a pending resume cannot load it again.
// This also ensures there is only one matching unsubscribe/close proof.
func (p *providerPool) releaseThreadWhenSettledLocked(w io.Writer, thread string, owner *pooledSession) {
	if p.threads[thread] != owner || p.hasPendingResumeLocked(thread, owner, p.claims[thread].generation) {
		return
	}
	if retirement, ok := p.retired[thread]; ok && retirement.acknowledged {
		return
	}
	for _, pending := range p.unsubs {
		if pending == thread {
			return
		}
	}
	if turn := p.active[thread]; turn != "" {
		p.next++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": p.next, "method": "turn/interrupt", "params": map[string]string{"threadId": thread, "turnId": turn}})
		delete(p.active, thread)
	}
	p.unsubscribe(w, thread, owner)
}

func (p *providerPool) unsubscribe(w io.Writer, id string, owner *pooledSession) {
	p.next++
	p.retired[id] = codexRetirement{owner: owner}
	p.unsubs[p.next] = id
	_ = json.NewEncoder(w).Encode(map[string]any{"id": p.next, "method": "thread/unsubscribe", "params": map[string]string{"threadId": id}})
}

type codexFrame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

func (s *pooledSession) writeCodex(data []byte) (int, error) {
	var f codexFrame
	if err := json.Unmarshal(data, &f); err != nil {
		return 0, err
	}
	if f.Method == "" {
		s.host.mu.Lock()
		_, ok := s.host.pendingRequests[string(f.ID)]
		s.host.mu.Unlock()
		if !ok {
			return 0, errors.New("unknown Codex request")
		}
	}
	p := s.pool
	// The write lock preserves frame order but the state lock is never held while
	// waiting for the provider's stdin pipe.
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.mu.Lock()
	if p.closing || p.sessions[s.host.token] != s {
		p.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	select {
	case <-s.host.shutdown:
		p.mu.Unlock()
		return 0, io.ErrClosedPipe
	default:
	}
	reject := func(message string) (int, error) {
		if len(f.ID) > 0 {
			msg, _ := json.Marshal(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": message}})
			s.send(append(msg, '\n'))
			p.mu.Unlock()
			return len(data), nil
		}
		p.mu.Unlock()
		return 0, errors.New(message)
	}
	var callID, resumeClaim int64
	if f.Method == "" {
		approval, ok := p.approvals[string(f.ID)]
		if !ok || approval.session != s || p.threads[approval.thread] != s {
			p.mu.Unlock()
			return 0, errors.New("codex approval belongs to another or retired thread")
		}
		delete(p.approvals, string(f.ID))
	} else if len(f.ID) == 0 {
		// initialize acknowledgement is the only client notification used by
		// this driver. Reject other uncorrelated mutations in shared mode.
		if f.Method != "initialized" {
			return reject("operation requires an independent Codex host")
		}
	} else {
		// Only methods the current fork's Chat driver uses, with explicit
		// thread correlation for all thread-specific operations. In particular
		// device-wide auth/config mutations cannot affect another attachment.
		requiresThread := false
		switch f.Method {
		case "initialize", "thread/start", "model/list", "account/read", "account/rateLimits/read", "config/read", "skills/list":
		case "thread/resume", "thread/read", "thread/fork", "thread/rollback", "thread/revert", "thread/name/set", "thread/delete", "thread/compact/start", "thread/backgroundTerminals/list", "turn/start", "turn/steer", "turn/interrupt", "mcpServerStatus/list":
			requiresThread = true
		default:
			return reject("operation requires an independent Codex host")
		}
		var params struct {
			ThreadID string `json:"threadId"`
		}
		if len(f.Params) > 0 {
			if err := json.Unmarshal(f.Params, &params); err != nil {
				p.mu.Unlock()
				return 0, err
			}
		}
		id := params.ThreadID
		if requiresThread && id == "" {
			return reject("thread identity is required")
		}
		if id != "" {
			owner := p.threads[id]
			if (owner != nil && owner != s) || p.isRetired(id) {
				return reject("thread " + id + " already has an active writer")
			}
			switch f.Method {
			case "thread/resume":
				if owner == nil {
					p.threads[id] = s
					p.claims[id] = codexThreadClaim{generation: p.next + 1}
				}
				resumeClaim = p.claims[id].generation
			case "thread/read": // Native ancestor history is read-only within the same account.
			case "thread/delete":
				if (owner != s || !p.claims[id].confirmed) && p.forks[id] != s {
					return reject("thread is not owned by this controller")
				}
			default:
				if owner != s || !p.claims[id].confirmed {
					return reject("thread is not owned or confirmed by this controller")
				}
			}
		}
		p.next++
		callID = p.next
		p.calls[callID] = codexCall{session: s, id: f.ID, method: f.Method, thread: id, resumeClaim: resumeClaim}
		f.ID = json.RawMessage(strconv.FormatInt(callID, 10))
	}
	p.mu.Unlock()
	if err := json.NewEncoder(p.owner.stdin).Encode(f); err != nil {
		if callID != 0 {
			p.mu.Lock()
			call := p.calls[callID]
			delete(p.calls, callID)
			if call.method == "thread/resume" && p.matchesResumeClaim(call) && !p.claims[call.thread].confirmed {
				// A failed pipe write is not proof the provider never received
				// the request. Retain the old owner for shutdown confirmation.
				p.retired[call.thread] = codexRetirement{owner: s}
			}
			p.mu.Unlock()
		}
		return 0, err
	}
	return len(data), nil
}

// The exact resume generation, rather than a local request ID alone, owns
// the provisional claim. A failed retry cannot erase a previously loaded thread.
func (p *providerPool) matchesResumeClaim(call codexCall) bool {
	claim := p.claims[call.thread]
	return call.resumeClaim != 0 && claim.generation == call.resumeClaim && p.threads[call.thread] == call.session
}
func (p *providerPool) confirmThreadLocked(id string, owner *pooledSession) {
	claim := p.claims[id]
	if claim.generation == 0 {
		p.next++
		claim.generation = p.next
	}
	claim.confirmed = true
	p.threads[id] = owner
	p.claims[id] = claim
}
func (p *providerPool) hasPendingResumeLocked(id string, owner *pooledSession, generation int64) bool {
	for _, pending := range p.calls {
		if pending.method == "thread/resume" && pending.session == owner && pending.thread == id && pending.resumeClaim == generation {
			return true
		}
	}
	return false
}
func (p *providerPool) settleResumeLocked(call codexCall, success bool) bool {
	if !p.matchesResumeClaim(call) {
		return false
	}
	if success {
		p.confirmThreadLocked(call.thread, call.session)
		return true
	}
	if p.claims[call.thread].confirmed || p.isRetired(call.thread) {
		return true
	}
	if p.hasPendingResumeLocked(call.thread, call.session, call.resumeClaim) {
		return true
	}
	// No successful response, actual thread event, uncertain write, or other
	// in-flight attempt remains for this generation: an explicit rejection may
	// release this provisional reservation.
	delete(p.threads, call.thread)
	delete(p.claims, call.thread)
	return true
}

// Only authoritative closure/unload plus the matching unsubscribe ACK can
// discharge a shutdown. Late start/fork replies may create another thread.
func (p *providerPool) sessionDrainedLocked(s *pooledSession) bool {
	for _, o := range p.threads {
		if o == s {
			return false
		}
	}
	for _, r := range p.retired {
		if r.owner == s {
			return false
		}
	}
	for _, call := range p.calls {
		if call.session == s {
			return false
		}
	}
	return true
}
func (p *providerPool) maybeDrainedLocked(s *pooledSession) {
	if s == nil || p.liveSession(s) || !p.sessionDrainedLocked(s) {
		return
	}
	select {
	case s.drained <- struct{}{}:
	default:
	}
}

func (p *providerPool) closeThreadLocked(id string) {
	owner := p.threads[id]
	delete(p.active, id)
	for key, approval := range p.approvals {
		if approval.thread == id {
			delete(p.approvals, key)
		}
	}
	if claim := p.claims[id]; owner != nil && p.hasPendingResumeLocked(id, owner, claim.generation) {
		// The earlier load has closed but an already-issued resume may load the
		// same thread again. Keep its provisional reservation until the reply.
		claim.confirmed = false
		p.claims[id] = claim
		return
	}
	delete(p.threads, id)
	delete(p.claims, id)
	p.maybeDrainedLocked(owner)
}

func (p *providerPool) liveSession(s *pooledSession) bool {
	if p.sessions[s.host.token] != s {
		return false
	}
	select {
	case <-s.host.shutdown:
		return false
	default:
		return true
	}
}

func (p *providerPool) dispatchCodex(data []byte) {
	var f codexFrame
	if json.Unmarshal(data, &f) != nil {
		return
	}
	var outbound bytes.Buffer
	p.mu.Lock()
	defer func() {
		p.mu.Unlock()
		if outbound.Len() > 0 {
			_ = p.write(outbound.Bytes())
		}
	}()
	if f.Method == "" {
		id, err := strconv.ParseInt(string(f.ID), 10, 64)
		if err != nil {
			return
		}
		if thread, internal := p.unsubs[id]; internal {
			delete(p.unsubs, id)
			var result struct {
				Status string `json:"status"`
			}
			if len(f.Error) == 0 && json.Unmarshal(f.Result, &result) == nil {
				switch result.Status {
				case "unsubscribed", "notSubscribed":
					// Codex 0.160.1 returns NotSubscribed for a loaded thread
					// without a subscriber; it is not proof of unload or stop.
					p.settleRetirement(thread, true, false)
				case "notLoaded":
					p.settleRetirement(thread, true, true)
					p.closeThreadLocked(thread)
				}
			}
			return
		}
		call, ok := p.calls[id]
		if !ok {
			return
		}
		delete(p.calls, id)
		if call.method == "thread/resume" {
			success := len(f.Error) == 0
			if !p.settleResumeLocked(call, success) && success {
				f.Result = nil
				f.Error = json.RawMessage(`{"code":-32600,"message":"thread resume no longer owns this claim"}`)
			}
			if !p.liveSession(call.session) {
				p.releaseThreadWhenSettledLocked(&outbound, call.thread, call.session)
			}

		}
		if call.method == "thread/start" || call.method == "thread/fork" {
			var result struct {
				Thread struct {
					ID string `json:"id"`
				} `json:"thread"`
			}
			if json.Unmarshal(f.Result, &result) == nil && result.Thread.ID != "" {
				thread := result.Thread.ID
				if owner := p.threads[thread]; owner != nil && owner != call.session || p.isRetired(thread) {
					f.Result = nil
					f.Error = json.RawMessage(`{"code":-32600,"message":"thread identity is already owned or retired"}`)
				} else if call.method == "thread/fork" || !p.liveSession(call.session) {
					if call.method == "thread/fork" && p.liveSession(call.session) {
						p.forks[thread] = call.session
					}
					p.unsubscribe(&outbound, thread, call.session)
				} else {
					p.confirmThreadLocked(thread, call.session)
				}
			}
		}
		p.maybeDrainedLocked(call.session)
		f.ID = call.id
		msg, _ := json.Marshal(f)
		call.session.send(append(msg, '\n'))
		return
	}
	var params struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			ID string `json:"id"`
		} `json:"turn"`
		Thread struct {
			ID     string `json:"id"`
			Parent string `json:"parentThreadId"`
		} `json:"thread"`
	}
	if json.Unmarshal(f.Params, &params) != nil {
		return
	}
	id := params.ThreadID
	if f.Method == "thread/started" {
		id = params.Thread.ID
		if owner := p.threads[params.Thread.Parent]; owner != nil && id != "" && p.threads[id] == nil && !p.isRetired(id) {
			if p.liveSession(owner) {
				p.confirmThreadLocked(params.Thread.Parent, owner)
				p.confirmThreadLocked(id, owner)
			} else {
				p.unsubscribe(&outbound, id, owner)
			}
		}
	}
	if f.Method == "thread/closed" {
		p.settleRetirement(id, false, true)
	}
	if owner := p.threads[id]; owner != nil {
		if f.Method != "thread/closed" {
			// A real thread-scoped provider event is evidence it loaded, even
			// when the response to resume has not reached the controller yet.
			p.confirmThreadLocked(id, owner)
		}
		if len(f.ID) > 0 {
			key := string(f.ID)
			if old, exists := p.approvals[key]; exists && (old.session != owner || old.thread != id) {
				_ = json.NewEncoder(&outbound).Encode(map[string]any{"id": f.ID, "error": map[string]any{"code": -32603, "message": "Conflicting Codex request owner"}})
				return
			}
			p.approvals[key] = codexApproval{session: owner, thread: id}
		}
		switch f.Method {
		case "turn/started":
			p.active[id] = params.Turn.ID
		case "turn/completed", "thread/closed":
			delete(p.active, id)
		}
		owner.send(data)
		if f.Method == "thread/closed" {
			p.closeThreadLocked(id)
		}
	} else if len(f.ID) > 0 {
		_ = json.NewEncoder(&outbound).Encode(map[string]any{"id": f.ID, "error": map[string]any{"code": -32603, "message": "No session owns this request"}})
	} else if id == "" && (f.Method == "account/updated" || f.Method == "account/rateLimits/updated") {
		for _, s := range p.sessions {
			s.send(data)
		}
	}
}
