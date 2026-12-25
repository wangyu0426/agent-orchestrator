//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// DrainInventoryFunc reports one admission source's in-flight work. It is read
// live every time quiescence is evaluated.
type DrainInventoryFunc func(context.Context) ([]drainbarrier.Item, error)

type drainSourceRegistry struct {
	mu  sync.RWMutex
	fns map[drainbarrier.Source]DrainInventoryFunc
}

// RegisterDrainSource declares that an admission source checks the barrier
// before it admits (through AdmitUnderBarrier or CommitLaunchClaim) and
// reports its in-flight work through inventory. A source cannot acknowledge a
// barrier, and the bridge cannot be activated or verified, without one. The
// registry is in memory: a restarted daemon must register again before any
// barrier operation proceeds, so unwired sources hold rather than pass.
func (s *Store) RegisterDrainSource(source drainbarrier.Source, inventory DrainInventoryFunc) error {
	if !source.Valid() || inventory == nil {
		return fmt.Errorf("%w: source %q needs an inventory provider", drainbarrier.ErrInvalid, source)
	}
	s.drainSources.mu.Lock()
	defer s.drainSources.mu.Unlock()
	s.drainSources.fns[source] = inventory
	return nil
}

// requireDrainSources fails unless every admission source is registered.
func (s *Store) requireDrainSources() error {
	s.drainSources.mu.RLock()
	defer s.drainSources.mu.RUnlock()
	declared := make([]drainbarrier.Source, 0, len(s.drainSources.fns))
	for src := range s.drainSources.fns {
		declared = append(declared, src)
	}
	return drainbarrier.CheckGated(declared)
}

// sourceInventory collects every registered source's in-flight work. A
// provider error holds: quiescence is never decided on partial inventory.
func (s *Store) sourceInventory(ctx context.Context) ([]drainbarrier.Item, error) {
	if err := s.requireDrainSources(); err != nil {
		return nil, err
	}
	s.drainSources.mu.RLock()
	fns := make([]DrainInventoryFunc, 0, len(s.drainSources.fns))
	for _, src := range drainbarrier.Sources {
		fns = append(fns, s.drainSources.fns[src])
	}
	s.drainSources.mu.RUnlock()
	var out []drainbarrier.Item
	for _, fn := range fns {
		items, err := fn(ctx)
		if err != nil {
			return nil, fmt.Errorf("read source inventory: %w", err)
		}
		out = append(out, items...)
	}
	return out, nil
}

// requireAdmissionOpen refuses a new admission in scope while any barrier holds
// it. It runs inside the admitting transaction, so a barrier commit and an
// admission serialize: the admission either committed before the barrier (and
// is then inventoried) or sees it. With no bridge row the bridge is inactive
// and nothing is held. An unknown barrier state holds.
func requireAdmissionOpen(ctx context.Context, db gen.DBTX, scope string) error {
	var active int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drain_bridge WHERE id = 1`).Scan(&active); err != nil {
		return fmt.Errorf("read drain bridge: %w", err)
	}
	if active == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT plan_id, scope, state FROM drain_barriers`)
	if err != nil {
		return fmt.Errorf("read drain barriers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var plan, bscope, state string
		if err := rows.Scan(&plan, &bscope, &state); err != nil {
			return err
		}
		if drainbarrier.State(state).Active() && drainbarrier.Covers(bscope, scope) {
			return fmt.Errorf("%w: plan %s", drainbarrier.ErrHeld, plan)
		}
	}
	return rows.Err()
}

// AdmitUnderBarrier runs fn, the caller's admission write, in one fenced
// transaction after confirming no barrier holds scope. Every admission source
// that does not already commit through CommitLaunchClaim uses it, so the
// barrier check and the admission cannot interleave with a barrier commit.
func (s *Store) AdmitUnderBarrier(ctx context.Context, fence bootepoch.Fence, scope string, source drainbarrier.Source, fn func(gen.DBTX) error) error {
	if !source.Valid() {
		return fmt.Errorf("%w: source %q", drainbarrier.ErrInvalid, source)
	}
	return s.CommitFenced(ctx, fence, "admit "+string(source), func(db gen.DBTX) error {
		if err := requireAdmissionOpen(ctx, db, scope); err != nil {
			return err
		}
		return fn(db)
	})
}

// ActivateDrainBridge activates the barrier bridge. It is an explicit act at a
// known-safe point and is idempotent. Until it runs no admission consults a
// barrier and no barrier can be committed. Every admission source must already
// be registered with its inventory provider (RegisterDrainSource); otherwise
// activation is refused, so an unwired source is never left admitting behind a
// barrier.
func (s *Store) ActivateDrainBridge(ctx context.Context, fence bootepoch.Fence, now time.Time) error {
	if err := s.requireDrainSources(); err != nil {
		return err
	}
	return s.CommitFenced(ctx, fence, "activate drain bridge", func(db gen.DBTX) error {
		_, err := db.ExecContext(ctx,
			`INSERT INTO drain_bridge (id, last_epoch, activated_at) VALUES (1, 0, ?) ON CONFLICT (id) DO NOTHING`, now.UTC())
		return err
	})
}

func readBarrier(ctx context.Context, db gen.DBTX, planID string) (drainbarrier.Barrier, string, bool, error) {
	b := drainbarrier.Barrier{PlanID: planID}
	var state, owner string
	err := db.QueryRowContext(ctx, `SELECT scope, epoch, state, owner_digest, reason FROM drain_barriers WHERE plan_id = ?`, planID).
		Scan(&b.Scope, &b.Epoch, &state, &owner, &b.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return b, "", false, nil
	}
	if err != nil {
		return b, "", false, err
	}
	b.State = drainbarrier.State(state)
	rows, err := db.QueryContext(ctx, `SELECT source FROM drain_acks WHERE plan_id = ? ORDER BY source`, planID)
	if err != nil {
		return b, "", false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var src string
		if err := rows.Scan(&src); err != nil {
			return b, "", false, err
		}
		b.Acks = append(b.Acks, drainbarrier.Source(src))
	}
	return b, owner, true, rows.Err()
}

// CommitDrainBarrier commits the barrier for a plan with the next monotonic
// epoch. Retrying the same plan with the same scope and owner request converges
// on the stored barrier. The commit holds new admissions only; it stops
// nothing that is already running.
func (s *Store) CommitDrainBarrier(ctx context.Context, fence bootepoch.Fence, p drainbarrier.Plan, now time.Time) (drainbarrier.Barrier, error) {
	if err := p.Validate(); err != nil {
		return drainbarrier.Barrier{}, err
	}
	if err := s.requireDrainSources(); err != nil {
		return drainbarrier.Barrier{}, err
	}
	var out drainbarrier.Barrier
	// No admission section straddles the commit: earlier ones are inventoried
	// as in flight, later ones see the barrier.
	s.admission.mu.Lock()
	defer s.admission.mu.Unlock()
	err := s.CommitFenced(ctx, fence, "commit drain barrier", func(db gen.DBTX) error {
		var active int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drain_bridge WHERE id = 1`).Scan(&active); err != nil {
			return err
		}
		if active == 0 {
			return drainbarrier.ErrBridgeInactive
		}
		if b, owner, ok, err := readBarrier(ctx, db, p.PlanID); err != nil {
			return err
		} else if ok {
			if b.Scope != p.Scope || owner != drainbarrier.OwnerDigest(p.OwnerRequest) {
				return drainbarrier.ErrPlanExists
			}
			out = b
			return nil
		}
		var epoch int64
		if err := db.QueryRowContext(ctx, `UPDATE drain_bridge SET last_epoch = last_epoch + 1 WHERE id = 1 RETURNING last_epoch`).Scan(&epoch); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `
INSERT INTO drain_barriers (plan_id, scope, epoch, state, owner_digest, reason, created_at, updated_at)
VALUES (?, ?, ?, 'draining', ?, ?, ?, ?)`,
			p.PlanID, p.Scope, epoch, drainbarrier.OwnerDigest(p.OwnerRequest), p.Reason, now.UTC(), now.UTC()); err != nil {
			return err
		}
		out = drainbarrier.Barrier{PlanID: p.PlanID, Scope: p.Scope, Epoch: epoch, State: drainbarrier.StateDraining, Reason: p.Reason}
		return nil
	})
	return out, err
}

// AckDrainBarrier records that an admission source has observed the barrier and
// stopped admitting under it. Acknowledging twice converges. A released
// barrier accepts none.
func (s *Store) AckDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID string, source drainbarrier.Source, now time.Time) error {
	if !source.Valid() {
		return fmt.Errorf("%w: source %q", drainbarrier.ErrInvalid, source)
	}
	if err := s.requireDrainSources(); err != nil {
		return err
	}
	return s.CommitFenced(ctx, fence, "ack drain barrier", func(db gen.DBTX) error {
		b, _, ok, err := readBarrier(ctx, db, planID)
		switch {
		case err != nil:
			return err
		case !ok:
			return drainbarrier.ErrUnknownPlan
		case !b.State.Active():
			return drainbarrier.ErrReleased
		}
		_, err = db.ExecContext(ctx,
			`INSERT INTO drain_acks (plan_id, source, acked_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, planID, string(source), now.UTC())
		return err
	})
}

// DrainInventory lists the in-scope work that may still produce an effect: live
// launch claims, with a frozen launch classed adoptable. Callers add items
// from sources that have no table, such as queued automations, and pass them
// to the quiescence check.
func (s *Store) DrainInventory(ctx context.Context) ([]drainbarrier.Item, error) {
	return drainInventory(ctx, s.readDB)
}

func drainInventory(ctx context.Context, db gen.DBTX) ([]drainbarrier.Item, error) {
	rows, err := db.QueryContext(ctx, `
SELECT c.id, COALESCE(se.project_id, ''), COALESCE(ls.state, '')
FROM launch_claims c
LEFT JOIN sessions se ON se.id = c.session_id
LEFT JOIN launch_settlements ls ON ls.claim_id = c.id
WHERE c.state = 'claimed'`)
	if err != nil {
		return nil, fmt.Errorf("read drain inventory: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []drainbarrier.Item
	for rows.Next() {
		var id, project, settle string
		if err := rows.Scan(&id, &project, &settle); err != nil {
			return nil, err
		}
		it := drainbarrier.Item{Kind: "launch_claim", ID: id, State: drainbarrier.ItemInflight}
		if project != "" {
			it.Scope = drainbarrier.ProjectScope(project)
		}
		if settle == LaunchFrozen {
			it.State = drainbarrier.ItemAdoptable
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// DrainStatus returns a barrier and its quiescence verdict against the stored
// inventory and extra, read-only.
func (s *Store) DrainStatus(ctx context.Context, planID string, extra []drainbarrier.Item) (drainbarrier.Barrier, drainbarrier.Verdict, error) {
	b, _, ok, err := readBarrier(ctx, s.readDB, planID)
	if err != nil {
		return b, drainbarrier.Verdict{}, err
	}
	if !ok {
		return b, drainbarrier.Verdict{}, drainbarrier.ErrUnknownPlan
	}
	items, err := drainInventory(ctx, s.readDB)
	if err != nil {
		return b, drainbarrier.Verdict{}, err
	}
	src, err := s.sourceInventory(ctx)
	if err != nil {
		return b, drainbarrier.Verdict{}, err
	}
	return b, drainbarrier.Check(b, append(append(items, src...), extra...)), nil
}

// VerifyDrainQuiescent re-reads the inventory in the same transaction and moves
// a draining barrier to quiescent only when the check passes. It returns the
// verdict either way. Verifying never opens admission.
func (s *Store) VerifyDrainQuiescent(ctx context.Context, fence bootepoch.Fence, planID string, extra []drainbarrier.Item, now time.Time) (drainbarrier.Verdict, error) {
	// Source inventory is read first, then the barrier and stored claims are
	// re-read in the transaction. A source already acknowledged under the
	// barrier cannot admit new work in between.
	src, err := s.sourceInventory(ctx)
	if err != nil {
		return drainbarrier.Verdict{}, err
	}
	extra = append(append([]drainbarrier.Item(nil), extra...), src...)
	var v drainbarrier.Verdict
	err = s.CommitFenced(ctx, fence, "verify drain quiescence", func(db gen.DBTX) error {
		b, _, ok, err := readBarrier(ctx, db, planID)
		switch {
		case err != nil:
			return err
		case !ok:
			return drainbarrier.ErrUnknownPlan
		case !b.State.Active():
			return drainbarrier.ErrReleased
		}
		items, err := drainInventory(ctx, db)
		if err != nil {
			return err
		}
		v = drainbarrier.Check(b, append(items, extra...))
		if !v.Quiescent || b.State == drainbarrier.StateQuiescent {
			return nil
		}
		_, err = db.ExecContext(ctx,
			`UPDATE drain_barriers SET state = 'quiescent', updated_at = ? WHERE plan_id = ? AND state = 'draining'`, now.UTC(), planID)
		return err
	})
	return v, err
}

// ClearDrainBarrier releases a verified-quiescent barrier against its own plan
// and owner request. It never clears for a different plan or owner request, or
// before quiescence was verified. Clearing twice converges.
func (s *Store) ClearDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID, ownerRequest string, now time.Time) error {
	return s.releaseDrainBarrier(ctx, fence, planID, ownerRequest, drainbarrier.StateCleared, now)
}

// CancelDrainBarrier abandons a plan against its own owner request, from
// draining or quiescent, and reopens admission. Cancelling twice converges.
func (s *Store) CancelDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID, ownerRequest string, now time.Time) error {
	return s.releaseDrainBarrier(ctx, fence, planID, ownerRequest, drainbarrier.StateCancelled, now)
}

func (s *Store) releaseDrainBarrier(ctx context.Context, fence bootepoch.Fence, planID, ownerRequest string, to drainbarrier.State, now time.Time) error {
	return s.CommitFenced(ctx, fence, "release drain barrier", func(db gen.DBTX) error {
		b, owner, ok, err := readBarrier(ctx, db, planID)
		switch {
		case err != nil:
			return err
		case !ok:
			return drainbarrier.ErrUnknownPlan
		case !drainbarrier.MatchOwner(owner, ownerRequest):
			return drainbarrier.ErrOwnerMismatch
		case b.State == to:
			return nil
		case !b.State.Active():
			return drainbarrier.ErrReleased
		case to == drainbarrier.StateCleared && b.State != drainbarrier.StateQuiescent:
			return drainbarrier.ErrNotQuiescent
		}
		_, err = db.ExecContext(ctx, `UPDATE drain_barriers SET state = ?, updated_at = ? WHERE plan_id = ?`, string(to), now.UTC(), planID)
		return err
	})
}
