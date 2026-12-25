package autoreview

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

type holdGuard struct {
	scope  string
	source drainbarrier.Source
}

func (g *holdGuard) Admit(_ context.Context, scope string, source drainbarrier.Source) (func(), error) {
	g.scope, g.source = scope, source
	return func() {}, drainbarrier.ErrHeld
}

func TestEvaluateSessionHeldByDrainBarrierTriggersNothing(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     nil,
	}
	store.prs = append(store.prs, domain.PullRequest{URL: "pr1", Number: 1, HeadSHA: "sha1"})
	trigger := &fakeTrigger{}
	guard := &holdGuard{}
	res, err := New(store, trigger, Config{Clock: func() time.Time { return now }, Admission: guard}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Triggered || trigger.calls != 0 || res.Reason != "drain_barrier_held" {
		t.Fatalf("held review result = %+v, trigger calls = %d", res, trigger.calls)
	}
	if guard.source != drainbarrier.SourceReview || guard.scope != drainbarrier.ProjectScope("p1") {
		t.Fatalf("admitted as %s in %s", guard.source, guard.scope)
	}
}

func TestEvaluateSessionEmptyProjectIsUnknownScope(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{},
		prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
	}
	guard := &holdGuard{}
	if _, err := New(store, &fakeTrigger{}, Config{Clock: func() time.Time { return now }, Admission: guard}).EvaluateSession(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if guard.scope != "" {
		t.Fatalf("empty project admitted in scope %q, want unknown scope", guard.scope)
	}
}
