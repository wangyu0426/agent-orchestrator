package sessionmanager

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

type scheduledQuotaSource struct {
	windows map[workerquota.Target][]workerquota.Window
}

func (s scheduledQuotaSource) Read(_ context.Context, _ []workerquota.Target) (map[workerquota.Target][]workerquota.Window, error) {
	return s.windows, nil
}

func TestScheduledQuotaCodexOnlyNoAGYSpilloverAndStaleFailsSafely(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	codexTarget := workerquota.Target{Harness: domain.HarnessCodex, Model: "gpt-5.4", Effort: "high"}
	agyTarget := workerquota.Target{Harness: domain.HarnessAgy}

	project := domain.ProjectRecord{
		ID:     "demo",
		Config: domain.ProjectConfig{},
	}

	// Case 1: Codex is exhausted, AGY is fresh & available in Fallbacks.
	// Explicit Codex-only (AllowQuotaFallback=false) MUST defer and MUST NOT spill over to AGY!
	m := &Manager{
		clock:  func() time.Time { return now },
		logger: slog.Default(),
		workerQuota: &workerquota.Policy{
			Role:      workerquota.RoleWorker,
			Primary:   &codexTarget,
			Fallbacks: []workerquota.Target{agyTarget},
			Source: scheduledQuotaSource{
				windows: map[workerquota.Target][]workerquota.Window{
					codexTarget: {{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), ResetAt: now.Add(30 * time.Minute), Exhausted: true}},
					agyTarget:   {{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), Exhausted: false}},
				},
			},
		},
	}
	allowFallback := false
	cfg := ports.SpawnConfig{
		ProjectID:          "demo",
		Kind:               domain.KindWorker,
		CreatedBy:          domain.SessionCreatedByAutomation,
		Harness:            domain.HarnessCodex,
		AgentConfig:        ports.AgentConfig{Model: "gpt-5.4", Effort: "high"},
		EffortOverride:     true,
		EnforceWorkerQuota: true,
		AllowQuotaFallback: &allowFallback,
		RequireFreshQuota:  true,
	}
	_, err := m.selectWorkerQuota(context.Background(), &cfg, &project)
	var defErr *workerquota.DeferredError
	if !errors.As(err, &defErr) {
		t.Fatalf("expected DeferredError for exhausted Codex-only route, got %v", err)
	}
	if cfg.Harness != domain.HarnessCodex {
		t.Fatalf("harness mutated to %s, want codex (no AGY spillover)", cfg.Harness)
	}
	if len(defErr.RouteConstraints) != 1 || defErr.RouteConstraints[0].Harness != domain.HarnessCodex {
		t.Fatalf("RouteConstraints = %+v, want only codex", defErr.RouteConstraints)
	}

	// Case 2: Stale quota (ValidUntil < now) with RequireFreshQuota=true MUST fail safely (defer).
	m.workerQuota.Source = scheduledQuotaSource{
		windows: map[workerquota.Target][]workerquota.Window{
			codexTarget: {{ObservedAt: now.Add(-2 * time.Hour), ValidUntil: now.Add(-time.Minute), Exhausted: false}},
		},
	}
	_, err = m.selectWorkerQuota(context.Background(), &cfg, &project)
	if !errors.As(err, &defErr) {
		t.Fatalf("expected DeferredError for stale quota, got %v", err)
	}
	if defErr.Reason != "quota observation is stale or unavailable" {
		t.Fatalf("stale reason = %q, want %q", defErr.Reason, "quota observation is stale or unavailable")
	}
}

func TestScheduledQuotaRejectsMixedFreshAndUnknownWindows(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	fresh := workerquota.Window{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Minute)}
	stale := workerquota.Window{ObservedAt: now.Add(-time.Hour), ValidUntil: now.Add(-time.Minute)}
	for _, windows := range [][]workerquota.Window{nil, {fresh, stale}, {fresh, {}}, {fresh, {ObservedAt: fresh.ObservedAt, ValidUntil: fresh.ValidUntil, ResetAt: now}}} {
		if hasFreshQuotaWindow(windows, now) {
			t.Fatalf("accepted incomplete or stale quota: %+v", windows)
		}
	}
	if !hasFreshQuotaWindow([]workerquota.Window{fresh, fresh}, now) {
		t.Fatal("rejected complete fresh windows")
	}
}
