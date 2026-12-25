package sessionmanager

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionwrite"
)

// mutateSession applies apply to the session's current row and writes the
// result. apply runs again on the newer row when another writer lands first, so
// it must check there that its change still applies, and return false when it
// does not. A missing session returns ports.ErrSessionNotFound; lost races
// beyond the retry bound return ports.ErrSessionRevisionConflict.
func (m *Manager) mutateSession(ctx context.Context, id domain.SessionID, operation string, apply func(*domain.SessionRecord) bool) error {
	return sessionwrite.Retry(ctx, id, operation, func() error {
		rec, ok, err := m.store.GetSession(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: %w: %s", operation, ports.ErrSessionNotFound, id)
		}
		if !apply(&rec) {
			return nil
		}
		return m.store.UpdateSession(ctx, rec)
	})
}

// logCleanupWrite reports a failed best-effort cleanup write. A session that is
// already gone has nothing left to clean up.
func (m *Manager) logCleanupWrite(operation string, id domain.SessionID, err error) {
	if err != nil && !errors.Is(err, ports.ErrSessionNotFound) {
		m.logger.Warn(operation, "sessionID", id, "error", err)
	}
}

// launchSuperseded reports whether current runs a launch other than the one
// failed describes. The cleanup of a failed launch must leave that row alone:
// its handles, workspace and liveness belong to the newer launch.
func launchSuperseded(current, failed domain.SessionRecord) bool {
	launch := current.Metadata.RuntimeLaunchID
	return launch != "" && launch != failed.Metadata.RuntimeLaunchID
}
