package workerquota

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestWorkerQuotaPriorityAndRecovery(t *testing.T) {
	now := time.Now()
	primary := Target{Harness: domain.HarnessCodex, Model: "primary", Effort: "high"}
	fallback := Target{Harness: domain.HarnessAgy, Model: "fallback"}
	blocked := Window{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), ResetAt: now.Add(time.Minute), Exhausted: true}
	stale := blocked
	stale.ValidUntil = now
	for _, tc := range []struct {
		name    string
		windows map[Target][]Window
		at      time.Time
		want    Target
	}{
		{"primary available", map[Target][]Window{primary: {{ObservedAt: now}}}, now, primary},
		{"unknown", nil, now, primary},
		{"fallback", map[Target][]Window{primary: {{}, blocked}}, now, fallback},
		{"both exhausted", map[Target][]Window{primary: {blocked}, fallback: {blocked}}, now, Target{}},
		{"primary recovered", map[Target][]Window{primary: {blocked}}, blocked.ResetAt, primary},
		{"stale", map[Target][]Window{primary: {stale}}, now, primary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Select([]Target{primary, fallback}, tc.windows, tc.at)
			if got != tc.want || ok != (tc.want != Target{}) {
				t.Fatalf("selected %#v, %v, want %#v", got, ok, tc.want)
			}
		})
	}
}

func TestWorkerQuotaReserveFloorsRequireEveryFreshConfiguredWindow(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	floor5h, floorWeekly := 20.0, 35.0
	fresh := func(id string, remaining, floor float64) Window {
		return Window{
			BucketID: id, ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour),
			Remaining: remaining, RemainingKnown: true, ReserveFloor: floor, HasReserveFloor: true,
		}
	}
	tests := []struct {
		name    string
		windows []Window
		want    Decision
	}{
		{name: "5h independently reserved", windows: []Window{fresh("5h", 20, floor5h), fresh("weekly", 80, floorWeekly)}, want: DecisionQuotaReserved},
		{name: "weekly independently reserved", windows: []Window{fresh("5h", 80, floor5h), fresh("weekly", 35, floorWeekly)}, want: DecisionQuotaReserved},
		{name: "both reserved", windows: []Window{fresh("5h", 10, floor5h), fresh("weekly", 30, floorWeekly)}, want: DecisionQuotaReserved},
		{name: "all floors passed", windows: []Window{fresh("5h", 21, floor5h), fresh("weekly", 36, floorWeekly)}, want: DecisionAllowed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := Assess(test.windows, now, false)
			if got.Decision != test.want {
				t.Fatalf("decision = %q, want %q", got.Decision, test.want)
			}
		})
	}

	// A fresh reset for one bucket does not change the other bucket's evidence.
	shortResetFresh := []Window{fresh("5h", 75, floor5h), fresh("weekly", 30, floorWeekly)}
	if got := Assess(shortResetFresh, now, false); got.Decision != DecisionQuotaReserved || got.Windows[1].Decision != DecisionQuotaReserved {
		t.Fatalf("short-window reset released a weekly reserve: %+v", got)
	}
	weeklyResetFresh := []Window{fresh("5h", 10, floor5h), fresh("weekly", 90, floorWeekly)}
	if got := Assess(weeklyResetFresh, now, false); got.Decision != DecisionQuotaReserved || got.Windows[0].Decision != DecisionQuotaReserved {
		t.Fatalf("weekly reset released a short-window reserve: %+v", got)
	}

	stale := fresh("weekly", 90, floorWeekly)
	stale.ValidUntil = now
	for name, windows := range map[string][]Window{
		"stale":   {stale},
		"missing": {{BucketID: "weekly", ReserveFloor: floorWeekly, HasReserveFloor: true}},
	} {
		t.Run(name+" configured reserve evidence", func(t *testing.T) {
			got := Assess(windows, now, false)
			if got.Decision != DecisionEvidenceUnknown || len(got.Windows) != 1 || got.Windows[0].Fresh {
				t.Fatalf("assessment = %+v, want evidence unavailable", got)
			}
		})
	}
	if got := Assess(nil, now, false); got.Decision != DecisionAllowed {
		t.Fatalf("unconfigured unknown evidence changed legacy behavior: %+v", got)
	}
	if got := Assess([]Window{stale}, now, true); got.Decision != DecisionEvidenceUnknown {
		t.Fatalf("RequireFreshQuota accepted stale evidence: %+v", got)
	}
}

func TestWorkerQuotaReserveAssessmentDoesNotAllocateQuota(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	floor := 20.0
	target := Target{Harness: domain.HarnessCodex, Model: "shared-model"}
	window := Window{BucketID: "shared", ObservedAt: now, ValidUntil: now.Add(time.Hour), Remaining: 25, RemainingKnown: true, ReserveFloor: floor, HasReserveFloor: true}
	const admissions = 32
	results := make(chan Decision, admissions)
	var readers sync.WaitGroup
	for range admissions {
		readers.Go(func() {
			results <- Assess([]Window{window}, now, false).Decision
		})
	}
	readers.Wait()
	close(results)
	for decision := range results {
		if decision != DecisionAllowed {
			t.Fatalf("concurrent admission decision = %q, want allowed from same observed snapshot for %s", decision, target)
		}
	}
}

func TestExhaustionOnlyRoutingIgnoresWorkerReserveFloors(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	floor := 20.0
	target := Target{Harness: domain.HarnessCodex, Model: "review-model"}
	window := Window{
		BucketID: "session", ObservedAt: now, ValidUntil: now.Add(time.Hour),
		Remaining: 10, RemainingKnown: true, ReserveFloor: floor, HasReserveFloor: true,
	}
	if got, ok := Select([]Target{target}, map[Target][]Window{target: {window}}, now); !ok || got != target {
		t.Fatalf("shared exhaustion-only routing applied worker reserve: %s, %v", got, ok)
	}
}

type quotaSourceFunc func(context.Context, []Target) (map[Target][]Window, error)

func (f quotaSourceFunc) Read(ctx context.Context, targets []Target) (map[Target][]Window, error) {
	return f(ctx, targets)
}

func TestWorkerQuotaNativeEvidenceUsesItsAccountAndReset(t *testing.T) {
	now := time.Now()
	target := Target{Harness: domain.HarnessCodex, Model: "a", Effort: "max"}
	policy := &Policy{Source: quotaSourceFunc(func(context.Context, []Target) (map[Target][]Window, error) {
		return nil, errors.New("unreachable")
	})}
	evidence := []Failure{{Target: Target{Harness: domain.HarnessCodex, Model: "a"}, At: now.Add(-time.Minute), ResetAt: now.Add(time.Minute), Scope: "computer login"}}
	windows, err := policy.Windows(context.Background(), []Target{target}, evidence, now, nil)
	if err == nil {
		t.Fatal("source outage was hidden")
	}
	if _, ok := Select([]Target{target}, windows, now); ok {
		t.Fatal("native evidence was lost during outage")
	}
	policy.ComputerLogin = func(context.Context, domain.AgentHarness) bool { return false }
	windows, _ = policy.Windows(context.Background(), []Target{target}, evidence, now, nil)
	if _, ok := Select([]Target{target}, windows, now); !ok {
		t.Fatal("computer login quota blocked a different account")
	}
}
