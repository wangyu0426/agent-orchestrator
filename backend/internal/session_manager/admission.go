package sessionmanager

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

// ErrAdmissionHeld means a drain barrier holds this admission. Nothing was
// created, retried or transferred.
var ErrAdmissionHeld = drainbarrier.ErrHeld

// admit opens an admission section for project. An empty project is an unknown
// scope, which every barrier holds. The caller ends the section when the work
// it admitted has settled. With no guard installed it admits.
func (m *Manager) admit(ctx context.Context, project domain.ProjectID, def drainbarrier.Source) (func(), error) {
	scope := ""
	if project != "" {
		scope = drainbarrier.ProjectScope(string(project))
	}
	release, err := drainbarrier.Admit(ctx, m.admission, scope, drainbarrier.SourceFrom(ctx, def))
	if err != nil {
		return nil, fmt.Errorf("admission: %w", err)
	}
	return release, nil
}

// admitSession scopes the admission to the project of an existing session. A
// session that cannot be read has an unknown scope, which holds. A guard that
// is not installed skips the read.
func (m *Manager) admitSession(ctx context.Context, id domain.SessionID, def drainbarrier.Source) (func(), error) {
	if m.admission == nil {
		return func() {}, nil
	}
	rec, found, err := m.store.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	return m.admit(ctx, rec.ProjectID, def)
}

func isAdmissionHeld(err error) bool { return errors.Is(err, drainbarrier.ErrHeld) }
