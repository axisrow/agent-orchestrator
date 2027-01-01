package persistenthost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ProtocolCodexPool is the internal shared Codex provider control protocol.
const ProtocolCodexPool Protocol = "codex-pool"

type poolRequest struct {
	ID string `json:"id"`
}

func connectPool(ctx context.Context, cfg Config) (*Transport, error) {
	if cfg.PoolContext == "" {
		return nil, ErrIncompatible
	}
	dir := filepath.Join(cfg.DataDir, "codex-servers")
	req := &poolRequest{ID: cfg.SessionID}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	_ = enc.Encode(cfg.Argv)
	_ = enc.Encode(cfg.Env)
	_ = enc.Encode(cfg.PoolContext)
	files := []string{os.Args[0], cfg.Argv[0]}
	for _, file := range files {
		if stat, err := os.Stat(file); err == nil {
			_ = enc.Encode(stat.ModTime())
		}
	}
	key := fmt.Sprintf("%x", hash.Sum(nil))
	pool := Config{
		SessionID: key, DataDir: dir, Workdir: dir, Argv: cfg.Argv, Env: cfg.Env,
		Protocol: ProtocolCodexPool, OwnershipFingerprint: key, newSession: req,
	}
	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	for {
		tr, err := ConnectOrStart(ctx, pool)
		if !errors.Is(err, ErrNotRunning) && !errors.Is(err, ErrOwnershipInconclusive) {
			return tr, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type providerPool struct {
	writeMu   sync.Mutex
	owner     *host
	dir       string
	desc      Descriptor
	mu        sync.Mutex
	sessions  map[string]*pooledSession
	threads   map[string]*pooledSession
	claims    map[string]codexThreadClaim
	active    map[string]string
	approvals map[string]codexApproval
	retired   map[string]codexRetirement
	unsubs    map[int64]string
	forks     map[string]*pooledSession
	calls     map[int64]codexCall
	next      int64
	cleanup   sync.WaitGroup
	closing   bool
}

type pooledSession struct {
	pool    *providerPool
	host    *host
	desc    Descriptor
	release func()
	ready   chan struct{}
	queue   [][]byte
	queued  int
	drained chan struct{}
}

func newProviderPool(owner *host, dir string, d Descriptor) *providerPool {
	p := &providerPool{
		owner: owner, dir: dir, desc: d,
		sessions: make(map[string]*pooledSession), threads: make(map[string]*pooledSession), claims: make(map[string]codexThreadClaim),
		calls: make(map[int64]codexCall), active: make(map[string]string), approvals: make(map[string]codexApproval), retired: make(map[string]codexRetirement), unsubs: make(map[int64]string), forks: make(map[string]*pooledSession),
	}
	time.AfterFunc(startupTimeout, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.sessions) == 0 {
			p.stop()
		}
	})
	return p
}

func (p *providerPool) session(req hello) (*host, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return nil, ErrNotRunning
	}
	if req.NewSession == nil {
		if s := p.sessions[req.Token]; s != nil {
			select {
			case <-s.host.shutdown:
				if req.Action != "shutdown" {
					return nil, ErrNotRunning
				}
			default:
			}
			return s.host, nil
		}
		return nil, ErrUnauthorized
	}
	if req.Action != "attach" || subtle.ConstantTimeCompare([]byte(req.Token), []byte(p.desc.Token)) != 1 {
		return nil, ErrUnauthorized
	}
	id := req.NewSession.ID
	if id == "." || id == ".." {
		return nil, ErrUnauthorized
	}
	unlock, err := acquireHostLock(p.dir, id)
	if err != nil {
		return nil, err
	}
	token, err := randomToken()
	if err != nil {
		unlock()
		return nil, err
	}
	d := Descriptor{Version: ProtocolVersion, SessionID: id, Token: token, Address: p.desc.Address, PID: p.desc.PID, SharedCodex: true, StartedAt: time.Now().UTC()}
	if err = writeDescriptor(p.dir, d); err != nil {
		unlock()
		return nil, err
	}
	path, _ := descriptorPath(p.dir, id)
	ctx, cancel := context.WithCancel(p.owner.ctx)
	h := &host{ctx: ctx, token: token, pendingRequests: make(map[string]*pendingRequest), shutdown: make(chan struct{})}
	s := &pooledSession{
		pool: p, host: h, desc: d, ready: make(chan struct{}, 1), drained: make(chan struct{}, 1),
		release: func() {
			if current, err := readDescriptor(p.dir, id); err == nil && current.Token == token {
				_ = os.Remove(path)
			}
			unlock()
		},
	}
	h.stdin = s
	h.cond = sync.NewCond(&h.mu)
	go h.watchDetached(ctx, p.dir, id, detachedCheckInterval)
	p.sessions[token] = s
	go s.run()
	go func() {
		<-h.shutdown
		cancel()
		p.remove(s)
	}()
	return h, nil
}

func (s *pooledSession) run() {
	h := s.host
	for {
		select {
		case <-s.ready:
			for {
				s.pool.mu.Lock()
				if len(s.queue) == 0 {
					s.pool.mu.Unlock()
					break
				}
				frame := s.queue[0]
				s.queue[0] = nil
				s.queue = s.queue[1:]
				s.queued -= len(frame)
				s.pool.mu.Unlock()
				if err := h.receive(frame); err != nil {
					_ = s.Close()
					return
				}
			}
		case <-h.shutdown:
			return
		}
	}
}

func (s *pooledSession) Close() error {
	s.host.shutdownOnce.Do(func() { close(s.host.shutdown) })
	return nil
}

// Keep a slow controller off the shared reader and bound its backlog by bytes.
func (s *pooledSession) send(frame []byte) {
	select {
	case <-s.host.shutdown:
		return
	default:
	}
	if s.queued+len(frame) > maxDetachedBytes {
		_ = s.Close()
		return
	}
	s.queue = append(s.queue, frame)
	s.queued += len(frame)
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func (p *providerPool) close() {
	p.mu.Lock()
	p.stop()
	sessions := p.sessions
	p.sessions = nil
	p.mu.Unlock()
	for _, s := range sessions {
		_ = s.Close()
	}
	for _, s := range sessions {
		s.finish()
	}
	p.cleanup.Wait()
}

func (s *pooledSession) finish() {
	h := s.host
	h.mu.Lock()
	h.cond.Broadcast()
	h.mu.Unlock()
	s.release()
}

func (p *providerPool) stop() {
	p.closing = true
	p.owner.shutdownOnce.Do(func() { close(p.owner.shutdown) })
}

func (p *providerPool) remove(s *pooledSession) {
	p.mu.Lock()
	if p.sessions[s.host.token] != s {
		p.mu.Unlock()
		return
	}
	// A full provider stop is safe only when every remaining logical session
	// has requested shutdown; closing one never kills a healthy sibling.
	anyLive := false
	for _, other := range p.sessions {
		if p.liveSession(other) {
			anyLive = true
			break
		}
	}
	if !anyLive {
		p.stop()
		p.mu.Unlock()
		return
	}
	frames := p.releaseThreads(s)
	p.maybeDrainedLocked(s)
	p.mu.Unlock()
	if len(frames) > 0 {
		go func() { _ = p.write(frames) }()
	}
	ctx, cancel := context.WithTimeout(p.owner.ctx, 3*time.Second)
	defer cancel()
	select {
	case <-s.drained:
	case <-p.owner.shutdown:
		return
	case <-ctx.Done():
		// Retain the exact old descriptor and launch lock. The provider may still
		// be executing this thread, and the caller must not report a stopped worker.
		p.mu.Lock()
		if p.sessions[s.host.token] != s {
			p.mu.Unlock()
			return
		}
		if !p.sessionDrainedLocked(s) {
			s.desc.StopUnconfirmed = true
			_ = writeDescriptor(p.dir, s.desc)
		}
		p.mu.Unlock()
		select {
		case <-s.drained:
		case <-p.owner.shutdown:
			return
		case <-p.owner.ctx.Done():
			return
		}
	}
	p.mu.Lock()
	if p.sessions[s.host.token] != s || !p.sessionDrainedLocked(s) {
		p.mu.Unlock()
		return
	}
	for id, owner := range p.forks {
		if owner == s {
			delete(p.forks, id)
		}
	}
	delete(p.sessions, s.host.token)
	p.cleanup.Add(1)
	if len(p.sessions) == 0 {
		p.stop()
	}
	p.mu.Unlock()
	s.finish()
	p.cleanup.Done()
}

func (s *pooledSession) Write(data []byte) (int, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return len(data), nil
	}
	return s.writeCodex(data)
}

// Serialize complete provider frames, including asynchronous per-session drain.
// No catalog/session mutex is held while a provider pipe may block.
func (p *providerPool) write(data []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err := p.owner.stdin.Write(data)
	return err
}

func (p *providerPool) dispatch(data []byte) { p.dispatchCodex(data) }
