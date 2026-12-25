// Package bootepoch defines the controller fence: a boot epoch and incarnation
// persisted under the data-dir lock, expected-generation checks on commit, and
// scoped recovery status that holds sends, spawns and reaps for any scope that
// is not proven.
//
// It ships unwired. The daemon does not initialize an epoch or consult the gate
// until a caller opts in, so session and PR behavior is unchanged. The lock in
// package datadirlock stays the only way to own the data dir; the epoch never
// lets a process take the host over by timeout or by starting a second daemon.
//
//ao:lifecycle dormant
package bootepoch

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// FenceVersion is the fence protocol revision stored with the epoch. A writer
// that sees a higher value than it knows must refuse to run.
const FenceVersion = 1

var (
	// ErrStaleEpoch means the caller's epoch or incarnation is no longer current:
	// a newer boot owns the writer role. The caller must stop writing.
	ErrStaleEpoch = errors.New("boot epoch is stale")
	// ErrEpochRegressed means the stored epoch is below the high-water mark this
	// install already saw, as after restoring an old database. Unknown means hold.
	ErrEpochRegressed = errors.New("boot epoch regressed below the recorded high-water mark")
	// ErrFenceUnsupported means the database carries a newer fence protocol.
	ErrFenceUnsupported = errors.New("boot fence version is newer than this writer supports")
	// ErrAdmissionClosed means recovery status is not loaded, so nothing is admitted.
	ErrAdmissionClosed = errors.New("admission is closed")
	// ErrScopeUnresolved means the scope is not proven recovered.
	ErrScopeUnresolved = errors.New("recovery scope is unresolved")
)

// Fence identifies one boot's right to write.
type Fence struct {
	Epoch       int64
	Incarnation string
}

// Valid reports whether the fence names a boot.
func (f Fence) Valid() bool { return f.Epoch >= 1 && f.Incarnation != "" }

// Scope states.
const (
	ScopeUnresolved = "unresolved"
	ScopeResolved   = "resolved"
)

// Scope is one independently recovered part of the install, such as a session.
type Scope struct {
	Name   string
	State  string
	Epoch  int64
	Reason string
}

// Action is something an unresolved scope must not do.
type Action string

// Guarded actions.
const (
	ActionSend  Action = "send"
	ActionSpawn Action = "spawn"
	ActionReap  Action = "reap"
)

// Store is the durable side of the fence. Implementations must make
// BeginBoot and every guarded write atomic with the epoch comparison.
type Store interface {
	// BeginBoot advances the epoch and installs incarnation, creating the row at
	// epoch 1 on first boot. floor is the highest epoch this install has seen;
	// a stored epoch below it fails with ErrEpochRegressed and changes nothing.
	BeginBoot(ctx context.Context, incarnation string, floor int64) (Fence, error)
	// ListScopes returns every recorded recovery scope.
	ListScopes(ctx context.Context) ([]Scope, error)
	// CheckFence returns ErrStaleEpoch unless fence is still the stored epoch
	// and incarnation.
	CheckFence(ctx context.Context, fence Fence) error
	// SetScope records a scope state only while fence is current.
	SetScope(ctx context.Context, fence Fence, name, state, reason string) error
}

// Gate is the in-process admission point. It starts closed and opens only after
// recovery status loads, so a callback that runs before startup finishes, in any
// order, is held. A stale fence closes it for good.
type Gate struct {
	store Store
	fence Fence

	// transition serializes scope changes across the durable write and the local
	// update, so local state follows durable commit order. Admit never takes it.
	transition sync.Mutex
	mu         sync.RWMutex
	loaded     bool
	fenced     bool
	scopes     map[string]Scope
}

// NewGate returns a closed gate for fence.
func NewGate(store Store, fence Fence) *Gate {
	return &Gate{store: store, fence: fence, scopes: map[string]Scope{}}
}

// Fence returns the fence this gate writes under.
func (g *Gate) Fence() Fence { return g.fence }

// Load reads recovery status. A failed read leaves the gate closed.
func (g *Gate) Load(ctx context.Context) error {
	scopes, err := g.store.ListScopes(ctx)
	if err != nil {
		return fmt.Errorf("load recovery scopes: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.scopes = make(map[string]Scope, len(scopes))
	for _, s := range scopes {
		g.scopes[s.Name] = s
	}
	g.loaded = true
	return nil
}

// Admit reports whether action may run on scope. Only a loaded gate whose fence
// the store still confirms as current, with the scope absent or resolved,
// admits. The store is consulted on every call, so a superseded process is
// refused before it acts, not only when it next writes. A failed check holds.
func (g *Gate) Admit(ctx context.Context, scope string, action Action) error {
	if err := g.admitLocal(scope, action); err != nil {
		return err
	}
	if err := g.store.CheckFence(ctx, g.fence); err != nil {
		if errors.Is(err, ErrStaleEpoch) {
			g.Revoke()
		}
		return fmt.Errorf("%s %s: %w", action, scope, err)
	}
	// Recheck: a Hold may have landed while the fence read was in flight.
	return g.admitLocal(scope, action)
}

func (g *Gate) admitLocal(scope string, action Action) error {
	g.mu.RLock()
	defer g.mu.RUnlock()
	switch {
	case g.fenced:
		return fmt.Errorf("%s %s: %w", action, scope, ErrStaleEpoch)
	case !g.loaded:
		return fmt.Errorf("%s %s: %w", action, scope, ErrAdmissionClosed)
	}
	if s, ok := g.scopes[scope]; ok && s.State != ScopeResolved {
		return fmt.Errorf("%s %s: %w", action, scope, ErrScopeUnresolved)
	}
	return nil
}

// Hold records scope as unresolved, durably first. The in-memory state changes
// only after the store accepts it, except that a stale fence closes the gate.
func (g *Gate) Hold(ctx context.Context, scope, reason string) error {
	return g.set(ctx, scope, ScopeUnresolved, reason)
}

// Resolve marks scope recovered.
func (g *Gate) Resolve(ctx context.Context, scope string) error {
	return g.set(ctx, scope, ScopeResolved, "")
}

// Recover holds scope, runs fn and resolves the scope only if fn succeeds. A
// failure leaves that scope held and does not touch any other scope.
func (g *Gate) Recover(ctx context.Context, scope string, fn func(context.Context) error) error {
	if err := g.Hold(ctx, scope, "recovering"); err != nil {
		return err
	}
	if err := fn(ctx); err != nil {
		return fmt.Errorf("recover %s: %w", scope, err)
	}
	return g.Resolve(ctx, scope)
}

func (g *Gate) set(ctx context.Context, scope, state, reason string) error {
	g.transition.Lock()
	defer g.transition.Unlock()
	next := Scope{Name: scope, State: state, Epoch: g.fence.Epoch, Reason: reason}
	if state == ScopeUnresolved {
		// Block locally first, so no Admit can pass between the durable hold and
		// the in-memory state. If the write fails the scope stays held: unknown
		// means hold.
		g.mu.Lock()
		g.scopes[scope] = next
		g.mu.Unlock()
	}
	if err := g.store.SetScope(ctx, g.fence, scope, state, reason); err != nil {
		if errors.Is(err, ErrStaleEpoch) {
			g.Revoke()
		}
		return err
	}
	if state == ScopeResolved {
		// Released only after the durable write, so the window errs toward held.
		g.mu.Lock()
		g.scopes[scope] = next
		g.mu.Unlock()
	}
	return nil
}

// Revoke closes the gate after a caller saw ErrStaleEpoch from a guarded commit
// outside the gate.
func (g *Gate) Revoke() {
	g.mu.Lock()
	g.fenced = true
	g.mu.Unlock()
}
