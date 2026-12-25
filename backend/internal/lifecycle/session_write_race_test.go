package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// writeRaceStore lets a writer that does not hold the lifecycle lock in right
// after the nth read of the session.
type writeRaceStore struct {
	*sqlite.Store
	after   int
	between func()
}

func (s *writeRaceStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	rec, ok, err := s.Store.GetSession(ctx, id)
	if s.after--; s.after == 0 {
		s.between()
	}
	return rec, ok, err
}

func newWriteRace(t *testing.T) (*Manager, *writeRaceStore, domain.SessionRecord) {
	t.Helper()
	ctx := context.Background()
	at := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	raw := sqlitetest.MustOpen(t)
	if err := raw.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: t.TempDir(), RegisteredAt: at}); err != nil {
		t.Fatal(err)
	}
	rec, err := raw.CreateSession(ctx, domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Mode: domain.SessionModeTUI, CreatedAt: at, UpdatedAt: at, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: at},
		Metadata: domain.SessionMetadata{RuntimeHandleID: "handle-1", RuntimeLaunchID: "launch-1"}})
	if err != nil {
		t.Fatal(err)
	}
	st := &writeRaceStore{Store: raw}
	st.between = func() {
		if _, err := raw.SetSessionPreviewURL(ctx, rec.ID, "http://localhost:4321", at); err != nil {
			t.Fatal(err)
		}
	}
	return New(st, nil, WithClock(func() time.Time { return at.Add(time.Hour) })), st, rec
}

func TestWorkloadExitKeepsAFactWrittenOutsideTheLifecycleLock(t *testing.T) {
	m, st, rec := newWriteRace(t)
	st.after = 1
	if err := m.ApplyRuntimeObservation(context.Background(), rec.ID, ports.RuntimeFacts{
		LaunchID: "launch-1", Runtime: ports.ProbeAlive, Workload: ports.ProbeDead,
	}); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.Store.GetSession(context.Background(), rec.ID)
	if err != nil || got.Activity.State != domain.ActivityExited || got.Metadata.PreviewURL != "http://localhost:4321" {
		t.Fatalf("activity=%q preview=%q err=%v", got.Activity.State, got.Metadata.PreviewURL, err)
	}
}

func TestTerminationKeepsAFactWrittenOutsideTheLifecycleLock(t *testing.T) {
	m, st, rec := newWriteRace(t)
	st.after = 2 // the read inside the write, not the one that finalizes usage
	if err := m.MarkTerminated(context.Background(), rec.ID); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.Store.GetSession(context.Background(), rec.ID)
	if err != nil || !got.IsTerminated || got.Metadata.PreviewURL != "http://localhost:4321" {
		t.Fatalf("terminated=%v preview=%q err=%v", got.IsTerminated, got.Metadata.PreviewURL, err)
	}
}

func TestMarkSpawnedKeepsAFactWrittenOutsideTheLifecycleLock(t *testing.T) {
	m, st, rec := newWriteRace(t)
	st.after = 1
	if err := m.MarkSpawned(context.Background(), rec.ID, rec.ControllerOwner(), domain.SessionMetadata{RuntimeHandleID: "handle-2", RuntimeLaunchID: "launch-2"}); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.Store.GetSession(context.Background(), rec.ID)
	if err != nil || got.Metadata.RuntimeLaunchID != "launch-2" || got.Metadata.PreviewURL != "http://localhost:4321" {
		t.Fatalf("launch=%q preview=%q err=%v", got.Metadata.RuntimeLaunchID, got.Metadata.PreviewURL, err)
	}
}

// A launch that finds the session ended between its read and its write fails,
// so its caller rolls the new process back. It never brings the session back.
func TestMarkSpawnedDoesNotReviveASessionEndedMeanwhile(t *testing.T) {
	ctx := context.Background()
	m, st, rec := newWriteRace(t)
	st.after = 1
	st.between = func() {
		ended, _, err := st.Store.GetSession(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		ended.IsTerminated = true
		if err := st.UpdateSession(ctx, ended); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.MarkSpawned(ctx, rec.ID, rec.ControllerOwner(), domain.SessionMetadata{RuntimeHandleID: "handle-2", RuntimeLaunchID: "launch-2"}); err == nil {
		t.Fatal("a launch took over a session that ended meanwhile")
	}
	got, _, err := st.Store.GetSession(ctx, rec.ID)
	if err != nil || !got.IsTerminated || got.Metadata.RuntimeLaunchID != "launch-1" {
		t.Fatalf("terminated=%v launch=%q err=%v", got.IsTerminated, got.Metadata.RuntimeLaunchID, err)
	}
}

func TestChatSpawnCommitKeepsAFactWrittenOutsideTheLifecycleLock(t *testing.T) {
	ctx := context.Background()
	m, st, terminal := newWriteRace(t)
	at := terminal.CreatedAt
	rec, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex,
		Mode: domain.SessionModeChat, CreatedAt: at, UpdatedAt: at, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: at}})
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := st.CreateConversation(ctx, "chat-1", domain.ConversationScopeSession, "mer", rec.ID, at)
	if err != nil {
		t.Fatal(err)
	}
	st.after = 1
	st.between = func() {
		if _, err := st.SetSessionPreviewURL(ctx, rec.ID, "http://localhost:4321", at); err != nil {
			t.Fatal(err)
		}
	}
	boundary := domain.ConversationBranch{ID: "boundary-1", ConversationID: conversation.ID, SessionID: rec.ID, ProviderConversationID: "thread-1",
		ParentBranchID: conversation.ActiveBranchID, ForkAfterSequence: conversation.LatestSequence, ProviderScopeID: "boundary-1", CreatedAt: at}
	if err := m.MarkChatSpawned(ctx, rec.ID, rec.ControllerOwner(), domain.SessionMetadata{ProviderConversationID: "thread-1", ControllerGeneration: "generation-1"}, boundary); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.Store.GetSession(ctx, rec.ID)
	if err != nil || got.Metadata.ProviderConversationID != "thread-1" || got.Metadata.PreviewURL != "http://localhost:4321" {
		t.Fatalf("thread=%q preview=%q err=%v", got.Metadata.ProviderConversationID, got.Metadata.PreviewURL, err)
	}
}

// Starting an agent takes long enough for a newer launch to commit before this
// one reads the session at all. That owner is not this launch's starting point.
func TestMarkSpawnedRefusesASessionTakenWhileItStarted(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		mode   domain.SessionMode
		launch domain.SessionMetadata
		taken  func(*domain.SessionRecord)
		want   error // nil when the launch may still take the session
	}{
		{name: "newer terminal launch", mode: domain.SessionModeTUI, launch: domain.SessionMetadata{RuntimeLaunchID: "own"},
			taken: func(rec *domain.SessionRecord) { rec.Metadata.RuntimeLaunchID = "newer" }, want: ports.ErrSessionLaunchSuperseded},
		{name: "newer chat controller", mode: domain.SessionModeChat, launch: domain.SessionMetadata{ProviderConversationID: "thread-1", ControllerGeneration: "own"},
			taken: func(rec *domain.SessionRecord) { rec.Metadata.ControllerGeneration = "newer" }, want: ports.ErrSessionLaunchSuperseded},
		{name: "switched provider", mode: domain.SessionModeTUI, launch: domain.SessionMetadata{RuntimeLaunchID: "own"},
			taken: func(rec *domain.SessionRecord) { rec.Harness = domain.HarnessCodex }, want: ports.ErrSessionLaunchSuperseded},
		{name: "ended", mode: domain.SessionModeTUI, launch: domain.SessionMetadata{RuntimeLaunchID: "own"},
			taken: func(rec *domain.SessionRecord) { rec.IsTerminated = true }, want: ports.ErrSessionTerminated},
		{name: "own launch already saved", mode: domain.SessionModeTUI, launch: domain.SessionMetadata{RuntimeLaunchID: "own"},
			taken: func(rec *domain.SessionRecord) { rec.Metadata.RuntimeLaunchID = "own" }},
		{name: "own generation already claimed", mode: domain.SessionModeChat, launch: domain.SessionMetadata{ProviderConversationID: "thread-1", ControllerGeneration: "own"},
			taken: func(rec *domain.SessionRecord) { rec.Metadata.ControllerGeneration = "own" }},
		{name: "agent reported its session", mode: domain.SessionModeTUI, launch: domain.SessionMetadata{RuntimeLaunchID: "own"},
			taken: func(rec *domain.SessionRecord) { rec.Metadata.AgentSessionID = "native-1" }},
	} {
		for _, boundary := range []bool{false, true} {
			if boundary && tc.mode != domain.SessionModeChat {
				continue
			}
			name := tc.name
			if boundary {
				name += ", with a provider boundary"
			}
			t.Run(name, func(t *testing.T) {
				m, st, terminal := newWriteRace(t)
				at := terminal.CreatedAt
				rec, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
					Mode: tc.mode, CreatedAt: at, UpdatedAt: at, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: at}})
				if err != nil {
					t.Fatal(err)
				}
				conversation, err := st.CreateConversation(ctx, "chat-1", domain.ConversationScopeSession, "mer", rec.ID, at)
				if err != nil {
					t.Fatal(err)
				}
				taken := rec
				tc.taken(&taken)
				if err := st.UpdateSession(ctx, taken); err != nil {
					t.Fatal(err)
				}
				before, _, err := st.Store.GetSession(ctx, rec.ID)
				if err != nil {
					t.Fatal(err)
				}

				if boundary {
					err = m.MarkChatSpawned(ctx, rec.ID, rec.ControllerOwner(), tc.launch, domain.ConversationBranch{ID: "boundary-1", ConversationID: conversation.ID,
						SessionID: rec.ID, ProviderConversationID: "thread-1", ParentBranchID: conversation.ActiveBranchID,
						ForkAfterSequence: conversation.LatestSequence, ProviderScopeID: "boundary-1", CreatedAt: at})
				} else {
					err = m.MarkSpawned(ctx, rec.ID, rec.ControllerOwner(), tc.launch)
				}
				if !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				got, _, err := st.Store.GetSession(ctx, rec.ID)
				if err != nil {
					t.Fatal(err)
				}
				if tc.want != nil && got.Revision != before.Revision {
					t.Fatalf("the refused launch wrote the session: %+v", got.ControllerOwner())
				}
				if own := tc.launch; tc.want == nil && (got.Metadata.RuntimeLaunchID != own.RuntimeLaunchID || got.Metadata.ControllerGeneration != own.ControllerGeneration) {
					t.Fatalf("owner = %+v, want this launch", got.ControllerOwner())
				}
			})
		}
	}
}
