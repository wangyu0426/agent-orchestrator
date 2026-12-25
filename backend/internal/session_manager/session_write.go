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
// failed describes: another terminal launch, or another Chat controller. The
// cleanup of a failed launch must leave that row alone: its handles, workspace
// and liveness belong to the newer launch.
func launchSuperseded(current, failed domain.SessionRecord) bool {
	launch, generation := current.Metadata.RuntimeLaunchID, current.Metadata.ControllerGeneration
	return launch != "" && launch != failed.Metadata.RuntimeLaunchID ||
		generation != "" && generation != failed.Metadata.ControllerGeneration
}

// terminalLaunch names a terminal launch for its own cleanup.
func terminalLaunch(id domain.SessionID, launchID string) domain.SessionRecord {
	return domain.SessionRecord{ID: id, Metadata: domain.SessionMetadata{RuntimeLaunchID: launchID}}
}

// failedChatLaunch names a Chat launch for its own cleanup. before is the
// session as the launch found it, and generation the one chosen for this launch
// before it started. The row never supplies a generation as the launch's own:
// a different one there may already belong to a newer controller. Call it once
// the start has returned, so the launch can no longer claim the row.
func (m *Manager) failedChatLaunch(ctx context.Context, before domain.SessionRecord, generation string) domain.SessionRecord {
	readCtx, cancel := spawnRollbackContext(ctx)
	defer cancel()
	current, err := m.getRecord(readCtx, before.ID)
	if err != nil {
		m.logger.Warn("spawn rollback: read failed chat launch", "sessionID", before.ID, "error", err)
	} else if current.Metadata.ControllerGeneration == before.Metadata.ControllerGeneration {
		// The launch never claimed the row, which is still as it found it.
		return before
	}
	failed := before
	failed.Metadata.ControllerGeneration = generation
	return failed
}
