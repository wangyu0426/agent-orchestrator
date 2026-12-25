// Package sessionwrite is the shared conflict policy for revision-checked
// session writes.
package sessionwrite

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// maxRetries matches the activity projection's bound: one write in flight per
// competing writer is normal, more than that is contention worth reporting.
const maxRetries = 3

// Retry runs attempt until it does not lose a revision race. Each attempt must
// read the session again and check that its write still applies to what it
// read; replaying a record from an earlier read would bring back the lost
// update the revision check exists to stop. Exhausted retries are logged and
// return an error matching ports.ErrSessionRevisionConflict; every other
// error, including a missing session, returns at once.
func Retry(ctx context.Context, id domain.SessionID, operation string, attempt func() error) error {
	for tries := 1; ; tries++ {
		err := attempt()
		if !errors.Is(err, ports.ErrSessionRevisionConflict) {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}
		if tries > maxRetries {
			slog.Default().Warn("session write contention", "session", id, "operation", operation, "attempts", tries, "error", err)
			return fmt.Errorf("%s: gave up after %d attempts: %w", operation, tries, err)
		}
	}
}
