// Package drainops is the operator plumbing for the drain barrier: the only
// production caller of bridge activation, per-source acknowledgement and the
// commit, status, verify, clear and cancel operations.
//
// Nothing here runs by itself. Every mutation is an explicit operator act that
// carries the owner request, and none of them stops, switches or kills
// anything. There is no path that skips acknowledgements or inventory:
// quiescence is decided only by the store's verification, which requires every
// source's acknowledgement and an empty in-flight inventory, and a barrier
// clears only after verification, against its own plan and owner request.
//
//ao:lifecycle dormant
package drainops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

// ErrNotObserved means a source still admits under the barrier, so it cannot
// be acknowledged.
var ErrNotObserved = errors.New("drainops: source still admits under the barrier")

// Store is the durable barrier surface the operator drives.
type Store interface {
	drainbarrier.Guard
	BeginBoot(ctx context.Context, incarnation string, floor int64) (bootepoch.Fence, error)
	ActivateDrainBridge(ctx context.Context, fence bootepoch.Fence, now time.Time) error
	CommitDrainBarrier(ctx context.Context, fence bootepoch.Fence, p drainbarrier.Plan, now time.Time) (drainbarrier.Barrier, error)
	AckDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID string, source drainbarrier.Source, now time.Time) error
	DrainStatus(ctx context.Context, planID string, extra []drainbarrier.Item) (drainbarrier.Barrier, drainbarrier.Verdict, error)
	VerifyDrainQuiescent(ctx context.Context, fence bootepoch.Fence, planID string, extra []drainbarrier.Item, now time.Time) (drainbarrier.Verdict, error)
	ClearDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID, ownerRequest string, now time.Time) error
	CancelDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID, ownerRequest string, now time.Time) error
}

// Service drives the barrier for one daemon process.
type Service struct {
	store       Store
	incarnation string
	clock       func() time.Time

	mu    sync.Mutex
	fence bootepoch.Fence
}

// New returns a service. incarnation names this daemon process; the boot epoch
// fence is taken on first use, so a daemon that never runs an operator act
// never advances the epoch, and a superseded daemon's acts are refused.
func New(store Store, incarnation string) *Service {
	return &Service{store: store, incarnation: incarnation, clock: func() time.Time { return time.Now().UTC() }}
}

func (s *Service) currentFence(ctx context.Context) (bootepoch.Fence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fence.Valid() {
		return s.fence, nil
	}
	f, err := s.store.BeginBoot(ctx, s.incarnation, 0)
	if err != nil {
		return bootepoch.Fence{}, fmt.Errorf("take boot fence: %w", err)
	}
	s.fence = f
	return f, nil
}

func requireOwner(owner string) error {
	if strings.TrimSpace(owner) == "" {
		return fmt.Errorf("%w: an owner request is required", drainbarrier.ErrInvalid)
	}
	return nil
}

// Activate turns the bridge on. It is an explicit owner act for a known-safe
// point and is refused unless every admission source is gated and reports its
// inventory. Activating again converges.
func (s *Service) Activate(ctx context.Context, ownerRequest string) error {
	if err := requireOwner(ownerRequest); err != nil {
		return err
	}
	fence, err := s.currentFence(ctx)
	if err != nil {
		return err
	}
	return s.store.ActivateDrainBridge(ctx, fence, s.clock())
}

// Commit commits a barrier for the plan. The bridge must already be active.
func (s *Service) Commit(ctx context.Context, p drainbarrier.Plan) (drainbarrier.Barrier, error) {
	if err := p.Validate(); err != nil {
		return drainbarrier.Barrier{}, err
	}
	fence, err := s.currentFence(ctx)
	if err != nil {
		return drainbarrier.Barrier{}, err
	}
	return s.store.CommitDrainBarrier(ctx, fence, p, s.clock())
}

// Ack acknowledges one source, but only after proving that the source's guard
// observes the barrier: an admission probe in the barrier's own scope must be refused for that source.
func (s *Service) Ack(ctx context.Context, planID string, source drainbarrier.Source) error {
	if !source.Valid() {
		return fmt.Errorf("%w: source %q", drainbarrier.ErrInvalid, source)
	}
	fence, err := s.currentFence(ctx)
	if err != nil {
		return err
	}
	b, _, err := s.store.DrainStatus(ctx, planID, nil)
	if err != nil {
		return err
	}
	if !b.State.Active() {
		return drainbarrier.ErrReleased
	}
	release, err := s.store.Admit(ctx, b.Scope, source)
	switch {
	case err == nil:
		release()
		return fmt.Errorf("%w: %s", ErrNotObserved, source)
	case !errors.Is(err, drainbarrier.ErrHeld):
		return err
	}
	return s.store.AckDrainBarrier(ctx, fence, planID, source, s.clock())
}

// AckAll acknowledges every source that observes the barrier and returns the
// error of each one that does not, keyed by source.
func (s *Service) AckAll(ctx context.Context, planID string) map[drainbarrier.Source]error {
	failed := map[drainbarrier.Source]error{}
	for _, src := range drainbarrier.Sources {
		if err := s.Ack(ctx, planID, src); err != nil {
			failed[src] = err
		}
	}
	return failed
}

// Status reads the barrier and its verdict without changing anything.
func (s *Service) Status(ctx context.Context, planID string) (drainbarrier.Barrier, drainbarrier.Verdict, error) {
	return s.store.DrainStatus(ctx, planID, nil)
}

// Verify re-checks quiescence and records it only when every source has
// acknowledged and no in-scope work is in flight. Idle alone does not pass.
func (s *Service) Verify(ctx context.Context, planID string) (drainbarrier.Verdict, error) {
	fence, err := s.currentFence(ctx)
	if err != nil {
		return drainbarrier.Verdict{}, err
	}
	return s.store.VerifyDrainQuiescent(ctx, fence, planID, nil, s.clock())
}

// Clear releases a verified-quiescent barrier against its own plan and owner
// request.
func (s *Service) Clear(ctx context.Context, planID, ownerRequest string) error {
	if err := requireOwner(ownerRequest); err != nil {
		return err
	}
	fence, err := s.currentFence(ctx)
	if err != nil {
		return err
	}
	return s.store.ClearDrainBarrier(ctx, fence, planID, ownerRequest, s.clock())
}

// Cancel abandons a plan against its own owner request and reopens admission.
func (s *Service) Cancel(ctx context.Context, planID, ownerRequest string) error {
	if err := requireOwner(ownerRequest); err != nil {
		return err
	}
	fence, err := s.currentFence(ctx)
	if err != nil {
		return err
	}
	return s.store.CancelDrainBarrier(ctx, fence, planID, ownerRequest, s.clock())
}
