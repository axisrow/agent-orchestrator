package chat

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A short per-session gate serializes durable agentless intake, Stop, wake
// completion and controller publication. Never hold it over provider startup,
// shutdown, or a drain. The controller lifecycle gate is acquired first.
func (s *Service) wakeQueueGate(id domain.SessionID) *sync.Mutex {
	gate, _ := s.wakeQueueGates.LoadOrStore(id, &sync.Mutex{})
	mutex, ok := gate.(*sync.Mutex)
	if !ok {
		panic("chat wake queue gate has unexpected type")
	}
	return mutex
}

type wakeRunKey struct{}

type wakingQueueStore interface {
	AppendWakingUserMessage(context.Context, string, domain.SessionID, domain.SessionControllerOwner, string, bool, domain.ConversationMessage, string, time.Time) (bool, error)
	SettleWakingQueue(context.Context, string, domain.SessionID, domain.SessionControllerOwner, string, domain.TurnState, string, time.Time) error
	ClaimWakingChatControllerGeneration(context.Context, string, domain.SessionID, domain.SessionControllerOwner, string, string) error
	CancelWakingQueuedTurn(context.Context, string, domain.SessionID, domain.SessionControllerOwner, string, string, time.Time) error
}

func (s *Service) activeWake(id domain.SessionID) *wakeRun {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wakeRuns[id]
}

func (s *Service) agentCanDrainWake(id domain.SessionID) bool {
	controller, err := s.Controller(id)
	if err != nil {
		return false
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return controller.state != ports.ChatControllerStopped && controller.handoff != controllerHandoffHibernate
}

func (s *Service) makeWakeLocked(ctx context.Context, record domain.SessionRecord) (*wakeRun, error) {
	if record.IsTerminated || record.HibernatedAt == nil || record.ProvisionState.WithDefault() != domain.SessionProvisionReady {
		return nil, ErrNoController
	}
	conversation, err := s.store.ConversationForSession(ctx, record.ID)
	if err != nil {
		return nil, err
	}
	if conversation.SessionID != record.ID {
		return nil, domain.ErrConversationRebound
	}
	return &wakeRun{
		done: make(chan struct{}), started: time.Now(), session: record.ID,
		owner: record.ControllerOwner(), conversationID: conversation.ID, branchID: conversation.ActiveBranchID,
	}, nil
}

func (s *Service) registerWakeLocked(id domain.SessionID, run *wakeRun) {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	s.wakeRuns[id] = run
	s.waking[id]++
}

func (s *Service) beginWakeLocked(ctx context.Context, id domain.SessionID) (*wakeRun, bool, error) {
	if run := s.activeWake(id); run != nil {
		return run, false, nil
	}
	record, err := s.requireChatSession(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if record.HibernatedAt == nil && s.HasLiveChatController(id) {
		return nil, false, nil
	}
	run, err := s.makeWakeLocked(ctx, record)
	if err != nil {
		return nil, false, err
	}
	s.registerWakeLocked(id, run)
	return run, true, nil
}

// tryQueueWake returns handled only for an actual sleeping session or an exact
// in-flight native wake, never for a generic Ready row or update-stop flag.
func (s *Service) tryQueueWake(ctx context.Context, id domain.SessionID, msg ports.ChatUserMessage) (domain.ConversationTurn, bool, error) {
	queue := s.wakeQueueGate(id)
	queue.Lock()
	defer queue.Unlock()
	run := s.activeWake(id)
	record, err := s.requireChatSession(ctx, id)
	if err != nil {
		return domain.ConversationTurn{}, true, err
	}
	if s.agentCanDrainWake(id) {
		return domain.ConversationTurn{}, false, nil
	}
	if run == nil && record.HibernatedAt == nil {
		return domain.ConversationTurn{}, false, nil
	}
	if msg.RequireIdle {
		return domain.ConversationTurn{}, true, ErrTurnRunning
	}
	fresh := run == nil
	if fresh {
		run, err = s.makeWakeLocked(ctx, record)
		if err != nil {
			return domain.ConversationTurn{}, true, err
		}
	}
	if run.stopped.Load() || run.registered != nil || record.ProvisionState.WithDefault() != domain.SessionProvisionReady || record.ControllerOwner() != run.owner {
		return domain.ConversationTurn{}, true, domain.ErrSessionNotProvisioning
	}
	turn, err := s.appendQueuedMessage(ctx, record, msg, false, run, true)
	if err != nil {
		return turn, true, err
	}
	if turn.ID == "" {
		return turn, true, nil // already accepted; do not start a second wake
	}
	run.drain = true
	if fresh {
		s.registerWakeLocked(id, run)
		s.launchWakeLocked(ctx, id, run)
	}
	return turn, true, nil
}

// launchWakeLocked starts the single bounded operation after map publication.
// No provider work happens in the request that commits a queued message.
func (s *Service) launchWakeLocked(ctx context.Context, id domain.SessionID, run *wakeRun) {
	run.callers = wakeCallers()
	go s.runWake(context.WithoutCancel(ctx), id, run)
}

func (s *Service) runWake(ctx context.Context, id domain.SessionID, run *wakeRun) {
	s.log.Info("chat wake started", "session", id, "callers", run.callers)
	err := s.performWake(ctx, id, run)
	queue := s.wakeQueueGate(id)
	queue.Lock()
	controller := run.registered
	current, currentErr := s.Controller(id)
	live := controller != nil && currentErr == nil && current == controller && s.agentCanDrainWake(id)
	if err == nil && !live {
		err = ErrNoController
	}
	drain := run.drain && !run.stopped.Load()
	settlement := &wakeRun{session: run.session, owner: run.owner, conversationID: run.conversationID, branchID: run.branchID}
	failed := drain && err != nil && !live
	if err != nil && !live {
		// Freeze admission even for a failed view-only wake with no earlier messages.
		// A late send must not append between this conclusion and map deletion.
		// Freeze admission first. This is the exact original/claimed owner,
		// not a later conversation that merely happens to use this session ID.
		run.stopped.Store(true)
	}
	queue.Unlock()
	if failed {
		if s.stoppedForUpdate(id) {
			s.log.Warn("chat wake failed during update; queued messages kept", "session", id, "err", err)
		} else if !s.versionSwitchFailed(ctx, id, err) {
			if settleErr := s.settleWakeQueue(ctx, settlement, domain.TurnStateFailed, fmt.Sprintf("could not wake the agent: %v", err)); settleErr != nil {
				s.log.Warn("failed to settle exact waking queue; kept for reconciliation", "session", id, "err", settleErr)
			}
		}
	}
	// A committed controller owns its queue even if a subsequent callback read
	// failed. Drain only the exact registry handle; never follow a replacement.
	if drain && live {
		if version, switched := s.takeVersionSwitch(id); switched {
			s.observeVersionSwitch(id, version, "succeeded")
		}
		controller.sendMu.Lock()
		current, currentErr := s.Controller(id)
		if currentErr == nil && current == controller && !run.stopped.Load() {
			if drainErr := controller.drainLocked(ctx, true); drainErr != nil {
				s.log.Warn("chat wake could not deliver queued messages", "session", id, "err", drainErr)
				if settleErr := s.settleWakeQueue(ctx, settlement, domain.TurnStateFailed, fmt.Sprintf("could not deliver the message: %v", drainErr)); settleErr != nil {
					s.log.Warn("failed to settle exact wake drain; retained for reconciliation", "session", id, "err", settleErr)
				}
			}
		}
		controller.sendMu.Unlock()
	}
	queue.Lock()
	s.wakeMu.Lock()
	run.err = err
	if s.wakeRuns[id] == run {
		delete(s.wakeRuns, id)
		s.waking[id]--
		if s.waking[id] == 0 {
			delete(s.waking, id)
		}
		delete(s.backgroundWakes, id)
	}
	close(run.done)
	s.wakeMu.Unlock()
	queue.Unlock()
	if err != nil {
		s.log.Warn("chat wake failed", "session", id, "took", time.Since(run.started).Round(time.Millisecond), "err", err)
	} else {
		s.log.Info("chat wake finished", "session", id, "took", time.Since(run.started).Round(time.Millisecond))
	}
}

func (s *Service) settleWakeQueue(ctx context.Context, run *wakeRun, state domain.TurnState, message string) error {
	writer, ok := s.store.(wakingQueueStore)
	if !ok {
		return errors.New("exact waking queue store is unavailable")
	}
	return writer.SettleWakingQueue(ctx, run.conversationID, run.session, run.owner, run.branchID, state, message, s.now())
}

// A Start invoked by the wake carries its unique process-local token, not a
// boolean inferred from Ready. A concurrent ordinary Start may only bind if it
// proves the identical previous owner and native conversation, without handoff.
func (s *Service) wakeForStart(ctx context.Context, cfg StartConfig, owner domain.ConversationOwner) (*wakeRun, error) {
	if owner.Kind != domain.ConversationOwnerSession {
		return nil, nil
	}
	queue := s.wakeQueueGate(cfg.SessionID)
	queue.Lock()
	defer queue.Unlock()
	run := s.activeWake(cfg.SessionID)
	token, _ := ctx.Value(wakeRunKey{}).(*wakeRun)
	if token != nil && (token != run || token.session != cfg.SessionID || token.stopped.Load()) {
		return nil, ErrNoController
	}
	if run == nil {
		return nil, nil
	}
	if run.registered != nil {
		// Once the native controller was published, ordinary later lifecycle
		// operations (including Stop followed by a switch recovery) are governed
		// by the existing controller gate. The obsolete wake token may not reopen.
		if token != nil {
			return nil, ErrNoController
		}
		return nil, nil
	}
	if run.stopped.Load() {
		return nil, ErrNoController
	}
	if cfg.ProviderHandoff != nil || cfg.ReconnectOnly || cfg.ProviderConversationID != run.owner.ProviderConversationID {
		return nil, ErrControllerHandoff
	}
	record, err := s.requireChatSession(ctx, cfg.SessionID)
	if err != nil {
		return nil, err
	}
	if record.ControllerOwner() != run.owner {
		return nil, domain.ErrSessionNotProvisioning
	}
	if token == nil && cfg.ExpectedControllerOwner != run.owner {
		return nil, domain.ErrSessionNotProvisioning
	}
	return run, nil
}

// claimWakeGeneration updates the admitted owner only after the actual guarded
// native start claims its generation. No active provider calls occur here.
func (s *Service) claimWakeGeneration(ctx context.Context, run *wakeRun, generation string, liveReconnect bool) error {
	queue := s.wakeQueueGate(run.session)
	queue.Lock()
	defer queue.Unlock()
	if run.stopped.Load() || s.activeWake(run.session) != run {
		return ErrNoController
	}
	record, err := s.requireChatSession(ctx, run.session)
	if err != nil {
		return err
	}
	if record.ControllerOwner() != run.owner {
		return domain.ErrSessionNotProvisioning
	}
	writer, ok := s.store.(wakingQueueStore)
	if !ok {
		return errors.New("exact waking queue store is unavailable")
	}
	if _, special := s.store.(liveControllerClaimer); liveReconnect && special {
		// The optional live-reattachment write has no exact prior-owner and
		// branch CAS contract. Do not use it as an agentless wake mutation.
		return ports.ErrChatRecoveryInconclusive
	}
	err = writer.ClaimWakingChatControllerGeneration(ctx, run.conversationID, run.session, run.owner, run.branchID, generation)
	if err != nil {
		return err
	}
	record, err = s.requireChatSession(ctx, run.session)
	if err != nil {
		return err
	}
	expected := run.owner
	expected.ControllerGeneration = generation
	if record.ControllerOwner() != expected {
		return domain.ErrSessionNotProvisioning
	}
	run.owner = expected
	return nil
}

// stopWakeQueue handles an ordinary Stop when the exact wake still owns queued
// work. Once a running controller turn exists, its existing interrupt cutoff
// handles Stop instead. The gate and send lock ensure post-Stop rows survive.
func (s *Service) stopWakeQueue(ctx context.Context, id domain.SessionID) (bool, error) {
	queue := s.wakeQueueGate(id)
	queue.Lock()
	run := s.activeWake(id)
	if run == nil || run.stopped.Load() || !run.drain {
		queue.Unlock()
		return false, nil
	}
	if controller := run.registered; controller != nil {
		// Once registered there can be no further agentless intake. Release the
		// wake gate before waiting for ordinary provider dispatch to finish.
		snapshot := &wakeRun{session: run.session, owner: run.owner, conversationID: run.conversationID, branchID: run.branchID}
		queue.Unlock()
		controller.sendMu.Lock()
		defer controller.sendMu.Unlock()
		current, err := s.Controller(id)
		if err != nil || current != controller || controller.busy() {
			return false, nil
		}
		return s.stopWaitingWake(ctx, snapshot)
	}
	defer queue.Unlock()
	return s.stopWaitingWake(ctx, run)
}

func (s *Service) stopWaitingWake(ctx context.Context, run *wakeRun) (bool, error) {
	if _, err := s.store.NextQueuedTurn(ctx, run.conversationID); errors.Is(err, domain.ErrNoQueuedTurn) {
		return false, nil
	} else if err != nil {
		return true, err
	}
	return true, s.settleWakeQueue(ctx, run, domain.TurnStateInterrupted, "")
}

func (s *Service) cancelWakeTurn(ctx context.Context, id domain.SessionID, turnID string) (bool, error) {
	queue := s.wakeQueueGate(id)
	queue.Lock()
	defer queue.Unlock()
	run := s.activeWake(id)
	if run == nil || run.stopped.Load() || run.registered != nil || !run.drain {
		return false, nil
	}
	writer, ok := s.store.(wakingQueueStore)
	if !ok {
		return true, errors.New("exact waking queue store is unavailable")
	}
	return true, writer.CancelWakingQueuedTurn(ctx, run.conversationID, run.session, run.owner, run.branchID, turnID, s.now())
}

// retireWake closes admission before explicit teardown. A callback that has
// not yet acquired the controller lifecycle gate cannot reopen it afterwards.
func (s *Service) retireWake(ctx context.Context, id domain.SessionID) error {
	queue := s.wakeQueueGate(id)
	queue.Lock()
	defer queue.Unlock()
	run := s.activeWake(id)
	if run == nil || run.stopped.Load() {
		return nil
	}
	run.stopped.Store(true)
	if run.cancelAttempt != nil {
		run.cancelAttempt()
	}
	if run.registered == nil && run.drain {
		return s.settleWakeQueue(ctx, run, domain.TurnStateInterrupted, "")
	}
	return nil
}
