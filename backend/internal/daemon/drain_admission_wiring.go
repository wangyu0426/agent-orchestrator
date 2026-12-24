package daemon

import (
	"context"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
)

// scheduledIntakeRequestMarker is the ClientRequestID prefix every scheduled
// intake spawn carries (trackerintake.ScheduledIntakeClientRequestPrefix).
const scheduledIntakeRequestMarker = "scheduled-intake:"

// automationSessions attributes the spawns an automation dispatches to the
// automation admission source. Every other session operation passes through.
type automationSessions struct{ *sessionsvc.Service }

func (a automationSessions) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	return a.Service.Spawn(drainbarrier.WithSource(ctx, drainbarrier.SourceAutomation), cfg)
}

// intakeSessions attributes tracker intake spawns to the scheduled or ordinary
// intake source, so the barrier holds each independently.
type intakeSessions struct{ *sessionsvc.Service }

func (i intakeSessions) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	source := drainbarrier.SourceIntakeOrdinary
	if strings.HasPrefix(cfg.ClientRequestID, scheduledIntakeRequestMarker) {
		source = drainbarrier.SourceIntakeScheduled
	}
	return i.Service.Spawn(drainbarrier.WithSource(ctx, source), cfg)
}
