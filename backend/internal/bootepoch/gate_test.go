package bootepoch_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
)

type memStore struct {
	mu      sync.Mutex
	epoch   int64
	scopes  map[string]bootepoch.Scope
	listErr error
}

func (m *memStore) BeginBoot(context.Context, string, int64) (bootepoch.Fence, error) {
	m.epoch++
	return bootepoch.Fence{Epoch: m.epoch, Incarnation: "i"}, nil
}

func (m *memStore) ListScopes(context.Context) ([]bootepoch.Scope, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []bootepoch.Scope
	for _, s := range m.scopes {
		out = append(out, s)
	}
	return out, nil
}

func (m *memStore) SetScope(_ context.Context, f bootepoch.Fence, name, state, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f.Epoch != m.epoch {
		return bootepoch.ErrStaleEpoch
	}
	m.scopes[name] = bootepoch.Scope{Name: name, State: state, Epoch: f.Epoch, Reason: reason}
	return nil
}

func newGate(t *testing.T) (*bootepoch.Gate, *memStore) {
	t.Helper()
	m := &memStore{scopes: map[string]bootepoch.Scope{}}
	f, _ := m.BeginBoot(context.Background(), "i", 0)
	return bootepoch.NewGate(m, f), m
}

func TestGateIsClosedUntilRecoveryStatusLoads(t *testing.T) {
	g, m := newGate(t)
	// Startup callbacks that run before Load, in any order, are held.
	for _, a := range []bootepoch.Action{bootepoch.ActionReap, bootepoch.ActionSpawn, bootepoch.ActionSend} {
		if err := g.Admit("s", a); !errors.Is(err, bootepoch.ErrAdmissionClosed) {
			t.Fatalf("%s before load = %v", a, err)
		}
	}
	m.listErr = errors.New("disk read failed")
	if err := g.Load(context.Background()); err == nil {
		t.Fatal("load succeeded despite a failed read")
	}
	if err := g.Admit("s", bootepoch.ActionSend); !errors.Is(err, bootepoch.ErrAdmissionClosed) {
		t.Fatalf("after failed load = %v, want closed", err)
	}
	m.listErr = nil
	if err := g.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := g.Admit("s", bootepoch.ActionSend); err != nil {
		t.Fatal(err)
	}
}

func TestUnresolvedScopeHoldsWhileHealthyScopesRecover(t *testing.T) {
	g, m := newGate(t)
	m.scopes["bad"] = bootepoch.Scope{Name: "bad", State: bootepoch.ScopeUnresolved}
	ctx := context.Background()
	if err := g.Load(ctx); err != nil {
		t.Fatal(err)
	}
	for _, a := range []bootepoch.Action{bootepoch.ActionSend, bootepoch.ActionSpawn, bootepoch.ActionReap} {
		if err := g.Admit("bad", a); !errors.Is(err, bootepoch.ErrScopeUnresolved) {
			t.Fatalf("%s on unresolved = %v", a, err)
		}
	}
	if err := g.Recover(ctx, "good", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := g.Admit("good", bootepoch.ActionSpawn); err != nil {
		t.Fatalf("healthy scope held: %v", err)
	}
	// A failing recovery stays held and leaves its neighbours alone.
	if err := g.Recover(ctx, "flaky", func(context.Context) error { return errors.New("probe failed") }); err == nil {
		t.Fatal("recover hid the failure")
	}
	if err := g.Admit("flaky", bootepoch.ActionSend); !errors.Is(err, bootepoch.ErrScopeUnresolved) {
		t.Fatalf("failed recovery admitted: %v", err)
	}
	if err := g.Admit("good", bootepoch.ActionSend); err != nil {
		t.Fatal(err)
	}
	// A retry that succeeds releases only that scope.
	if err := g.Recover(ctx, "flaky", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := g.Admit("flaky", bootepoch.ActionReap); err != nil {
		t.Fatal(err)
	}
	if err := g.Admit("bad", bootepoch.ActionReap); !errors.Is(err, bootepoch.ErrScopeUnresolved) {
		t.Fatal("bad scope was released by another's recovery")
	}
}

func TestSupersededGateStopsAdmitting(t *testing.T) {
	g, m := newGate(t)
	ctx := context.Background()
	_ = g.Load(ctx)
	_, _ = m.BeginBoot(ctx, "next", 0)
	if err := g.Resolve(ctx, "s"); !errors.Is(err, bootepoch.ErrStaleEpoch) {
		t.Fatalf("resolve = %v", err)
	}
	if err := g.Admit("s", bootepoch.ActionSend); !errors.Is(err, bootepoch.ErrStaleEpoch) {
		t.Fatalf("admit after fence = %v", err)
	}
}
