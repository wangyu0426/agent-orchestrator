package sqlitetest

import (
	"context"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// PutSession sets a session's general state to rec for a fixture that does not
// follow the row's revision or life. Tests of conflict behavior call the store
// directly.
func PutSession(t testing.TB, st *sqlite.Store, rec domain.SessionRecord) {
	t.Helper()
	ctx := context.Background()
	current, found, err := st.GetSession(ctx, rec.ID)
	if err != nil || !found {
		t.Fatalf("put session %s: found=%v err=%v", rec.ID, found, err)
	}
	rec.Revision = current.Revision
	if err := st.LaunchSession(ctx, rec); err != nil {
		t.Fatalf("put session %s: %v", rec.ID, err)
	}
}
