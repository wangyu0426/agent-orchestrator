package sessionmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Retry, restore, delete and review handoff of an unknown session report
// ErrNotFound and touch nothing.
func TestMissingSessionReturnsNotFoundWithoutSideEffects(t *testing.T) {
	const id = domain.SessionID("mer-404")
	cases := map[string]func(*Manager) error{
		"retry": func(m *Manager) error {
			_, err := m.ResumeAgentWithMode(context.Background(), id)
			return err
		},
		"restore": func(m *Manager) error {
			_, err := m.RestoreWithMode(context.Background(), id)
			return err
		},
		"delete": func(m *Manager) error { return m.DeleteSession(context.Background(), id, false) },
		"delete with cleanup": func(m *Manager) error {
			return m.DeleteSession(context.Background(), id, true)
		},
		"review handoff": func(m *Manager) error {
			state, err := m.DeliverReviewFeedback(context.Background(), domain.ReviewRun{ID: "r", SessionID: id}, "fix",
				func(context.Context, bool) error { t.Fatal("admit called"); return nil })
			if state != "" {
				t.Fatalf("state = %q", state)
			}
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			m, st, rt, ws := newManager()
			if err := call(m); !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
			if len(st.sessions) != 0 || rt.created != 0 || rt.destroyed != 0 || ws.destroyed != 0 {
				t.Fatalf("side effects: sessions=%d runtime=%d/%d workspace=%d", len(st.sessions), rt.created, rt.destroyed, ws.destroyed)
			}
		})
	}
}
