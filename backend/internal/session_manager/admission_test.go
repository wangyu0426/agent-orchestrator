package sessionmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

type recordingGuard struct {
	held     bool
	scopes   []string
	sources  []drainbarrier.Source
	released int
}

func (g *recordingGuard) Admit(_ context.Context, scope string, source drainbarrier.Source) (func(), error) {
	g.scopes = append(g.scopes, scope)
	g.sources = append(g.sources, source)
	if g.held {
		return nil, drainbarrier.ErrHeld
	}
	return func() { g.released++ }, nil
}

func TestCleanupHeldByDrainBarrierDestroysNothing(t *testing.T) {
	m, st, _, ws := newManager()
	seedTerminal(st, "mer-1", domain.SessionMetadata{WorkspacePath: "/ws/mer-1"})
	guard := &recordingGuard{held: true}
	m.admission = guard
	if _, err := m.Cleanup(ctx, "mer"); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("cleanup under a barrier err = %v", err)
	}
	if ws.destroyed != 0 {
		t.Fatalf("destroyed = %d under a barrier", ws.destroyed)
	}
	if guard.sources[0] != drainbarrier.SourceDestructiveCleanup || guard.scopes[0] != drainbarrier.ProjectScope("mer") {
		t.Fatalf("admitted as %v in %v", guard.sources, guard.scopes)
	}
	guard.held = false
	if _, err := m.Cleanup(ctx, "mer"); err != nil {
		t.Fatal(err)
	}
	if ws.destroyed != 1 || guard.released != 1 {
		t.Fatalf("destroyed=%d released=%d after the barrier lifted", ws.destroyed, guard.released)
	}
}

func TestSourceFromContextAttributesSharedEntryPoints(t *testing.T) {
	g := &recordingGuard{}
	m := &Manager{admission: g}
	release, err := m.admit(drainbarrier.WithSource(context.Background(), drainbarrier.SourceAutomation), "p", drainbarrier.SourceManualLaunch)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := m.admit(context.Background(), "", drainbarrier.SourceManualLaunch); err != nil {
		t.Fatal(err)
	}
	if g.sources[0] != drainbarrier.SourceAutomation || g.sources[1] != drainbarrier.SourceManualLaunch {
		t.Fatalf("sources = %v", g.sources)
	}
	if g.scopes[0] != "project:p" || g.scopes[1] != "" {
		t.Fatalf("scopes = %q", g.scopes)
	}
}
