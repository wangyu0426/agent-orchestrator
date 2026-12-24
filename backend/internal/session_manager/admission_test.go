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

// An asynchronous Chat start answers the caller while setup continues. The
// admission stays registered until the background work settles, for the first
// start and for a retry of a failed one.
func TestAsyncChatAdmissionOutlivesTheCallUntilBackgroundSettles(t *testing.T) {
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(launcher)
	m.dataDir = t.TempDir()
	deferred := deferredBackground(m)
	ws := m.workspace.(*fakeWorkspace)
	ws.createErr = errors.New("temporary git failure")
	guard := &recordingGuard{}
	m.admission = guard

	rec, _, _, err := m.Spawn(context.Background(), asyncChatSpawnConfig("do the thing"))
	if err != nil {
		t.Fatal(err)
	}
	if guard.released != 0 || len(*deferred) != 1 {
		t.Fatalf("spawn released=%d with background pending=%d; the launch left the inventory early", guard.released, len(*deferred))
	}
	(*deferred)[0]()
	if guard.released != 1 {
		t.Fatalf("released=%d after background settled, want 1", guard.released)
	}
	if st.sessions[rec.ID].ProvisionState != domain.SessionProvisionFailed {
		t.Fatalf("provision state = %q, want failed", st.sessions[rec.ID].ProvisionState)
	}

	ws.createErr = nil
	*deferred = nil
	if _, err := m.ResumeAgentWithMode(context.Background(), rec.ID); err != nil {
		t.Fatal(err)
	}
	if len(guard.sources) != 2 || guard.released != 1 || len(*deferred) != 1 {
		t.Fatalf("retry admissions=%d released=%d pending=%d; the retry left the inventory early", len(guard.sources), guard.released, len(*deferred))
	}
	(*deferred)[0]()
	if guard.released != 2 {
		t.Fatalf("released=%d after retry settled, want 2", guard.released)
	}
}
