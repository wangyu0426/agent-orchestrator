package trackerintake

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

type scheduledFakeStore struct {
	*fakeStore
	mu        sync.Mutex
	schedules map[string]domain.TrackerScheduledIntake
}

type scheduledFakeSpawner struct {
	calls []ports.SpawnConfig
	err   error
}

func (f *scheduledFakeSpawner) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	f.calls = append(f.calls, cfg)
	if f.err != nil {
		return domain.Session{}, 0, 0, f.err
	}
	return domain.Session{SessionRecord: domain.SessionRecord{ID: domain.SessionID(string(cfg.ProjectID) + "-1"), ProjectID: cfg.ProjectID, IssueID: cfg.IssueID, Kind: cfg.Kind}}, len(cfg.Prompt), 0, nil
}

type scheduledFakeTracker struct {
	*fakeTracker
	byID map[domain.TrackerID]domain.Issue
}

func (f *scheduledFakeTracker) Get(_ context.Context, id domain.TrackerID) (domain.Issue, error) {
	if issue, ok := f.byID[id]; ok {
		return issue, nil
	}
	return domain.Issue{}, errors.New("issue not found")
}

func newScheduledFakeStore(projects []domain.ProjectRecord, schedules ...domain.TrackerScheduledIntake) *scheduledFakeStore {
	m := make(map[string]domain.TrackerScheduledIntake, len(schedules))
	for _, s := range schedules {
		m[s.ID] = s
	}
	return &scheduledFakeStore{
		fakeStore: &fakeStore{projects: projects},
		schedules: m,
	}
}

func (s *scheduledFakeStore) ListTrackerScheduledIntakes(_ context.Context, projectID string) ([]domain.TrackerScheduledIntake, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.TrackerScheduledIntake
	for _, entry := range s.schedules {
		if projectID == "" || string(entry.ProjectID) == projectID {
			out = append(out, entry)
		}
	}
	return out, nil
}

func (s *scheduledFakeStore) UpdateTrackerScheduledIntakeState(_ context.Context, entry domain.TrackerScheduledIntake) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedules[entry.ID] = entry
	return nil
}

func (s *scheduledFakeStore) getSchedule(id string) domain.TrackerScheduledIntake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.schedules[id]
}

func TestScheduledIntakeNotBeforeGateAndSingleDispatch(t *testing.T) {
	now := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
	notBefore := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC) // 2026-12-02T07:00:00+11:00

	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}
	issue := domain.Issue{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#115"},
		Title:     "Scheduled task",
		State:     domain.IssueOpen,
		Assignees: []string{"owner"},
	}
	sched := domain.TrackerScheduledIntake{
		ID:                 "sched_1",
		ProjectID:          "demo",
		IssueID:            "github:acme/demo#115",
		NotBefore:          notBefore,
		Harness:            domain.HarnessCodex,
		Model:              "gpt-5.4",
		Effort:             "high",
		AllowFallback:      false,
		AssignmentAssignee: "owner",
		StatusReason:       "assignment pending",
		Status:             domain.TrackerScheduledIntakeScheduled,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	other := project
	other.ID = "other"
	st := newScheduledFakeStore([]domain.ProjectRecord{other, project}, sched)
	tracker := &fakeTracker{issues: []domain.Issue{issue}}
	spawner := &fakeSpawner{}
	obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{
		Clock: func() time.Time { return now },
	})

	// Before notBefore: MUST NOT spawn even though issue is open and assigned.
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll before deadline: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("spawned %d times before notBefore, want 0", len(spawner.calls))
	}

	// Simulate daemon restart before deadline: new Observer reading the same durable store.
	obs = New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{
		Clock: func() time.Time { return now },
	})
	now = notBefore.Add(-time.Second)
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll 1s before deadline: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("spawned %d times 1s before notBefore, want 0", len(spawner.calls))
	}

	// A provider may have assigned the issue but lost the acknowledgement.
	now = notBefore
	if err := obs.Poll(context.Background()); err != nil || len(spawner.calls) != 0 {
		t.Fatalf("pending assignment allowed dispatch: calls=%+v err=%v", spawner.calls, err)
	}
	if got := st.getSchedule(sched.ID); got.StatusReason != "assignment pending" {
		t.Fatalf("poll overwrote the recoverable reason: %+v", got)
	}
	sched.AssignmentConfirmed = true
	sched.StatusReason = ""
	if err := st.UpdateTrackerScheduledIntakeState(context.Background(), sched); err != nil {
		t.Fatal(err)
	}

	// At deadline after confirmation: dispatch only from the issuing project.
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll at deadline: %v", err)
	}
	if len(spawner.calls) != 1 {
		t.Fatalf("spawned %d times at deadline, want 1", len(spawner.calls))
	}
	call := spawner.calls[0]
	if !call.EnforceWorkerQuota || !call.RequireFreshQuota || call.AllowQuotaFallback == nil || *call.AllowQuotaFallback {
		t.Fatalf("spawn quota flags = (enforce=%v, fresh=%v, fallback=%v), want (true, true, false)",
			call.EnforceWorkerQuota, call.RequireFreshQuota, call.AllowQuotaFallback)
	}
	if call.ProjectID != "demo" || call.Harness != domain.HarnessCodex || call.AgentConfig.Model != "gpt-5.4" || call.AgentConfig.Effort != "high" {
		t.Fatalf("spawn route = (%s, %s, %s), want (codex, gpt-5.4, high)", call.Harness, call.AgentConfig.Model, call.AgentConfig.Effort)
	}
	gotSched := st.getSchedule("sched_1")
	if gotSched.Status != domain.TrackerScheduledIntakeDispatched || gotSched.SessionID == "" {
		t.Fatalf("schedule after dispatch = %+v, want dispatched with sessionID", gotSched)
	}

	// Subsequent poll after restart with session recorded: MUST NOT dispatch again.
	st.sessions = []domain.SessionRecord{{ID: gotSched.SessionID, IssueID: "github:acme/demo#115"}}
	obs = New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{
		Clock: func() time.Time { return now.Add(time.Minute) },
	})
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after dispatch: %v", err)
	}
	if len(spawner.calls) != 1 {
		t.Fatalf("spawned %d times after dispatch, want 1", len(spawner.calls))
	}
}

func TestScheduledIntakeQuotaDeferralAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}
	issue := domain.Issue{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#116"},
		Title:     "Quota deferred scheduled task",
		State:     domain.IssueOpen,
		Assignees: []string{"owner"},
	}
	sched := domain.TrackerScheduledIntake{
		ID:        "sched_q",
		ProjectID: "demo",
		IssueID:   "github:acme/demo#116",
		NotBefore: now,
		Harness:   domain.HarnessCodex,
		Status:    domain.TrackerScheduledIntakeScheduled,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}

	st := newScheduledFakeStore([]domain.ProjectRecord{project}, sched)
	tracker := &fakeTracker{issues: []domain.Issue{issue}}
	deferredErr := &apierr.Error{
		Kind:    apierr.KindTooManyRequests,
		Code:    "WORKER_QUOTA_DEFERRED",
		Message: "all otherwise-compatible worker routes are quota-exhausted",
		Cause: &workerquota.DeferredError{
			Role:             workerquota.RoleWorker,
			RetryAt:          now.Add(2 * time.Minute),
			Reason:           "codex exhausted",
			RouteConstraints: []workerquota.Target{{Harness: domain.HarnessCodex}},
		},
	}
	spawner := &scheduledFakeSpawner{err: deferredErr}
	obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{
		Clock: func() time.Time { return now },
	})

	// At deadline, quota unavailable -> pending_quota via #110 deferral.
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll quota deferred: %v", err)
	}
	if got := st.getSchedule("sched_q"); got.Status != domain.TrackerScheduledIntakePendingQuota {
		t.Fatalf("status = %s, want pending_quota", got.Status)
	}

	// Before retryAt, #110 suppresses re-spawn.
	now = now.Add(time.Minute)
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll during backoff: %v", err)
	}
	if len(spawner.calls) != 1 {
		t.Fatalf("spawn calls during quota deferral = %d, want 1", len(spawner.calls))
	}

	// After retryAt with quota recovered -> dispatches once.
	now = now.Add(2 * time.Minute)
	spawner.err = nil
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after recovery: %v", err)
	}
	if len(spawner.calls) != 2 {
		t.Fatalf("spawn calls after recovery = %d, want 2", len(spawner.calls))
	}
	if got := st.getSchedule("sched_q"); got.Status != domain.TrackerScheduledIntakeDispatched {
		t.Fatalf("status after recovery = %s, want dispatched", got.Status)
	}
}

func TestScheduledIntakeIssueUnassignedAndClosed(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}
	sched := domain.TrackerScheduledIntake{
		ID:        "sched_u",
		ProjectID: "demo",
		IssueID:   "github:acme/demo#117",
		NotBefore: now,
		Status:    domain.TrackerScheduledIntakeScheduled,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}

	for _, tc := range []struct {
		name       string
		assignee   string
		reason     string
		wantReason string
	}{
		{name: "unassigned", wantReason: "waiting for issue authorization"},
		{name: "assignment pending", assignee: "owner", reason: "assignment pending: repeat the same request", wantReason: "assignment pending: repeat the same request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := sched
			sched.AssignmentAssignee, sched.StatusReason = tc.assignee, tc.reason

			st := newScheduledFakeStore([]domain.ProjectRecord{project}, sched)
			// Issue is open but unassigned -> List(assignee="owner") returns empty; Get returns open.
			tracker := &scheduledFakeTracker{
				fakeTracker: &fakeTracker{issues: nil},
				byID: map[domain.TrackerID]domain.Issue{
					{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#117"}: {
						ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#117"},
						State: domain.IssueOpen,
					},
				},
			}
			spawner := &fakeSpawner{}
			obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{
				Clock: func() time.Time { return now },
			})

			// Unassigned at deadline: time alone is NOT permission -> does NOT spawn.
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatalf("Poll unassigned: %v", err)
			}
			if len(spawner.calls) != 0 {
				t.Fatalf("spawned %d times for unassigned issue, want 0", len(spawner.calls))
			}
			if got := st.getSchedule("sched_u"); got.Status != domain.TrackerScheduledIntakeScheduled || got.StatusReason != tc.wantReason {
				t.Fatalf("schedule unassigned = %+v", got)
			}

			// Issue closed -> schedule transitions to cancelled.
			tracker.byID[domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#117"}] = domain.Issue{
				ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#117"},
				State: domain.IssueDone,
			}
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatalf("Poll closed: %v", err)
			}
			if got := st.getSchedule("sched_u"); got.Status != domain.TrackerScheduledIntakeCancelled || got.StatusReason != "issue closed" {
				t.Fatalf("schedule closed = %+v, want cancelled/issue closed", got)
			}
		})
	}
}

// A terminal schedule remains a durable hold on ordinary tracker intake.
func TestScheduledIntakeCancelledAndDispatchedHoldOrdinaryIntake(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Provider: domain.TrackerProviderGitHub, Assignee: "owner",
		}},
	}
	for _, status := range []domain.TrackerScheduledIntakeStatus{domain.TrackerScheduledIntakeCancelled, domain.TrackerScheduledIntakeDispatched} {
		t.Run(string(status), func(t *testing.T) {
			st := newScheduledFakeStore([]domain.ProjectRecord{project}, domain.TrackerScheduledIntake{
				ID: "hold", ProjectID: "demo", IssueID: "github:acme/demo#117",
				NotBefore: now.Add(time.Hour), Status: status,
			})
			tracker := &fakeTracker{issues: []domain.Issue{{
				ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "Acme/Demo#117"},
				State: domain.IssueOpen, Assignees: []string{"owner"},
			}}}
			spawner := &scheduledFakeSpawner{}
			obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{Clock: func() time.Time { return now }})
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(spawner.calls) != 0 {
				t.Fatal("terminal schedule released ordinary intake")
			}
			now = now.Add(2 * time.Hour)
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(spawner.calls) != 0 {
				t.Fatal("terminal schedule released ordinary intake after deadline")
			}
		})
	}
}

func TestScheduledIntakeRecoversPersistedTerminatedSession(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Provider: domain.TrackerProviderGitHub, Assignee: "owner",
		}},
	}
	st := newScheduledFakeStore([]domain.ProjectRecord{project}, domain.TrackerScheduledIntake{
		ID: "recover", ProjectID: "demo", IssueID: "github:acme/demo#117",
		NotBefore: now.Add(-time.Minute), CreatedAt: now.Add(-time.Hour),
		Status: domain.TrackerScheduledIntakePendingQuota,
	})
	st.sessions = []domain.SessionRecord{{
		ID: "demo-1", ProjectID: "demo", IssueID: "github:Acme/Demo#117",
		CreatedAt: now.Add(-time.Second), IsTerminated: true,
		ClientRequestID:        ScheduledIntakeClientRequestPrefix("recover") + "1",
		ClientRequestCommitted: true,
	}}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#117"},
		State: domain.IssueOpen, Assignees: []string{"owner"},
	}}}
	spawner := &scheduledFakeSpawner{}
	obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{Clock: func() time.Time { return now }})
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(spawner.calls) != 0 {
		t.Fatal("redispatched an already persisted scheduled session")
	}
	got := st.getSchedule("recover")
	if got.Status != domain.TrackerScheduledIntakeDispatched || got.SessionID != "demo-1" {
		t.Fatalf("recovered schedule = %+v", got)
	}
}

func TestScheduledIntakeReconciliationHoldsUncommittedAndHonorsCompletedLaunch(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}

	// Case 1: Terminated uncommitted scheduled attempt (ClientRequestCommitted=false)
	// MUST remain ambiguous and fail closed across restart without dispatching a duplicate worker.
	schedFailed := domain.TrackerScheduledIntake{
		ID:        "sched_failed_seed",
		ProjectID: "demo",
		IssueID:   "github:acme/demo#301",
		NotBefore: now,
		Harness:   domain.HarnessCodex,
		Status:    domain.TrackerScheduledIntakeScheduled,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}
	st := newScheduledFakeStore([]domain.ProjectRecord{project}, schedFailed)
	st.sessions = []domain.SessionRecord{{
		ID:                     "demo-seed-fail",
		ProjectID:              "demo",
		IssueID:                "github:acme/demo#301",
		IsTerminated:           true,
		CreatedAt:              now,
		ClientRequestID:        ScheduledIntakeClientRequestPrefix(schedFailed.ID) + "1",
		ClientRequestCommitted: false,
	}}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#301"},
		Title:     "Terminated uncommitted attempt",
		State:     domain.IssueOpen,
		Assignees: []string{"owner"},
	}}}
	spawner := &scheduledFakeSpawner{}
	obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{Clock: func() time.Time { return now }})
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("Poll terminated uncommitted: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("expected 0 spawns for terminated uncommitted attempt (fail closed), got %d", len(spawner.calls))
	}
	if got := st.getSchedule(schedFailed.ID); got.Status != domain.TrackerScheduledIntakeScheduled || got.StatusReason == "" {
		t.Fatalf("terminated uncommitted schedule = %+v, want scheduled with ambiguous reason", got)
	}
	// Simulate daemon restart: new Observer must still hold the ambiguous attempt and never spawn a duplicate.
	obsRestart := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{Clock: func() time.Time { return now.Add(time.Minute) }})
	if err := obsRestart.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after restart: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("expected 0 spawns after restart on ambiguous attempt, got %d", len(spawner.calls))
	}

	// Case 2: Successful completed session (IsTerminated=true, ClientRequestCommitted=true) reconciles to dispatched
	// without spawning a duplicate.
	schedDone := domain.TrackerScheduledIntake{
		ID:        "sched_completed",
		ProjectID: "demo",
		IssueID:   "github:acme/demo#302",
		NotBefore: now,
		Harness:   domain.HarnessCodex,
		Status:    domain.TrackerScheduledIntakeScheduled,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}
	st2 := newScheduledFakeStore([]domain.ProjectRecord{project}, schedDone)
	st2.sessions = []domain.SessionRecord{{
		ID:                     "demo-done",
		ProjectID:              "demo",
		IssueID:                "github:acme/demo#302",
		IsTerminated:           true,
		CreatedAt:              now,
		ClientRequestID:        ScheduledIntakeClientRequestPrefix(schedDone.ID) + "1",
		ClientRequestCommitted: true,
	}}
	tracker2 := &fakeTracker{issues: []domain.Issue{{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#302"},
		Title:     "Already completed",
		State:     domain.IssueOpen,
		Assignees: []string{"owner"},
	}}}
	spawner2 := &scheduledFakeSpawner{}
	obs2 := New(SingleTrackerResolver{Adapter: tracker2}, st2, spawner2, Config{Clock: func() time.Time { return now }})
	if err := obs2.Poll(context.Background()); err != nil {
		t.Fatalf("Poll completed: %v", err)
	}
	if len(spawner2.calls) != 0 {
		t.Fatalf("expected 0 spawns for completed launch, got %d", len(spawner2.calls))
	}
	if got := st2.getSchedule(schedDone.ID); got.Status != domain.TrackerScheduledIntakeDispatched || got.SessionID != "demo-done" {
		t.Fatalf("reconciled schedule = %+v, want dispatched/demo-done", got)
	}

	// Case 3: Ambiguous uncommitted live session (IsTerminated=false, ClientRequestCommitted=false)
	// MUST fail closed: no duplicate spawn, does not falsely mark dispatched, records operator guidance.
	schedAmbig := domain.TrackerScheduledIntake{
		ID:        "sched_ambiguous",
		ProjectID: "demo",
		IssueID:   "github:acme/demo#303",
		NotBefore: now,
		Harness:   domain.HarnessCodex,
		Status:    domain.TrackerScheduledIntakeScheduled,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}
	st3 := newScheduledFakeStore([]domain.ProjectRecord{project}, schedAmbig)
	st3.sessions = []domain.SessionRecord{{
		ID:                     "demo-ambig",
		ProjectID:              "demo",
		IssueID:                "github:acme/demo#303",
		IsTerminated:           false,
		CreatedAt:              now,
		ClientRequestID:        ScheduledIntakeClientRequestPrefix(schedAmbig.ID) + "1",
		ClientRequestCommitted: false,
	}}
	tracker3 := &fakeTracker{issues: []domain.Issue{{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#303"},
		Title:     "Ambiguous uncommitted launch",
		State:     domain.IssueOpen,
		Assignees: []string{"owner"},
	}}}
	spawner3 := &scheduledFakeSpawner{}
	obs3 := New(SingleTrackerResolver{Adapter: tracker3}, st3, spawner3, Config{Clock: func() time.Time { return now }})
	if err := obs3.Poll(context.Background()); err != nil {
		t.Fatalf("Poll ambiguous: %v", err)
	}
	if len(spawner3.calls) != 0 {
		t.Fatalf("expected 0 spawns on ambiguous launch (fail closed), got %d", len(spawner3.calls))
	}
	if got := st3.getSchedule(schedAmbig.ID); got.Status != domain.TrackerScheduledIntakeScheduled || got.StatusReason == "" {
		t.Fatalf("ambiguous schedule = %+v, want scheduled with operator recovery reason", got)
	}
}

func TestScheduledIntakeAmbiguousHoldSurvivesObserverCleanup(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Provider: domain.TrackerProviderGitHub, Assignee: "owner",
		}},
	}
	sched := domain.TrackerScheduledIntake{
		ID: "sched_ambiguous", ProjectID: "demo", IssueID: "github:acme/demo#115",
		NotBefore: now, Status: domain.TrackerScheduledIntakeScheduled,
	}
	issue := domain.Issue{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#115"},
		State: domain.IssueOpen, Assignees: []string{"owner"},
	}
	for _, tc := range []struct {
		name       string
		state      domain.NormalizedIssueState
		terminated bool
	}{
		{"live unassigned", domain.IssueOpen, false},
		{"terminated unassigned", domain.IssueOpen, true},
		{"terminated closed", domain.IssueDone, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newScheduledFakeStore([]domain.ProjectRecord{project}, sched)
			st.sessions = []domain.SessionRecord{{
				ID: "demo-1", ProjectID: sched.ProjectID, IssueID: sched.IssueID,
				IsTerminated: tc.terminated, ClientRequestID: ScheduledIntakeClientRequestPrefix(sched.ID) + "1",
			}}
			unauthorized := issue
			unauthorized.State = tc.state
			unauthorized.Assignees = nil
			tracker := &scheduledFakeTracker{fakeTracker: &fakeTracker{}, byID: map[domain.TrackerID]domain.Issue{issue.ID: unauthorized}}
			spawner := &scheduledFakeSpawner{}
			poll := func() {
				t.Helper()
				obs := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{Clock: func() time.Time { return now }})
				if err := obs.Poll(context.Background()); err != nil {
					t.Fatal(err)
				}
				got := st.getSchedule(sched.ID)
				if !got.Status.IsActive() || got.SessionID != "demo-1" || !strings.Contains(got.StatusReason, "--reconcile-session demo-1") {
					t.Fatalf("ambiguous hold = %+v", got)
				}
				if len(spawner.calls) != 0 {
					t.Fatalf("spawned %d workers under the hold", len(spawner.calls))
				}
			}
			poll()

			// The schedule retains the hold after restart and session removal,
			// including after the issue is reopened or assigned again.
			st.sessions = nil
			poll()
			tracker.issues = []domain.Issue{issue}
			poll()
		})
	}
}

func TestScheduledIntakeReplacementOwnsCrossProjectHold(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	project := domain.ProjectRecord{
		ID: "original", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Provider: domain.TrackerProviderGitHub, Assignee: "owner",
		}},
	}
	replacement, ordinary := project, project
	replacement.ID, ordinary.ID = "replacement", "ordinary"

	// The old deadline sorts after the new one. Creation and active status
	// determine ownership, independent of the order returned by the store.
	old := domain.TrackerScheduledIntake{
		ID: "old", ProjectID: "original", IssueID: "github:acme/demo#115",
		NotBefore: now.Add(2 * time.Hour), CreatedAt: now.Add(-time.Hour),
		Status: domain.TrackerScheduledIntakeCancelled,
	}
	next := domain.TrackerScheduledIntake{
		ID: "next", ProjectID: "replacement", IssueID: old.IssueID,
		NotBefore: now.Add(time.Hour), CreatedAt: now, Harness: domain.HarnessCodex,
		Status: domain.TrackerScheduledIntakeScheduled,
	}
	st := newScheduledFakeStore([]domain.ProjectRecord{ordinary, project, replacement}, old, next)
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#115"},
		State: domain.IssueOpen, Assignees: []string{"owner"},
	}}}
	spawner := &scheduledFakeSpawner{}
	observer := New(SingleTrackerResolver{Adapter: tracker}, st, spawner, Config{Clock: func() time.Time { return now }})

	if err := observer.Poll(ctx); err != nil || len(spawner.calls) != 0 {
		t.Fatalf("before replacement deadline: calls=%+v err=%v", spawner.calls, err)
	}
	now = next.NotBefore
	if err := observer.Poll(ctx); err != nil || len(spawner.calls) != 1 || spawner.calls[0].ProjectID != "replacement" {
		t.Fatalf("at replacement deadline: calls=%+v err=%v", spawner.calls, err)
	}
	if got := st.getSchedule(next.ID); got.Status != domain.TrackerScheduledIntakeDispatched {
		t.Fatalf("replacement status = %s", got.Status)
	}
	if err := observer.Poll(ctx); err != nil || len(spawner.calls) != 1 {
		t.Fatalf("after replacement dispatch: calls=%+v err=%v", spawner.calls, err)
	}
}
