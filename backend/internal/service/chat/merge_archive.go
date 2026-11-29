package chat

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// PrepareChatMergeArchive checks the same provider and durable turn facts as
// idle hibernation. Apply additionally fences intake until the caller has
// finished teardown and persisted termination. Preview never stops or fences
// the controller beyond the read's dispatch lock.
func (s *Service) PrepareChatMergeArchive(ctx context.Context, expected domain.SessionRecord, hold bool) (func(context.Context) error, func(), error) {
	id := expected.ID
	gate := s.controllerGate(domain.SessionConversationOwner(id))
	if !gate.tryLock() {
		return nil, nil, ErrTurnRunning
	}
	keepGate := false
	defer func() {
		if !keepGate {
			gate.unlock()
		}
	}()

	matchesOwner := func(rec domain.SessionRecord) bool {
		return rec.Kind == domain.KindWorker && !rec.IsTerminated && !rec.IsTaskPreparation &&
			rec.ProvisionState.WithDefault() == domain.SessionProvisionReady &&
			rec.ControllerOwner() == expected.ControllerOwner() && rec.Revision == expected.Revision &&
			!s.isWaking(id) && !s.accountMoveAwaitingTarget(ctx, id)
	}
	rec, err := s.requireChatSession(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if !matchesOwner(rec) {
		return nil, nil, ErrTurnRunning
	}
	liveEligible := rec.EligibleForChatHibernation()
	released := rec.ChatControllerReleased()
	if !liveEligible && !released {
		return nil, nil, ErrTurnRunning
	}
	controller, err := s.Controller(id)
	controllerAbsent := errors.Is(err, ErrNoController)
	if err != nil && !controllerAbsent {
		return nil, nil, err
	}
	if controllerAbsent && !released {
		return nil, nil, err
	}
	releasedController := released && (controllerAbsent || controller.State() == ports.ChatControllerStopped)
	if releasedController {
		conversation, err := s.store.ConversationForSession(ctx, id)
		if err != nil {
			return nil, nil, fmt.Errorf("read released chat conversation: %w", err)
		}
		if conversation.ID == "" {
			return nil, nil, errors.New("released chat conversation ownership is unresolved")
		}
		branch, err := s.store.ConversationBranch(ctx, conversation.ID, conversation.ActiveBranchID)
		if err != nil {
			return nil, nil, fmt.Errorf("read released chat branch: %w", err)
		}
		if branch.ProviderConversationID == "" || branch.ProviderConversationID != rec.Metadata.ProviderConversationID {
			return nil, nil, errors.New("released chat conversation ownership is unresolved")
		}
		if err := s.checkChatMergeArchiveDurableQuiescence(ctx, id, conversation.ID); err != nil {
			return nil, nil, err
		}
		fresh, err := s.requireChatSession(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if !matchesOwner(fresh) || !fresh.ChatControllerReleased() || s.HasLiveChatController(id) {
			return nil, nil, ErrTurnRunning
		}
		if !hold {
			return nil, nil, nil
		}
		keepGate = true
		stop := func(ctx context.Context) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			current, err := s.requireChatSession(ctx, id)
			if err != nil {
				return err
			}
			if !matchesOwner(current) || !current.ChatControllerReleased() || s.HasLiveChatController(id) {
				return ErrTurnRunning
			}
			return nil
		}
		return stop, gate.unlock, nil
	}
	if !liveEligible {
		return nil, nil, ErrTurnRunning
	}
	if controller.State() != ports.ChatControllerReady || controller.generation != rec.Metadata.ControllerGeneration {
		return nil, nil, ErrTurnRunning
	}
	hibernator, ok := controller.conv.(ports.ChatProviderHibernator)
	if !ok {
		return nil, nil, errors.New("chat provider cannot confirm idle background work")
	}
	// Provider inventory may need its event stream. Do not hold sendMu while
	// asking it; recheck all dispatch and durable facts after the probe.
	ready, err := hibernator.CanHibernate(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("check chat background work: %w", err)
	}
	if !ready || !controller.sendMu.TryLock() {
		return nil, nil, ErrTurnRunning
	}
	defer controller.sendMu.Unlock()
	controller.mu.Lock()
	busy := controller.state != ports.ChatControllerReady ||
		controller.handoff != controllerHandoffNone ||
		controller.pendingTurnID != "" || controller.dispatchingTurnID != "" ||
		controller.compactionPending || controller.operations != 0 ||
		controller.forkDone != nil
	controller.mu.Unlock()
	if busy {
		return nil, nil, ErrTurnRunning
	}

	if err := s.checkChatMergeArchiveDurableQuiescence(ctx, id, controller.conversation.ID); err != nil {
		return nil, nil, err
	}
	fresh, err := s.requireChatSession(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if !matchesOwner(fresh) || !fresh.EligibleForChatHibernation() {
		return nil, nil, ErrTurnRunning
	}
	if !hold {
		return nil, nil, nil
	}

	// Reuse the branch-handoff fence: even a sender holding an earlier
	// controller pointer cannot enqueue work once sendMu is released.
	controller.mu.Lock()
	controller.handoff = controllerHandoffIdleBranch
	controller.branchHandoffDone = make(chan struct{})
	controller.mu.Unlock()
	keepGate = true
	stopping := false
	stop := func(ctx context.Context) error {
		stopping = true
		return s.stopLocked(ctx, id)
	}
	release := func() {
		if stopping {
			// A stop failure may leave a dying provider. Never reopen intake.
			controller.completeBranchHandoff()
		} else {
			controller.AbortHandoff()
		}
		gate.unlock()
	}
	return stop, release, nil
}

func (s *Service) checkChatMergeArchiveDurableQuiescence(ctx context.Context, id domain.SessionID, conversationID string) error {
	if conversationID == "" {
		return errors.New("chat conversation identity is unavailable")
	}
	if _, err := s.store.NextQueuedTurn(ctx, conversationID); err == nil {
		return ErrTurnRunning
	} else if !errors.Is(err, domain.ErrNoQueuedTurn) {
		return err
	}
	if running, err := s.store.ListVisibleRunningTurnProviderIDs(ctx, conversationID); err != nil {
		return err
	} else if len(running) != 0 {
		return ErrTurnRunning
	}
	if pending, err := s.store.HasPendingConversationInteractions(ctx, conversationID); err != nil {
		return err
	} else if pending {
		return ErrTurnRunning
	}
	turns, ok := s.sessions.(hibernationTurnReader)
	if !ok {
		return errors.New("chat turn state is unavailable")
	}
	settled, err := turns.LatestVisibleUserTurnSettled(ctx, conversationID, id)
	if err != nil {
		return err
	}
	if !settled {
		return ErrTurnRunning
	}
	if s.sides != nil {
		sides, err := s.sides.store.ListSideConversations(ctx, id, s.sides.launchID())
		if err != nil {
			return err
		}
		if len(sides) != 0 {
			return errors.New("an independent side chat is still open")
		}
	}
	return nil
}
