package sessionmanager

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// raceStore lets another writer in right after the manager read a session, the
// gap in which a write of the whole row used to lose that writer's fact.
type raceStore struct {
	*sqlite.Store
	between func()
	// failRead and failOptions make one later read fail, as a busy database does.
	failRead, failOptions error
}

func (s *raceStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if err := s.failRead; err != nil {
		s.failRead = nil
		return domain.SessionRecord{}, false, err
	}
	rec, ok, err := s.Store.GetSession(ctx, id)
	if between := s.between; between != nil {
		s.between = nil
		between()
	}
	return rec, ok, err
}

func newRaceManager(t *testing.T, edit func(*domain.SessionRecord)) (*Manager, *raceStore, domain.SessionID) {
	t.Helper()
	ctx := context.Background()
	at := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	raw := sqlitetest.MustOpen(t)
	if err := raw.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: t.TempDir(), RegisteredAt: at}); err != nil {
		t.Fatal(err)
	}
	rec := domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeTUI,
		CreatedAt: at, UpdatedAt: at, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: at}}
	edit(&rec)
	if rec.AutomationRunID != nil {
		if _, err := raw.CreateAutomation(ctx, domain.Automation{ID: "automation-1", ProjectID: "mer", DisplayName: "Triage", Prompt: "Review",
			Kind: domain.KindWorker, RRuleText: "FREQ=DAILY", Timezone: "UTC", Enabled: true, NextRunAt: at, CreatedAt: at, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := raw.CreateAutomationRun(ctx, domain.AutomationRun{ID: *rec.AutomationRunID, AutomationID: "automation-1", ScheduledFor: at,
			Status: domain.AutomationRunSpawning, CreatedAt: at, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := raw.CreateSession(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	st := &raceStore{Store: raw}
	return &Manager{store: st, clock: func() time.Time { return at.Add(time.Hour) }, logger: slog.New(slog.DiscardHandler)}, st, rec.ID
}

var signalledAt = time.Date(2026, 12, 25, 9, 30, 0, 0, time.UTC)

// signalBetween lands an agent's activity signal in the gap.
func (s *raceStore) signalBetween(t *testing.T, id domain.SessionID) {
	s.between = func() {
		rec, _, err := s.Store.GetSession(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		rec.Activity.State = domain.ActivityActive
		rec.Metadata.LatestUserPrompt, rec.Metadata.LatestUserPromptAt = "typed while starting", signalledAt
		rec.Metadata.AgentSessionID = "reported-native"
		if applied, err := s.UpdateSessionFromActivitySignal(context.Background(), rec, rec.Revision); err != nil || !applied {
			t.Fatalf("activity signal: applied=%v err=%v", applied, err)
		}
	}
}

func TestAutomationStartCompleteKeepsActivityReportedMeanwhile(t *testing.T) {
	runID := domain.AutomationRunID("run-1")
	m, st, id := newRaceManager(t, func(rec *domain.SessionRecord) { rec.AutomationRunID = &runID })
	st.signalBetween(t, id)
	if err := m.markAutomationLaunchCompleted(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.Store.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AutomationLaunchCompleted || got.Activity.State != domain.ActivityActive || got.Metadata.LatestUserPrompt != "typed while starting" {
		t.Fatalf("completed=%v activity=%q prompt=%q", got.AutomationLaunchCompleted, got.Activity.State, got.Metadata.LatestUserPrompt)
	}
}

func TestClearedWorkspaceKeepsActivityReportedMeanwhile(t *testing.T) {
	m, st, id := newRaceManager(t, func(rec *domain.SessionRecord) {
		rec.Metadata.Branch, rec.Metadata.WorkspacePath = "b", "/ws/mer-1"
	})
	st.signalBetween(t, id)
	m.clearProvisionedWorkspace(context.Background(), id, "/ws/mer-1")
	got, _, err := st.Store.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata.WorkspacePath != "" || got.Metadata.LatestUserPrompt != "typed while starting" {
		t.Fatalf("workspace=%q prompt=%q", got.Metadata.WorkspacePath, got.Metadata.LatestUserPrompt)
	}
}
