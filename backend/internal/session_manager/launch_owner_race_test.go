package sessionmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// takenRuntime runs taken while the agent's terminal is being created.
type takenRuntime struct {
	*fakeRuntime
	taken func(domain.SessionID)
}

func (r *takenRuntime) Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	r.taken(cfg.SessionID)
	return r.fakeRuntime.Create(ctx, cfg)
}

// Every launch must be recorded against the owner it found before it started
// the agent, so a newer launch that commits meanwhile keeps the session.
func TestLaunchLeavesASessionTakenWhileItStarted(t *testing.T) {
	ctx := context.Background()
	stored := func(mode domain.SessionMode, terminated bool) domain.SessionRecord {
		return domain.SessionRecord{ID: "mer-1", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
			Mode: mode, IsTerminated: terminated, Activity: domain.Activity{State: domain.ActivityExited},
			Metadata: domain.SessionMetadata{WorkspacePath: "/ws/mer-1", Branch: "ao/mer-1/root", Prompt: "do it",
				AgentSessionID: "native-1", ProviderConversationID: "thread-1"}}
	}
	spawn := func(mode domain.SessionMode) func(*Manager) error {
		return func(m *Manager) error {
			_, _, _, err := m.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker,
				Harness: domain.HarnessClaudeCode, RequestedMode: mode, Prompt: "do it"})
			return err
		}
	}
	restore := func(m *Manager) error {
		_, err := m.RestoreWithMode(ctx, "mer-1")
		return err
	}
	for _, tc := range []struct {
		name   string
		mode   domain.SessionMode
		seed   bool
		launch func(*Manager) error
	}{
		{name: "terminal spawn", mode: domain.SessionModeTUI, launch: spawn(domain.SessionModeTUI)},
		{name: "terminal restore", mode: domain.SessionModeTUI, seed: true, launch: restore},
		{name: "chat spawn", mode: domain.SessionModeChat, launch: spawn(domain.SessionModeChat)},
		{name: "chat restore", mode: domain.SessionModeChat, seed: true, launch: restore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher := &recordingLauncher{}
			m, st, rt := newChatManager(launcher)
			if tc.seed {
				st.sessions["mer-1"] = stored(tc.mode, true)
			}
			var newer domain.SessionRecord
			taken := func(id domain.SessionID) {
				newer = st.sessions[id]
				newer.IsTerminated = false
				newer.Metadata.WorkspacePath = "/ws/mer-1"
				if tc.mode == domain.SessionModeChat {
					newer.Metadata.ControllerGeneration = "newer"
				} else {
					newer.Metadata.RuntimeLaunchID = "newer"
				}
				newer.Revision++
				st.sessions[id] = newer
			}
			m.runtime = &takenRuntime{fakeRuntime: rt, taken: taken}
			launcher.beforeStart = func(cfg ChatStart) { taken(cfg.SessionID) }

			if err := tc.launch(m); !errors.Is(err, ports.ErrSessionLaunchSuperseded) {
				t.Fatalf("err = %v, want ErrSessionLaunchSuperseded", err)
			}
			if got := st.sessions[newer.ID]; got.IsTerminated || got.ControllerOwner() != newer.ControllerOwner() {
				t.Fatalf("owner = %+v, want the newer launch %+v", got.ControllerOwner(), newer.ControllerOwner())
			}
		})
	}
}
