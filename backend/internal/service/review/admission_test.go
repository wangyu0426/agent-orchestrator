package review

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

// scopedGuard holds admissions a project barrier covers, as the store does.
type scopedGuard struct {
	barrier  string
	scopes   []string
	sources  []drainbarrier.Source
	released int
}

func (g *scopedGuard) Admit(_ context.Context, scope string, source drainbarrier.Source) (func(), error) {
	g.scopes = append(g.scopes, scope)
	g.sources = append(g.sources, source)
	if drainbarrier.Covers(g.barrier, scope) {
		return nil, drainbarrier.ErrHeld
	}
	return func() { g.released++ }, nil
}

func guardedService(project domain.ProjectID, g drainbarrier.Guard, started *int) *Service {
	svc := newTestService(nil, &fakeStore{sessionProject: project}, WithAdmission(g))
	svc.engineTrigger = func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		*started++
		return reviewcore.TriggerResult{Run: domain.ReviewRun{Harness: "codex"}, Created: true}, nil
	}
	return svc
}

func TestManualTriggerHeldByBarrierInScope(t *testing.T) {
	started := 0
	g := &scopedGuard{barrier: drainbarrier.ProjectScope("p1")}
	_, err := guardedService("p1", g, &started).TriggerRequested(context.Background(), "w", TriggerRequest{})
	if !errors.Is(err, ErrConflict) || !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("err = %v, want conflict wrapping ErrHeld", err)
	}
	if started != 0 {
		t.Fatal("held manual trigger started a review")
	}
	if g.scopes[0] != drainbarrier.ProjectScope("p1") || g.sources[0] != drainbarrier.SourceReview {
		t.Fatalf("admitted %v as %v", g.scopes, g.sources)
	}
}

func TestManualTriggerUnrelatedScopeUnaffectedAndSectionReleased(t *testing.T) {
	started := 0
	g := &scopedGuard{barrier: drainbarrier.ProjectScope("p1")}
	if _, err := guardedService("p2", g, &started).TriggerRequested(context.Background(), "w", TriggerRequest{}); err != nil {
		t.Fatal(err)
	}
	if started != 1 || g.released != 1 {
		t.Fatalf("started=%d released=%d", started, g.released)
	}
}

func TestManualTriggerUnknownProjectHeldByEveryBarrier(t *testing.T) {
	started := 0
	g := &scopedGuard{barrier: drainbarrier.ProjectScope("p1")}
	if _, err := guardedService("", g, &started).TriggerRequested(context.Background(), "w", TriggerRequest{}); !errors.Is(err, drainbarrier.ErrHeld) || started != 0 {
		t.Fatalf("err = %v started = %d", err, started)
	}
}
