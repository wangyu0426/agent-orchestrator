package sessionmanager

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacity"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// capacityManager returns a Manager whose gate counts the fake store's live
// worker sessions, the same durable-fact rule the daemon uses.
func capacityManager(t *testing.T, limits capacity.Limits) (*Manager, *fakeStore) {
	t.Helper()
	m, st, _, _ := newManager()
	var mu sync.Mutex
	usage := func(context.Context) (capacity.Usage, error) {
		mu.Lock()
		defer mu.Unlock()
		recs, _ := st.ListAllSessions(context.Background())
		u := capacity.Usage{ProjectWorkers: map[string]int{}}
		for _, r := range recs {
			if r.Kind == domain.KindWorker && !r.IsTerminated && !r.IsTaskPreparation {
				u.Workers++
				u.ProjectWorkers[string(r.ProjectID)]++
			}
		}
		return u, nil
	}
	m.capacity = capacity.New(limits, usage, nil)
	return m, st
}

func TestSpawnEnforcesWorkerCapForAutomaticAndManualLaunches(t *testing.T) {
	m, _ := capacityManager(t, capacity.Limits{Workers: 2})
	spawn := func(cfg ports.SpawnConfig) error {
		cfg.ProjectID, cfg.Kind = "mer", domain.KindWorker
		_, _, _, err := m.Spawn(context.Background(), cfg)
		return err
	}
	if err := spawn(ports.SpawnConfig{CreatedBy: domain.SessionCreatedByAutomation}); err != nil {
		t.Fatal(err)
	}
	if err := spawn(ports.SpawnConfig{}); err != nil { // manual
		t.Fatal(err)
	}
	for name, cfg := range map[string]ports.SpawnConfig{
		"automatic": {CreatedBy: domain.SessionCreatedByAutomation},
		"manual":    {},
	} {
		err := spawn(cfg)
		var full *capacity.FullError
		if !errors.As(err, &full) || full.Scope != capacity.ScopeGlobal {
			t.Fatalf("%s spawn at the cap must be refused with a capacity error, got %v", name, err)
		}
	}
	// Explicit override is the only way past the cap, and is recorded.
	if err := spawn(ports.SpawnConfig{CapacityOverride: true}); err != nil {
		t.Fatalf("explicit override: %v", err)
	}
}

func TestSpawnProjectCapAndOrchestratorsAreNotCounted(t *testing.T) {
	m, st := capacityManager(t, capacity.Limits{ProjectWorkers: 1})
	st.projects["other"] = domain.ProjectRecord{ID: "other", Config: testRoleAgents()}
	ctx := context.Background()
	if _, _, _, err := m.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker}); !errors.Is(err, capacity.ErrFull) {
		t.Fatalf("second worker in the project: %v", err)
	}
	if _, _, _, err := m.Spawn(ctx, ports.SpawnConfig{ProjectID: "other", Kind: domain.KindWorker}); err != nil {
		t.Fatalf("another project has its own cap: %v", err)
	}
	if _, _, _, err := m.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindOrchestrator}); err != nil {
		t.Fatalf("orchestrators are outside the worker cap: %v", err)
	}
}

func TestSpawnFailureReleasesItsSlot(t *testing.T) {
	m, st := capacityManager(t, capacity.Limits{Workers: 1})
	st.projects["noagent"] = domain.ProjectRecord{ID: "noagent"} // no harness: fails after admission
	if _, _, _, err := m.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "noagent", Kind: domain.KindWorker}); !errors.Is(err, ErrMissingHarness) {
		t.Fatalf("want ErrMissingHarness after admission, got %v", err)
	}
	if _, _, _, err := m.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker}); err != nil {
		t.Fatalf("slot leaked by failed spawn: %v", err)
	}
}

// runLookupStore adds the durable automation-run lookup the real store has.
type runLookupStore struct{ *fakeStore }

func (s runLookupStore) GetSessionByAutomationRunID(_ context.Context, id domain.AutomationRunID) (domain.SessionRecord, bool, error) {
	for _, r := range s.sessions {
		if r.AutomationRunID != nil && *r.AutomationRunID == id {
			return r, true, nil
		}
	}
	return domain.SessionRecord{}, false, nil
}

func TestSpawnRetryOfCompletedAutomationRunAdoptsSessionAtCap(t *testing.T) {
	m, st := capacityManager(t, capacity.Limits{Workers: 1})
	m.store = runLookupStore{st}
	run := domain.AutomationRunID("run-1")
	cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, CreatedBy: domain.SessionCreatedByAutomation, AutomationRunID: &run}
	first, _, _, err := m.Spawn(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Mark the launch complete, as the final lifecycle commit does.
	rec := st.sessions[first.ID]
	rec.AutomationLaunchCompleted = true
	st.sessions[first.ID] = rec

	got, _, _, err := m.Spawn(context.Background(), cfg) // cap is now full
	if err != nil || got.ID != first.ID {
		t.Fatalf("retry must adopt %s despite the full cap, got %v err=%v", first.ID, got.ID, err)
	}
	other := domain.AutomationRunID("run-2")
	cfg.AutomationRunID = &other
	if _, _, _, err := m.Spawn(context.Background(), cfg); !errors.Is(err, capacity.ErrFull) {
		t.Fatalf("a different run still needs a slot: %v", err)
	}
}

// probeWorkspace reports the gate's in-flight reservations at the moment the
// workspace is being provisioned, i.e. after the session row is countable.
type probeWorkspace struct {
	*fakeWorkspace
	probe func()
}

func (w probeWorkspace) Create(ctx context.Context, cfg ports.WorkspaceConfig) (ports.WorkspaceInfo, error) {
	w.probe()
	return w.fakeWorkspace.Create(ctx, cfg)
}

func TestSpawnDoesNotDoubleCountLaunchOnceRowIsVisible(t *testing.T) {
	m, _ := capacityManager(t, capacity.Limits{Workers: 2})
	var pending = -1
	var second error
	m.workspace = probeWorkspace{fakeWorkspace: &fakeWorkspace{}, probe: func() {
		pending = m.capacity.Snapshot(context.Background()).Pending
		// One spawn is provisioning; with cap 2 a concurrent one must fit.
		if r, err := m.capacity.Reserve(context.Background(), capacity.Request{Role: capacity.RoleWorker, ProjectID: "mer"}); err != nil {
			second = err
		} else {
			r.Release()
		}
	}}
	if _, _, _, err := m.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker}); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || second != nil {
		t.Fatalf("launch counted twice while provisioning: pending=%d concurrent reserve=%v", pending, second)
	}
}

// promoteProbeStore runs probe just before a claimed preparation is promoted,
// the window in which the row is still excluded from resident usage.
type promoteProbeStore struct {
	*fakeStore
	probe func()
}

func (s promoteProbeStore) PromoteTaskPreparation(ctx context.Context, id domain.SessionID, rec domain.SessionRecord) (bool, error) {
	s.probe()
	return s.fakeStore.PromoteTaskPreparation(ctx, id, rec)
}

func TestPreparedSpawnKeepsReservationUntilPromotion(t *testing.T) {
	m, st := capacityManager(t, capacity.Limits{Workers: 1})
	m.runBackground = func(work func()) { work() }
	project := st.projects["mer"]
	token, err := m.PrepareTaskWorkspace(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	var concurrent error
	m.store = promoteProbeStore{fakeStore: st, probe: func() {
		// The prepared row is not counted yet; only the held reservation
		// stops a concurrent start from taking the single slot.
		if r, err := m.capacity.Reserve(context.Background(), capacity.Request{Role: capacity.RoleWorker, ProjectID: "mer"}); err != nil {
			concurrent = err
		} else {
			r.Release()
		}
	}}
	if _, _, _, err := m.Spawn(context.Background(), ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, TaskPreparation: token}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(concurrent, capacity.ErrFull) {
		t.Fatalf("concurrent start during promotion must be refused, got %v", concurrent)
	}
	if s := m.capacity.Snapshot(context.Background()); s.Pending != 0 || s.Usage.Workers != 1 {
		t.Fatalf("after promotion: pending=%d counted=%d, want 0 and 1", s.Pending, s.Usage.Workers)
	}
}
