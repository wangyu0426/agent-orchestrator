//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// BeginBoot implements bootepoch.Store. It runs under the writer lock and the
// data-dir lock, so two boots cannot both advance from the same epoch.
func (s *Store) BeginBoot(ctx context.Context, incarnation string, floor int64) (bootepoch.Fence, error) {
	if incarnation == "" {
		return bootepoch.Fence{}, errors.New("begin boot epoch: incarnation is required")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var fence bootepoch.Fence
	err := s.inTxDB(ctx, "begin boot epoch", func(_ *gen.Queries, db gen.DBTX) error {
		var epoch, version int64
		err := db.QueryRowContext(ctx, `SELECT epoch, fence_version FROM boot_epoch_state WHERE id = 1`).Scan(&epoch, &version)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			epoch = 0
		case err != nil:
			return err
		case version > bootepoch.FenceVersion:
			return bootepoch.ErrFenceUnsupported
		}
		if epoch > 0 && epoch < floor {
			return fmt.Errorf("stored epoch %d, high-water %d: %w", epoch, floor, bootepoch.ErrEpochRegressed)
		}
		next := max(epoch, floor) + 1
		if _, err := db.ExecContext(ctx, `
INSERT INTO boot_epoch_state (id, epoch, incarnation, fence_version, booted_at) VALUES (1, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET epoch = excluded.epoch, incarnation = excluded.incarnation,
    fence_version = excluded.fence_version, booted_at = excluded.booted_at`,
			next, incarnation, bootepoch.FenceVersion, time.Now().UTC()); err != nil {
			return err
		}
		fence = bootepoch.Fence{Epoch: next, Incarnation: incarnation}
		return nil
	})
	return fence, err
}

// ListScopes implements bootepoch.Store.
func (s *Store) ListScopes(ctx context.Context) ([]bootepoch.Scope, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT scope, state, epoch, reason FROM boot_recovery_scopes ORDER BY scope`)
	if err != nil {
		return nil, fmt.Errorf("list recovery scopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []bootepoch.Scope
	for rows.Next() {
		var sc bootepoch.Scope
		if err := rows.Scan(&sc.Name, &sc.State, &sc.Epoch, &sc.Reason); err != nil {
			return nil, fmt.Errorf("scan recovery scope: %w", err)
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// CheckFence implements bootepoch.Store.
func (s *Store) CheckFence(ctx context.Context, fence bootepoch.Fence) error {
	if !fence.Valid() {
		return bootepoch.ErrStaleEpoch
	}
	var n int
	if err := s.readDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM boot_epoch_state WHERE id = 1 AND epoch = ? AND incarnation = ?`,
		fence.Epoch, fence.Incarnation).Scan(&n); err != nil {
		return fmt.Errorf("check boot epoch: %w", err)
	}
	if n != 1 {
		return bootepoch.ErrStaleEpoch
	}
	return nil
}

// SetScope implements bootepoch.Store, fenced.
func (s *Store) SetScope(ctx context.Context, fence bootepoch.Fence, name, state, reason string) error {
	if state != bootepoch.ScopeUnresolved && state != bootepoch.ScopeResolved {
		return fmt.Errorf("set recovery scope %q: invalid state %q", name, state)
	}
	return s.CommitFenced(ctx, fence, "set recovery scope", func(db gen.DBTX) error {
		_, err := db.ExecContext(ctx, `
INSERT INTO boot_recovery_scopes (scope, state, epoch, reason, updated_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (scope) DO UPDATE SET state = excluded.state, epoch = excluded.epoch,
    reason = excluded.reason, updated_at = excluded.updated_at`,
			name, state, fence.Epoch, reason, time.Now().UTC())
		return err
	})
}

// CommitFenced runs fn in one writer transaction, only while fence is still the
// current epoch and incarnation. The guard is a write, so it takes the SQLite
// write lock before fn runs and a newer boot cannot interleave. A superseded
// writer gets bootepoch.ErrStaleEpoch and commits nothing.
func (s *Store) CommitFenced(ctx context.Context, fence bootepoch.Fence, what string, fn func(gen.DBTX) error) error {
	if !fence.Valid() {
		return fmt.Errorf("%s: %w", what, bootepoch.ErrStaleEpoch)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTxDB(ctx, what, func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("fenced commit needs its own transaction")
		}
		res, err := db.ExecContext(ctx,
			`UPDATE boot_epoch_state SET epoch = epoch WHERE id = 1 AND epoch = ? AND incarnation = ?`,
			fence.Epoch, fence.Incarnation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return bootepoch.ErrStaleEpoch
		}
		return fn(db)
	})
}
