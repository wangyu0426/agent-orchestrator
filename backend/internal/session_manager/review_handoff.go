package sessionmanager

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionguard"
)

// DeliverReviewFeedback uses a stable Chat message ID. A terminal does not
// provide equivalent acknowledgement, so admit reserves its one write before
// any bytes are sent.
func (m *Manager) DeliverReviewFeedback(ctx context.Context, run domain.ReviewRun, message string, admit func(context.Context, bool) error) (string, error) {
	if releaseAdmission, err := m.admitSession(ctx, run.SessionID, drainbarrier.SourceReview); err != nil {
		if isAdmissionHeld(err) {
			return "delivery_deferred", nil
		}
		return "", err
	} else {
		defer releaseAdmission()
	}
	rec, found, err := m.store.GetSession(ctx, run.SessionID)
	if err != nil {
		return "", err
	}
	if !found || rec.IsTerminated || rec.Activity.State == domain.ActivityExited || rec.ProvisionState.WithDefault() != domain.SessionProvisionReady {
		return "worker_unavailable", nil
	}
	if !rec.AutoInjectReview {
		return "auto_inject_paused", nil
	}
	if rec.Activity.State != domain.ActivityIdle {
		return "worker_paused", nil
	}
	deliveryID := "native-review:" + run.ID
	if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat {
		release, ok := m.AcquireSessionInput(run.SessionID)
		if !ok {
			return "worker_paused", nil
		}
		defer release()
		current, found, err := m.store.GetSession(ctx, run.SessionID)
		if err != nil {
			return "", err
		}
		if !found || current.IsTerminated || current.Activity.State != domain.ActivityIdle ||
			!current.AutoInjectReview || current.ControllerOwner() != rec.ControllerOwner() {
			return "worker_paused", nil
		}
		if err := admit(ctx, false); err != nil {
			return "", err
		}
		handled, err := m.sendChat(ctx, run.SessionID, message, deliveryID, ports.MessageDeliveryOptions{})
		if err != nil {
			return "", err
		}
		if !handled {
			return "worker_unavailable", nil
		}
		return "delivered", nil
	}

	message = domain.WrapSessionDelivery(deliveryID, message)
	outcome, err := m.messenger.NudgeTerminalWhenIdle(ctx, run.SessionID, message, m.composerBusyCheck(),
		func(ctx context.Context, current domain.SessionRecord) error {
			if !current.AutoInjectReview || current.ControllerOwner() != rec.ControllerOwner() {
				return ErrOperationInProgress
			}
			return admit(ctx, true)
		})
	if err != nil {
		return "", err
	}
	if outcome != sessionguard.Sent {
		return "worker_paused", nil
	}
	return "delivered", nil
}
