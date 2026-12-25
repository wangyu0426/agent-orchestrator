package sessionmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// replacedLauncher lets a newer controller take the session, either before the
// failed start returns or while the failed controller is being stopped.
type replacedLauncher struct {
	*recordingLauncher
	store            *fakeStore
	claims           bool // claim the row before reporting anything, as Chat does
	readyErr         error
	replacedStarting string
	replacedStopping string
}

func (l *replacedLauncher) StartChat(ctx context.Context, cfg ChatStart) (ChatStarted, error) {
	if l.claims {
		l.setGeneration(cfg.SessionID, cfg.ControllerGeneration)
	}
	started, err := l.recordingLauncher.StartChat(ctx, cfg)
	if err == nil {
		err = l.readyErr
	}
	if l.replacedStarting != "" {
		l.setGeneration(cfg.SessionID, l.replacedStarting)
	}
	return started, err
}

func (l *replacedLauncher) StopChat(ctx context.Context, id domain.SessionID) error {
	if l.replacedStopping != "" {
		l.setGeneration(id, l.replacedStopping)
	}
	return l.recordingLauncher.StopChat(ctx, id)
}

func (l *replacedLauncher) setGeneration(id domain.SessionID, generation string) {
	rec := l.store.sessions[id]
	rec.Metadata.ControllerGeneration = generation
	rec.Revision++
	l.store.sessions[id] = rec
}

func TestFailedChatSpawnEndsOnlyItsOwnController(t *testing.T) {
	failure := errors.New("provider failed")
	for _, tc := range []struct {
		name     string
		launcher replacedLauncher
		inner    recordingLauncher
		ended    bool
	}{
		{name: "first turn failed", inner: recordingLauncher{turnErr: failure}, ended: true},
		{name: "first turn failed, then replaced", inner: recordingLauncher{turnErr: failure}, launcher: replacedLauncher{replacedStopping: "newer"}},
		{name: "start failed after commit", launcher: replacedLauncher{readyErr: failure}, ended: true},
		{name: "start failed after commit, then replaced", launcher: replacedLauncher{readyErr: failure, replacedStopping: "newer"}},
		// The session must not stay live because its claim was never reported.
		{name: "start failed after claiming", inner: recordingLauncher{startErr: failure}, launcher: replacedLauncher{claims: true}, ended: true},
		{name: "start failed after claiming, already replaced", inner: recordingLauncher{startErr: failure}, launcher: replacedLauncher{claims: true, replacedStarting: "newer"}},
		{name: "start failed before claiming", inner: recordingLauncher{startErr: failure}, ended: true},
		{name: "start failed before claiming, already replaced", inner: recordingLauncher{startErr: failure}, launcher: replacedLauncher{replacedStarting: "newer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher := tc.launcher
			launcher.recordingLauncher = &tc.inner
			m, st, _ := newChatManager(&launcher)
			launcher.store = st
			// The worktree stays, so the row is parked rather than deleted.
			m.workspace = &fakeWorkspace{destroyErr: ports.ErrWorkspaceDirty}
			if _, _, _, err := m.Spawn(context.Background(), ports.SpawnConfig{
				ProjectID: chatTestProject, Kind: domain.KindWorker, Harness: domain.HarnessCodex,
				RequestedMode: domain.SessionModeChat, Prompt: "do it",
			}); !errors.Is(err, failure) {
				t.Fatalf("Spawn = %v, want the provider failure", err)
			}
			if len(st.sessions) != 1 {
				t.Fatalf("sessions = %d, want 1", len(st.sessions))
			}
			for _, got := range st.sessions {
				if got.IsTerminated != tc.ended {
					t.Fatalf("terminated = %v with generation %q, want %v", got.IsTerminated, got.Metadata.ControllerGeneration, tc.ended)
				}
			}
		})
	}
}

func TestFailedChatLaunchNamesItsOwnGeneration(t *testing.T) {
	for _, tc := range []struct{ name, row, want string }{
		{"claimed", "own", "own"},
		{"never claimed", "previous", "previous"},
		{"replaced before the read", "newer", "own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, _ := newChatManager(&recordingLauncher{})
			before := domain.SessionRecord{ID: "mer-1", Metadata: domain.SessionMetadata{ControllerGeneration: "previous"}}
			current := before
			current.Metadata.ControllerGeneration = tc.row
			st.sessions[current.ID] = current
			if got := m.failedChatLaunch(context.Background(), before, "own").Metadata.ControllerGeneration; got != tc.want {
				t.Fatalf("generation = %q, want %q", got, tc.want)
			}
		})
	}
}
