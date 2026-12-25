package sessionmanager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// busyStore loses every revision race: something else writes the session
// between each read and write.
type busyStore struct {
	*fakeStore
	writes int
}

func (s *busyStore) UpdateSession(ctx context.Context, rec domain.SessionRecord) error {
	s.writes++
	current := s.sessions[rec.ID]
	current.Revision++
	s.sessions[rec.ID] = current
	return s.fakeStore.UpdateSession(ctx, rec)
}

func TestMutateSessionReportsExhaustedRetriesAndMissingRows(t *testing.T) {
	st := &busyStore{fakeStore: newFakeStore()}
	st.sessions["mer-1"] = mkLive("mer-1")
	m := &Manager{store: st}
	rename := func(rec *domain.SessionRecord) bool { rec.Metadata.Model = "changed"; return true }

	err := m.mutateSession(context.Background(), "mer-1", "test write", rename)
	if !errors.Is(err, ports.ErrSessionRevisionConflict) || st.writes != 4 {
		t.Fatalf("err = %v after %d writes, want a conflict after 4", err, st.writes)
	}
	if st.sessions["mer-1"].Metadata.Model == "changed" {
		t.Fatal("a write that lost its race landed")
	}
	err = m.mutateSession(context.Background(), "mer-404", "test write", rename)
	if !errors.Is(err, ports.ErrSessionNotFound) || errors.Is(err, ports.ErrSessionRevisionConflict) {
		t.Fatalf("missing session = %v", err)
	}
}

// The cleanup of a failed launch runs late: by then the user may have
// restored the session. Its workspace, handles and liveness are not touched.
func TestFailedLaunchCleanupLeavesANewerLaunchAlone(t *testing.T) {
	st := newFakeStore()
	failed := mkLive("mer-1")
	failed.Metadata.RuntimeLaunchID = "failed-launch"
	newer := failed
	newer.Metadata.RuntimeLaunchID, newer.Metadata.RuntimeHandleID = "newer-launch", "newer-handle"
	st.sessions["mer-1"] = newer
	lcm := &fakeLCM{store: st}
	m := New(Deps{Runtime: &fakeRuntime{}, Agents: singleAgent{agent: &recordingAgent{}}, Workspace: &fakeWorkspace{}, Store: st,
		Messenger: &fakeMessenger{}, Lifecycle: lcm})

	ctx := context.Background()
	m.preserveFailedSpawnWorkspace(ctx, failed, ports.WorkspaceInfo{Path: "/old", Branch: "old"}, true)
	m.markSpawnFailedTerminatedAfterFailure(ctx, failed, true)
	if got := st.sessions["mer-1"]; got.IsTerminated || got.Metadata != newer.Metadata {
		t.Fatalf("newer launch was changed: %+v", got)
	}

	// The same cleanup does land on the launch that failed.
	st.sessions["mer-1"] = failed
	m.markSpawnFailedTerminatedAfterFailure(ctx, failed, true)
	if got := st.sessions["mer-1"]; !got.IsTerminated || got.Metadata.WorkspacePath != "" || got.Metadata.RuntimeHandleID != "" {
		t.Fatalf("failed launch was not cleaned up: %+v", got)
	}
}

// The newer launch may take over after the cleanup has read the session but
// before it writes. The cleanup must still not end it.
func TestFailedLaunchCleanupDoesNotEndALaunchThatTookOverMeanwhile(t *testing.T) {
	ctx := context.Background()
	m, st, id := newRaceManager(t, func(rec *domain.SessionRecord) { rec.Metadata.RuntimeLaunchID = "failed-launch" })
	m.lcm = lifecycle.New(st, nil)
	failed, _, err := st.Store.GetSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	st.between = func() {
		newer := failed
		newer.Metadata.RuntimeLaunchID, newer.Metadata.RuntimeHandleID = "newer-launch", "newer-handle"
		if err := st.UpdateSession(ctx, newer); err != nil {
			t.Fatal(err)
		}
	}
	m.markSpawnFailedTerminatedAfterFailure(ctx, failed, true)
	got, _, err := st.Store.GetSession(ctx, id)
	if err != nil || got.IsTerminated || got.Metadata.RuntimeLaunchID != "newer-launch" || got.Metadata.RuntimeHandleID != "newer-handle" {
		t.Fatalf("newer launch was changed: terminated=%v %+v err=%v", got.IsTerminated, got.Metadata, err)
	}
}

func TestRecordAutomationLaunchRefusesASessionItNoLongerOwns(t *testing.T) {
	launch := domain.SessionMetadata{RuntimeLaunchID: "launch-1", RuntimeHandleID: "handle-1", WorkspacePath: "/ws"}
	for name, edit := range map[string]func(*domain.SessionRecord){
		"ended":          func(rec *domain.SessionRecord) { rec.IsTerminated = true },
		"launched again": func(rec *domain.SessionRecord) { rec.Metadata.RuntimeLaunchID = "launch-2" },
	} {
		t.Run(name, func(t *testing.T) {
			m, st, id := newRaceManager(t, edit)
			before, _, _ := st.GetSession(context.Background(), id)
			if err := m.recordAutomationLaunch(context.Background(), id, launch); err == nil {
				t.Fatal("the launch was recorded")
			}
			if after, _, _ := st.GetSession(context.Background(), id); after.Revision != before.Revision {
				t.Fatalf("session was written: %+v", after)
			}
		})
	}
}

// A launch gathers its facts before it writes them. What the agent reported in
// that time is newer, through both writes: the launch record and MarkSpawned.
func TestAutomationLaunchKeepsWhatTheAgentReportedWhileStarting(t *testing.T) {
	ctx := context.Background()
	launchedAt := signalledAt.Add(time.Minute)
	launch := domain.SessionMetadata{RuntimeLaunchID: "launch-1", RuntimeHandleID: "handle-1", WorkspacePath: "/ws",
		Prompt: "scheduled task", LatestUserPrompt: "scheduled task", LatestUserPromptAt: launchedAt}
	for _, tc := range []struct {
		name, prompt, native string
		at                   time.Time
		signal               bool
	}{
		{name: "agent reported", signal: true, prompt: "typed while starting", at: signalledAt, native: "reported-native"},
		{name: "nothing reported", prompt: "scheduled task", at: launchedAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, id := newRaceManager(t, func(*domain.SessionRecord) {})
			before, _, err := st.Store.GetSession(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.signal {
				st.signalBetween(t, id)
			}
			check := func(write string) {
				t.Helper()
				got, _, err := st.Store.GetSession(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if md := got.Metadata; md.RuntimeLaunchID != "launch-1" || md.Prompt != "scheduled task" || md.LatestUserPrompt != tc.prompt ||
					!md.LatestUserPromptAt.Equal(tc.at) || md.AgentSessionID != tc.native {
					t.Fatalf("after %s: launch=%q prompt=%q at %v native=%q", write, md.RuntimeLaunchID, md.LatestUserPrompt, md.LatestUserPromptAt, md.AgentSessionID)
				}
			}
			if err := m.recordAutomationLaunch(ctx, id, launch); err != nil {
				t.Fatal(err)
			}
			check("the launch record")
			if err := lifecycle.New(st.Store, nil).MarkSpawned(ctx, id, before.ControllerOwner(), launch); err != nil {
				t.Fatal(err)
			}
			check("MarkSpawned")
		})
	}
}
