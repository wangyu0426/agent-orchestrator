package sessionmanager

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

type quotaTestReadiness struct {
	byHarness map[domain.AgentHarness]domain.AgentReadinessSnapshot
}

func (r quotaTestReadiness) EnsureAgentReadiness(_ context.Context, agentID string, _ domain.AgentReadinessPurpose) (domain.AgentReadinessSnapshot, error) {
	if snap, ok := r.byHarness[domain.AgentHarness(agentID)]; ok {
		return snap, nil
	}
	return domain.AgentReadinessSnapshot{
		ID:           agentID,
		Installation: domain.AgentInstallationObservation{State: domain.AgentInstallationInstalled},
	}, nil
}
func (quotaTestReadiness) InvalidateAgentInstallation(string)   {}
func (quotaTestReadiness) InvalidateAgentAuthentication(string) {}
func (quotaTestReadiness) RecheckAgent(string)                  {}

type testQuotaSource struct {
	now     time.Time
	blocked map[domain.AgentHarness]bool
	reads   int
}

func (q *testQuotaSource) Read(_ context.Context, targets []workerquota.Target) (map[workerquota.Target][]workerquota.Window, error) {
	q.reads++
	out := make(map[workerquota.Target][]workerquota.Window)
	for _, target := range targets {
		out[target] = []workerquota.Window{{ObservedAt: q.now, ValidUntil: q.now.Add(time.Hour), Exhausted: q.blocked[target.Harness]}}
	}
	return out, nil
}

func TestWorkerQuotaSpawnPreservesExplicitOverrides(t *testing.T) {
	now := time.Now()
	source := &testQuotaSource{now: now, blocked: map[domain.AgentHarness]bool{domain.HarnessCodex: true}}
	manager := &Manager{clock: func() time.Time { return now }, logger: slog.New(slog.DiscardHandler), agents: fakeAgents{}}
	project := domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessCodex, AgentConfig: domain.AgentConfig{
		Model: "codex-model", Effort: "high", Permissions: domain.PermissionModeDefault,
	}}}
	automatic := ports.SpawnConfig{Kind: domain.KindWorker, ProjectID: "project", IssueID: "github:org/repo#14", CreatedBy: domain.SessionCreatedByAutomation}
	apply := func(cfg ports.SpawnConfig) (ports.SpawnConfig, domain.ProjectConfig, []workerquota.Target, error) {
		settings := project
		record := domain.ProjectRecord{ID: "project", Config: settings}
		remaining, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &record)
		return cfg, record.Config, remaining, err
	}
	if cfg, _, remaining, err := apply(automatic); err != nil || remaining != nil || cfg.Harness != automatic.Harness || cfg.IssueID != automatic.IssueID {
		t.Fatalf("disabled policy changed spawn: %+v, %v, %v", cfg, remaining, err)
	}
	agy := workerquota.Target{Harness: domain.HarnessAgy, Model: "gemini-pro"}
	codexFallback := workerquota.Target{Harness: domain.HarnessCodex, Model: "codex-fallback", Effort: "low"}
	manager.workerQuota = &workerquota.Policy{Fallbacks: []workerquota.Target{agy, codexFallback, agy}, Source: source}
	explicit := automatic
	explicit.AgentConfig.Model = "chosen-model"
	if cfg, _, remaining, err := apply(explicit); err != nil || remaining != nil || cfg.AgentConfig.Model != "chosen-model" || source.reads != 0 {
		t.Fatalf("override was routed: %+v, %v, %v", cfg, remaining, err)
	}
	cfg, settings, remaining, err := apply(automatic)
	if err != nil || !slices.Equal(remaining, []workerquota.Target{codexFallback}) || cfg.Harness != domain.HarnessAgy || cfg.AgentConfig.Model != "gemini-pro" ||
		cfg.IssueID != automatic.IssueID || settings.Worker.AgentConfig.Permissions != domain.PermissionModeDefault ||
		settings.Worker.AgentConfig.Effort != "" {
		t.Fatalf("incorrect fallback: %+v, %+v, %v, %v", cfg, settings.Worker, remaining, err)
	}
	source.blocked[domain.HarnessAgy] = true
	if _, _, remaining, err := apply(automatic); remaining != nil || !errors.Is(err, workerquota.ErrDeferred) {
		t.Fatalf("all exhausted = %v, %v", remaining, err)
	} else {
		var deferred *workerquota.DeferredError
		if !errors.As(err, &deferred) || deferred.Role != workerquota.RoleWorker || len(deferred.RouteConstraints) != 3 ||
			!deferred.RetryAt.Equal(now.Add(time.Hour)) || !deferred.ObservedAt.Equal(now) {
			t.Fatalf("deferred admission evidence = %+v, want role, routes, observation and reset hint", deferred)
		}
	}
	delete(source.blocked, domain.HarnessCodex)
	if cfg, _, remaining, err := apply(automatic); err != nil || !slices.Equal(remaining, []workerquota.Target{agy, codexFallback}) || cfg.Harness != "" {
		t.Fatalf("primary not restored: %+v, %v, %v", cfg, remaining, err)
	}
}

func TestWorkerAdmissionReserveUsesEligibleFallbackAndReportsReservedDeferral(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	shortFloor, weeklyFloor := 20.0, 35.0
	codex := workerquota.Target{Harness: domain.HarnessCodex, Model: "codex-model"}
	agy := workerquota.Target{Harness: domain.HarnessAgy, Model: "agy-model", Mode: domain.SessionModeTUI}
	fresh := func(id string, remaining, floor float64, reset time.Time) workerquota.Window {
		return workerquota.Window{
			BucketID: id, ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(24 * time.Hour), ResetAt: reset,
			Remaining: remaining, RemainingKnown: true, ReserveFloor: floor, HasReserveFloor: true,
		}
	}
	source := staticQuotaWindows{
		codex: {
			fresh("session", 20, shortFloor, now.Add(5*time.Hour)),
			fresh("weekly", 80, weeklyFloor, now.Add(7*24*time.Hour)),
		},
		agy: {{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour)}},
	}
	manager := &Manager{
		clock: func() time.Time { return now }, logger: slog.New(slog.DiscardHandler),
		agents: fakeAgents{}, agentReadiness: quotaTestReadiness{},
		workerQuota: &workerquota.Policy{Role: workerquota.RoleWorker, Fallbacks: []workerquota.Target{agy}, Source: source},
	}
	project := domain.ProjectRecord{ID: "project", Config: domain.ProjectConfig{Worker: domain.RoleOverride{
		Harness: codex.Harness, AgentConfig: domain.AgentConfig{Model: codex.Model},
	}}}

	// Ordinary tracker admission shares the same route policy and can use an
	// authorized fallback whose own quota evidence is eligible.
	ordinary := ports.SpawnConfig{ProjectID: "project", Kind: domain.KindWorker, CreatedBy: domain.SessionCreatedByAutomation}
	if _, err := manager.selectWorkerQuotaTarget(t.Context(), &ordinary, &project); err != nil ||
		ordinary.Harness != agy.Harness || ordinary.AgentConfig.Model != agy.Model {
		t.Fatalf("ordinary admission = %+v, want authorized AGY fallback; err=%v", ordinary, err)
	}

	// Scheduled intake can explicitly prohibit fallbacks; then a fresh reserve
	// restriction is durable quota_reserved evidence rather than exhaustion.
	allowFallback := false
	scheduled := ports.SpawnConfig{
		ProjectID: "project", Kind: domain.KindWorker, CreatedBy: domain.SessionCreatedByAutomation,
		Harness: codex.Harness, AgentConfig: ports.AgentConfig{Model: codex.Model},
		EnforceWorkerQuota: true, AllowQuotaFallback: &allowFallback, RequireFreshQuota: true,
	}
	_, err := manager.selectWorkerQuotaTarget(t.Context(), &scheduled, &project)
	var deferred *workerquota.DeferredError
	if !errors.As(err, &deferred) || deferred.Decision != workerquota.DecisionQuotaReserved ||
		deferred.Reason != "no otherwise-compatible worker route is admissible; at least one route is at or below its configured quota reserve floor" ||
		len(deferred.RouteConstraints) != 1 || deferred.RouteConstraints[0] != codex {
		t.Fatalf("scheduled deferral = %+v, err=%v", deferred, err)
	}
	if !deferred.RetryAt.Equal(now.Add(5*time.Hour)) || deferred.Windows[codex][0].Decision != workerquota.DecisionQuotaReserved ||
		deferred.Windows[codex][1].Decision != workerquota.DecisionAllowed {
		t.Fatalf("scheduled deferral evidence = %+v, want 5h blocker and reset hint", deferred)
	}

	// If one of the fallback's own shared windows is at its floor, it is also
	// excluded even though the primary is already restricted.
	agyFloor := 10.0
	source[agy] = []workerquota.Window{
		{BucketID: "provider-window", ObservedAt: now, ValidUntil: now.Add(time.Hour), Remaining: 10, RemainingKnown: true, ReserveFloor: agyFloor, HasReserveFloor: true},
		{BucketID: "weekly", ObservedAt: now, ValidUntil: now.Add(time.Hour), Remaining: 80, RemainingKnown: true, ReserveFloor: weeklyFloor, HasReserveFloor: true},
	}
	project.Config.Worker.AgentConfig.Model = codex.Model
	ordinary = ports.SpawnConfig{ProjectID: "project", Kind: domain.KindWorker, CreatedBy: domain.SessionCreatedByAutomation}
	_, err = manager.selectWorkerQuotaTarget(t.Context(), &ordinary, &project)
	var allReserved *workerquota.DeferredError
	if !errors.As(err, &allReserved) || allReserved.Decision != workerquota.DecisionQuotaReserved || ordinary.Harness != "" {
		t.Fatalf("all routes at reserve floors = cfg=%+v deferral=%+v err=%v", ordinary, deferred, err)
	}

	// A reserved route remains distinguishable when another configured route
	// cannot be admitted because its own reserve evidence is unavailable.
	source[agy] = []workerquota.Window{{
		BucketID: "provider-window", ReserveFloor: agyFloor, HasReserveFloor: true,
	}}
	ordinary = ports.SpawnConfig{ProjectID: "project", Kind: domain.KindWorker, CreatedBy: domain.SessionCreatedByAutomation}
	_, err = manager.selectWorkerQuotaTarget(t.Context(), &ordinary, &project)
	var mixed *workerquota.DeferredError
	if !errors.As(err, &mixed) || mixed.Decision != workerquota.DecisionQuotaReserved ||
		mixed.Windows[agy][0].Decision != workerquota.DecisionEvidenceUnknown ||
		mixed.Reason != "no otherwise-compatible worker route is admissible; at least one route is at or below its configured quota reserve floor" {
		t.Fatalf("mixed reserve and unknown routes = deferral=%+v err=%v", mixed, err)
	}
}

func TestWorkerQuotaDoesNotDeferForExhaustionWhenFallbackIsUnready(t *testing.T) {
	now := time.Now()
	source := &testQuotaSource{now: now, blocked: map[domain.AgentHarness]bool{domain.HarnessCodex: true}}
	readiness := quotaTestReadiness{byHarness: map[domain.AgentHarness]domain.AgentReadinessSnapshot{
		domain.HarnessAgy: {
			ID:             string(domain.HarnessAgy),
			Installation:   domain.AgentInstallationObservation{State: domain.AgentInstallationInstalled},
			Authentication: domain.AgentAuthenticationObservation{State: domain.AgentAuthenticationUnauthorized, Freshness: domain.AgentReadinessFresh},
		},
	}}
	manager := &Manager{
		workerQuota: &workerquota.Policy{
			Fallbacks: []workerquota.Target{{Harness: domain.HarnessAgy, Model: "gemini-pro"}},
			Source:    source,
		},
		clock: func() time.Time { return now }, logger: slog.New(slog.DiscardHandler),
		agents: fakeAgents{}, agentReadiness: readiness,
		chat: &taskNamingLauncher{err: ports.ErrChatAuthRequired}, defaults: fixedSessionModeDefaults(domain.SessionModeChat),
	}
	cfg := ports.SpawnConfig{Kind: domain.KindWorker, ProjectID: "project", CreatedBy: domain.SessionCreatedByAutomation}
	project := domain.ProjectRecord{ID: "project", Config: domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessCodex}}}
	_, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &project)
	if !errors.Is(err, workerquota.ErrNoReadyRoute) {
		t.Fatalf("mixed exhausted and unauthorized routes = %v, want ErrNoReadyRoute", err)
	}
	if errors.Is(err, workerquota.ErrDeferred) {
		t.Fatalf("unauthorized fallback was misclassified as quota deferral: %v", err)
	}
}

type quotaEvidenceStore struct {
	Store
	failures []workerquota.Failure
}

func (s quotaEvidenceStore) WorkerQuotaFailures(context.Context, time.Time) ([]workerquota.Failure, error) {
	return s.failures, nil
}

func TestWorkerQuotaOmittedModelUsesResolvedNativeEvidence(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Minute)
	codexModel := "codex-concrete-default"
	computerLogin := true
	fallback := workerquota.Target{Harness: domain.HarnessAgy, Model: "gemini"}
	policy := &workerquota.Policy{
		Fallbacks:     []workerquota.Target{fallback},
		ComputerLogin: func(context.Context, domain.AgentHarness) bool { return computerLogin },
		DiscoverDefaultModel: func(_ context.Context, project domain.ProjectRecord, harness domain.AgentHarness) string {
			if project.ID != "project" || harness != domain.HarnessCodex {
				t.Fatalf("default discovery has wrong scope: %s/%s", project.ID, harness)
			}
			return codexModel
		},
	}
	manager := &Manager{
		workerQuota: policy, clock: func() time.Time { return now }, logger: slog.New(slog.DiscardHandler), agents: fakeAgents{},
		store: quotaEvidenceStore{failures: []workerquota.Failure{{
			Target: workerquota.Target{Harness: domain.HarnessCodex, Model: codexModel},
			At:     now.Add(-time.Minute), ResetAt: reset, Scope: "computer login",
		}}},
	}
	selectRoute := func(wantHarness domain.AgentHarness, wantModel string) {
		t.Helper()
		cfg := ports.SpawnConfig{Kind: domain.KindWorker, ProjectID: "project", CreatedBy: domain.SessionCreatedByAutomation}
		project := domain.ProjectRecord{ID: "project", Config: domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessCodex}}}
		if remaining, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &project); err != nil || remaining == nil {
			t.Fatalf("admission: remaining=%v err=%v", remaining, err)
		}
		harness := effectiveHarness(cfg.Harness, cfg.Kind, project.Config)
		if harness != wantHarness || cfg.AgentConfig.Model != wantModel {
			t.Fatalf("selected harness/model %s/%q, want %s/%q", harness, cfg.AgentConfig.Model, wantHarness, wantModel)
		}
	}

	selectRoute(domain.HarnessAgy, fallback.Model)
	computerLogin = false
	selectRoute(domain.HarnessCodex, codexModel)
	computerLogin = true
	codexModel = ""
	selectRoute(domain.HarnessCodex, "")
	codexModel = "different-default"
	selectRoute(domain.HarnessCodex, codexModel)
	codexModel = "codex-concrete-default"
	now = reset
	selectRoute(domain.HarnessCodex, codexModel)
}

func TestWorkerQuotaGlobalRoutesUnavailableDoNotLaunchProjectProvider(t *testing.T) {
	manager := &Manager{
		workerQuota: &workerquota.Policy{
			Primary:   &workerquota.Target{Harness: domain.HarnessAgy},
			Fallbacks: []workerquota.Target{{Harness: domain.HarnessClaudeCode}},
		},
		clock: time.Now, logger: slog.New(slog.DiscardHandler),
		agents: testAgentRegistry{domain.HarnessCodex: fakeAgent{}},
	}
	cfg := ports.SpawnConfig{Kind: domain.KindWorker, ProjectID: "project", CreatedBy: domain.SessionCreatedByAutomation}
	project := domain.ProjectRecord{ID: string(cfg.ProjectID), Config: domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessCodex}}}
	remaining, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &project)
	if !errors.Is(err, workerquota.ErrNoReadyRoute) || remaining != nil {
		t.Fatalf("expected no launchable policy route, got remaining=%v err=%v", remaining, err)
	}
	if cfg.Harness != "" || project.Config.Worker.Harness != domain.HarnessCodex {
		t.Fatalf("failed admission changed spawn config: %+v, %+v", cfg, project.Config.Worker)
	}
}

func TestWorkerQuotaExplicitModeOverrideAndReadinessIsolation(t *testing.T) {
	now := time.Now()
	source := &testQuotaSource{now: now, blocked: map[domain.AgentHarness]bool{domain.HarnessCodex: true}}
	project := domain.ProjectRecord{
		ID:     "project",
		Config: domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessCodex}},
	}
	readiness := quotaTestReadiness{byHarness: map[domain.AgentHarness]domain.AgentReadinessSnapshot{
		domain.HarnessAgy: {
			ID:           string(domain.HarnessAgy),
			Installation: domain.AgentInstallationObservation{State: domain.AgentInstallationInstalled},
			// Even if readiness reports unauthorized for ACP, AGY TUI does not require ACP auth.
			Authentication: domain.AgentAuthenticationObservation{State: domain.AgentAuthenticationUnauthorized, Freshness: domain.AgentReadinessFresh},
		},
	}}
	launcher := &taskNamingLauncher{err: ports.ErrChatAuthRequired}
	manager := &Manager{
		workerQuota: &workerquota.Policy{
			Fallbacks: []workerquota.Target{{Harness: domain.HarnessAgy, Model: "gemini-4-hydrogen-low", Mode: domain.SessionModeTUI}},
			Source:    source,
		},
		clock:          func() time.Time { return now },
		logger:         slog.New(slog.DiscardHandler),
		agents:         fakeAgents{},
		chat:           launcher,
		defaults:       fixedSessionModeDefaults(domain.SessionModeChat),
		agentReadiness: readiness,
	}

	// Explicit spawn interface override is not overridden by worker quota routing.
	explicitMode := ports.SpawnConfig{
		Kind:          domain.KindWorker,
		ProjectID:     "project",
		CreatedBy:     domain.SessionCreatedByAutomation,
		RequestedMode: domain.SessionModeChat,
	}
	if remaining, err := manager.selectWorkerQuotaTarget(t.Context(), &explicitMode, &project); err != nil || remaining != nil || explicitMode.Harness != "" || explicitMode.RequestedMode != domain.SessionModeChat {
		t.Fatalf("explicit interface override was routed: cfg=%+v remaining=%v err=%v", explicitMode, remaining, err)
	}

	// Automated worker with exhausted Codex selects AGY TUI without running PreflightChat.
	automatic := ports.SpawnConfig{
		Kind:      domain.KindWorker,
		ProjectID: "project",
		CreatedBy: domain.SessionCreatedByAutomation,
	}
	remaining, err := manager.selectWorkerQuotaTarget(t.Context(), &automatic, &project)
	if err != nil || remaining == nil {
		t.Fatalf("selectWorkerQuotaTarget = remaining=%v err=%v", remaining, err)
	}
	if automatic.Harness != domain.HarnessAgy || automatic.AgentConfig.Model != "gemini-4-hydrogen-low" || automatic.RequestedMode != domain.SessionModeTUI {
		t.Fatalf("propagated route = %+v, want agy/gemini-4-hydrogen-low/tui", automatic)
	}
	if len(launcher.preflighted) != 0 {
		t.Fatalf("TUI route ran PreflightChat: %v", launcher.preflighted)
	}

	// Same route without mode preserves daemon default (Chat) and checks Chat preflight.
	omittedModePolicy := &workerquota.Policy{
		Fallbacks: []workerquota.Target{{Harness: domain.HarnessAgy, Model: "gemini-4-hydrogen-low"}},
		Source:    source,
	}
	manager.workerQuota = omittedModePolicy
	readiness.byHarness[domain.HarnessAgy] = domain.AgentReadinessSnapshot{
		ID:           string(domain.HarnessAgy),
		Installation: domain.AgentInstallationObservation{State: domain.AgentInstallationInstalled},
	}
	launcher.preflightErr = nil
	automatic = ports.SpawnConfig{Kind: domain.KindWorker, ProjectID: "project", CreatedBy: domain.SessionCreatedByAutomation}
	if _, err := manager.selectWorkerQuotaTarget(t.Context(), &automatic, &project); err != nil {
		t.Fatalf("omitted mode route failed: %v", err)
	}
	if automatic.RequestedMode != "" {
		t.Fatalf("omitted mode set RequestedMode = %q, want empty (daemon default applies)", automatic.RequestedMode)
	}

	// Incompatible mode on route (e.g. unreal-agent with tui) is rejected predictably.
	manager.workerQuota = &workerquota.Policy{
		Primary:   &workerquota.Target{Harness: domain.HarnessUnreal, Mode: domain.SessionModeTUI},
		Fallbacks: []workerquota.Target{{Harness: domain.HarnessAider, Mode: domain.SessionModeChat}},
	}
	automatic = ports.SpawnConfig{Kind: domain.KindWorker, ProjectID: "project", CreatedBy: domain.SessionCreatedByAutomation}
	if _, err := manager.selectWorkerQuotaTarget(t.Context(), &automatic, &project); !errors.Is(err, workerquota.ErrNoReadyRoute) {
		t.Fatalf("incompatible routes error = %v, want ErrNoReadyRoute", err)
	}
}

func TestWorkerQuotaLastResortOnlyWhenAgyAndCodexConfirmedExhausted(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	codex := workerquota.Target{Harness: domain.HarnessCodex, Model: "codex-model"}
	agy := workerquota.Target{Harness: domain.HarnessAgy, Model: "agy-model", Mode: domain.SessionModeTUI}
	free := workerquota.Target{Harness: domain.HarnessOpenCode, Model: "opencode/test-flash-free"}
	window := func(exhausted bool) []workerquota.Window {
		return []workerquota.Window{{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), ResetAt: now.Add(time.Hour), Exhausted: exhausted}}
	}
	lr, err := workerquota.NewLastResort([]workerquota.Target{free}, []string{"project"})
	if err != nil {
		t.Fatal(err)
	}
	source := staticQuotaWindows{codex: window(true), agy: window(true)}
	manager := &Manager{
		clock: func() time.Time { return now }, logger: slog.New(slog.DiscardHandler),
		agents: fakeAgents{}, agentReadiness: quotaTestReadiness{},
		workerQuota: &workerquota.Policy{Role: workerquota.RoleWorker, Fallbacks: []workerquota.Target{agy}, Source: source, LastResort: lr},
	}
	project := func() domain.ProjectRecord {
		return domain.ProjectRecord{ID: "project", Config: domain.ProjectConfig{Worker: domain.RoleOverride{
			Harness: codex.Harness, AgentConfig: domain.AgentConfig{Model: codex.Model},
		}}}
	}
	spawn := func() ports.SpawnConfig {
		return ports.SpawnConfig{ProjectID: "project", Kind: domain.KindWorker, CreatedBy: domain.SessionCreatedByAutomation}
	}

	// Both exhausted: free route selected.
	cfg, p := spawn(), project()
	if _, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p); err != nil ||
		cfg.Harness != free.Harness || cfg.AgentConfig.Model != free.Model {
		t.Fatalf("both exhausted: cfg=%+v err=%v, want free route", cfg, err)
	}

	// Cooldown on the only free route defers normally.
	lr.Cooldowns.Block(free, now.Add(time.Hour), now)
	cfg, p = spawn(), project()
	_, err = manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p)
	var deferred *workerquota.DeferredError
	if !errors.As(err, &deferred) || cfg.Harness != "" {
		t.Fatalf("cooled-down free route: cfg=%+v err=%v, want deferral", cfg, err)
	}
	lr.Cooldowns = workerquota.NewRouteCooldowns()

	// Unopted project defers.
	cfg, p = spawn(), project()
	cfg.ProjectID, p.ID = "other", "other"
	if _, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p); !errors.As(err, &deferred) || cfg.Harness == free.Harness {
		t.Fatalf("unopted project: cfg=%+v err=%v", cfg, err)
	}

	// Either pool recovering, or unknown evidence, never selects the free route.
	for name, w := range map[string][]workerquota.Window{
		"agy recovered": window(false),
		"agy unknown":   nil,
	} {
		source[agy] = w
		cfg, p = spawn(), project()
		_, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p)
		if cfg.Harness == free.Harness {
			t.Fatalf("%s: free route selected, err=%v", name, err)
		}
	}
	source[agy] = window(true)
	source[codex] = window(false)
	cfg, p = spawn(), project()
	_, _ = manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p)
	if cfg.Harness == free.Harness {
		t.Fatal("codex recovered: free route selected")
	}

	// A route with an exhausted window plus a reserve-blocked window is not
	// confirmed exhausted and keeps the gate closed.
	source[codex] = []workerquota.Window{
		{BucketID: "a", ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), ResetAt: now.Add(time.Hour), Exhausted: true},
		{BucketID: "b", ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), Remaining: 1, RemainingKnown: true, ReserveFloor: 10, HasReserveFloor: true},
	}
	cfg, p = spawn(), project()
	_, _ = manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p)
	if cfg.Harness == free.Harness {
		t.Fatal("reserve-floor block opened the last-resort gate")
	}

	// An exhausted but unready (unauthenticated) route keeps the gate closed.
	source[codex] = window(true)
	manager.agentReadiness = quotaTestReadiness{byHarness: map[domain.AgentHarness]domain.AgentReadinessSnapshot{
		codex.Harness: {
			ID: string(codex.Harness), Installation: domain.AgentInstallationObservation{State: domain.AgentInstallationInstalled},
			Authentication: domain.AgentAuthenticationObservation{State: domain.AgentAuthenticationUnauthorized, Freshness: domain.AgentReadinessFresh},
		},
	}}
	cfg, p = spawn(), project()
	_, _ = manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p)
	if cfg.Harness == free.Harness {
		t.Fatal("unready exhausted route opened the last-resort gate")
	}
	manager.agentReadiness = quotaTestReadiness{}

	// Without LastResort configured, default routing defers as before.
	source[codex] = window(true)
	manager.workerQuota.LastResort = nil
	cfg, p = spawn(), project()
	if _, err := manager.selectWorkerQuotaTarget(t.Context(), &cfg, &p); !errors.As(err, &deferred) {
		t.Fatalf("default routing: err=%v, want deferral", err)
	}
}
