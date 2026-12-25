package sessionmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// replacedWhileStopping lets a newer controller take the session while the
// failed one is being stopped, the slow part of the cleanup.
type replacedWhileStopping struct {
	*recordingLauncher
	store     *fakeStore
	claim     string // the generation a start claims before it reports anything
	readyErr  error
	replacing string
}

func (l *replacedWhileStopping) StartChat(ctx context.Context, cfg ChatStart) (ChatStarted, error) {
	if l.claim != "" {
		l.setGeneration(cfg.SessionID, l.claim)
	}
	started, err := l.recordingLauncher.StartChat(ctx, cfg)
	if err == nil {
		err = l.readyErr
	}
	return started, err
}

func (l *replacedWhileStopping) StopChat(ctx context.Context, id domain.SessionID) error {
	if l.replacing != "" {
		l.setGeneration(id, l.replacing)
	}
	return l.recordingLauncher.StopChat(ctx, id)
}

func (l *replacedWhileStopping) setGeneration(id domain.SessionID, generation string) {
	rec := l.store.sessions[id]
	rec.Metadata.ControllerGeneration = generation
	rec.Revision++
	l.store.sessions[id] = rec
}

func TestFailedChatSpawnEndsOnlyItsOwnController(t *testing.T) {
	failure := errors.New("provider failed")
	for _, tc := range []struct {
		name     string
		launcher replacedWhileStopping
		inner    recordingLauncher
		ended    bool
	}{
		{name: "first turn failed", inner: recordingLauncher{turnErr: failure}, ended: true},
		{name: "first turn failed, then replaced", inner: recordingLauncher{turnErr: failure}, launcher: replacedWhileStopping{replacing: "newer"}},
		{name: "start failed after commit", launcher: replacedWhileStopping{readyErr: failure}, ended: true},
		{name: "start failed after commit, then replaced", launcher: replacedWhileStopping{readyErr: failure, replacing: "newer"}},
		// The session must not stay live because its claim was never reported.
		{name: "start failed after claiming", inner: recordingLauncher{startErr: failure}, launcher: replacedWhileStopping{claim: "gen-1"}, ended: true},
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
	for _, tc := range []struct{ name, row, started, want string }{
		{"commit refused, row untouched", "previous", "own", "previous"},
		{"claimed and reported", "own", "own", "own"},
		{"replaced before the read", "newer", "own", "own"},
		{"claimed, never reported", "own", "", "own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, _ := newChatManager(&recordingLauncher{})
			before := domain.SessionRecord{ID: "mer-1", Metadata: domain.SessionMetadata{ControllerGeneration: "previous"}}
			current := before
			current.Metadata.ControllerGeneration = tc.row
			st.sessions[current.ID] = current
			if got := m.failedChatLaunch(context.Background(), before, tc.started).Metadata.ControllerGeneration; got != tc.want {
				t.Fatalf("generation = %q, want %q", got, tc.want)
			}
		})
	}
}
