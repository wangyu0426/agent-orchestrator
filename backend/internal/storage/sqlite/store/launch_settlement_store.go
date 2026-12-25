//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/launchsettle"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// Settlement states.
const (
	LaunchSettling = "settling"
	LaunchFrozen   = "frozen"
	LaunchSettled  = "settled"
)

// LaunchSettlement is the stored settlement of one launch claim.
type LaunchSettlement struct {
	ClaimID string
	State   string
	Owner   string
	Reason  string
}

func requireLiveClaim(ctx context.Context, db gen.DBTX, claimID string) error {
	var state string
	err := db.QueryRowContext(ctx, `SELECT state FROM launch_claims WHERE id = ?`, claimID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state == "released") {
		return launchsettle.ErrNoClaim
	}
	return err
}

func readSettlement(ctx context.Context, db gen.DBTX, claimID string) (LaunchSettlement, bool, error) {
	s := LaunchSettlement{ClaimID: claimID}
	err := db.QueryRowContext(ctx, `SELECT state, owner, reason FROM launch_settlements WHERE claim_id = ?`, claimID).
		Scan(&s.State, &s.Owner, &s.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

// RecordLaunchStep journals one launch boundary against its claim for the
// settlement owner, who must hold an open settlement (BeginLaunchSettlement); a
// competing owner cannot advance the journal. A step needs its predecessor, a retry with identical facts converges, and different facts
// for a journaled step are refused. A frozen or settled launch accepts nothing.
// Journaling never starts, repairs or removes anything.
func (s *Store) RecordLaunchStep(ctx context.Context, fence bootepoch.Fence, claimID, owner string, e launchsettle.Entry, now time.Time) error {
	if strings.TrimSpace(claimID) == "" || strings.TrimSpace(owner) == "" {
		return launchsettle.ErrInvalidEntry
	}
	if err := e.Validate(); err != nil {
		return err
	}
	facts, digest, err := e.Canonical()
	if err != nil {
		return err
	}
	return s.CommitFenced(ctx, fence, "record launch step", func(db gen.DBTX) error {
		if err := requireLiveClaim(ctx, db, claimID); err != nil {
			return err
		}
		st, ok, err := readSettlement(ctx, db, claimID)
		if err != nil {
			return err
		}
		switch {
		case !ok:
			return launchsettle.ErrNotSettleable
		case st.State != LaunchSettling:
			return launchsettle.ErrSettlementClosed
		case st.Owner != owner:
			return launchsettle.ErrCompetingRestore
		}
		var have string
		err = db.QueryRowContext(ctx, `SELECT facts_digest FROM launch_journal WHERE claim_id = ? AND step = ?`,
			claimID, string(e.Step)).Scan(&have)
		switch {
		case err == nil:
			if have != digest {
				return launchsettle.ErrStepConflict
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM launch_journal WHERE claim_id = ?`, claimID).Scan(&count); err != nil {
			return err
		}
		idx := e.Step.Index()
		if count != idx {
			return fmt.Errorf("%w: %s", launchsettle.ErrStepOutOfOrder, e.Step)
		}
		_, err = db.ExecContext(ctx, `
INSERT INTO launch_journal (claim_id, step, seq, facts, facts_digest, recorded_at) VALUES (?, ?, ?, ?, ?, ?)`,
			claimID, string(e.Step), idx+1, facts, digest, now.UTC())
		return err
	})
}

// LaunchJournal returns the journal of a claim in step order.
func (s *Store) LaunchJournal(ctx context.Context, claimID string) ([]launchsettle.Entry, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT step, facts FROM launch_journal WHERE claim_id = ? ORDER BY seq`, claimID)
	if err != nil {
		return nil, fmt.Errorf("read launch journal: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []launchsettle.Entry
	for rows.Next() {
		var step, facts string
		if err := rows.Scan(&step, &facts); err != nil {
			return nil, err
		}
		m, err := launchsettle.ParseFacts(facts)
		if err != nil {
			return nil, err
		}
		out = append(out, launchsettle.Entry{Step: launchsettle.Step(step), Facts: m})
	}
	return out, rows.Err()
}

// GetLaunchSettlement returns the settlement of a claim, if any.
func (s *Store) GetLaunchSettlement(ctx context.Context, claimID string) (LaunchSettlement, bool, error) {
	return readSettlement(ctx, s.readDB, claimID)
}

// BeginLaunchSettlement makes owner the single party allowed to finish a
// launch: the original launcher or one explicit restore. The same owner
// converges; a second owner is refused while the first holds it, so competing
// restores cannot both proceed. A frozen or settled launch is refused.
func (s *Store) BeginLaunchSettlement(ctx context.Context, fence bootepoch.Fence, claimID, owner string, now time.Time) error {
	if strings.TrimSpace(claimID) == "" || strings.TrimSpace(owner) == "" {
		return launchsettle.ErrInvalidEntry
	}
	return s.CommitFenced(ctx, fence, "begin launch settlement", func(db gen.DBTX) error {
		if err := requireLiveClaim(ctx, db, claimID); err != nil {
			return err
		}
		st, ok, err := readSettlement(ctx, db, claimID)
		if err != nil {
			return err
		}
		switch {
		case !ok:
			var claim string
			if err := db.QueryRowContext(ctx, `SELECT state FROM launch_claims WHERE id = ?`, claimID).Scan(&claim); err != nil {
				return err
			}
			if claim != "claimed" {
				// A confirmed claim has no outcome left to settle, so no
				// settlement is opened that SettleLaunch could not finish.
				return launchsettle.ErrNotSettleable
			}
			_, err = db.ExecContext(ctx, `
INSERT INTO launch_settlements (claim_id, state, owner, updated_at) VALUES (?, 'settling', ?, ?)`, claimID, owner, now.UTC())
			return err
		case st.State == LaunchFrozen:
			return launchsettle.ErrFrozen
		case st.State == LaunchSettled:
			return launchsettle.ErrSettlementClosed
		case st.Owner != owner:
			return launchsettle.ErrCompetingRestore
		}
		return nil
	})
}

// FreezeLaunch holds a launch whose partial state cannot be proven, for manual
// repair. The journal, claim and workspace are untouched, and no restore or
// further journaling proceeds. Freezing an already frozen launch converges.
func (s *Store) FreezeLaunch(ctx context.Context, fence bootepoch.Fence, claimID, reason string, now time.Time) error {
	if strings.TrimSpace(claimID) == "" || strings.TrimSpace(reason) == "" {
		return launchsettle.ErrInvalidEntry
	}
	return s.CommitFenced(ctx, fence, "freeze launch", func(db gen.DBTX) error {
		if err := requireLiveClaim(ctx, db, claimID); err != nil {
			return err
		}
		st, ok, err := readSettlement(ctx, db, claimID)
		if err != nil {
			return err
		}
		if ok && st.State == LaunchSettled {
			return launchsettle.ErrSettlementClosed
		}
		_, err = db.ExecContext(ctx, `
INSERT INTO launch_settlements (claim_id, state, owner, reason, updated_at) VALUES (?, 'frozen', '', ?, ?)
ON CONFLICT (claim_id) DO UPDATE SET state = 'frozen', reason = excluded.reason, updated_at = excluded.updated_at
WHERE launch_settlements.state <> 'settled'`, claimID, reason, now.UTC())
		return err
	})
}

// SettleLaunch finishes a launch for the settlement owner once the journal
// reaches a successful run outcome. In the same transaction it confirms the
// launch claim with the journal as receipt, so the claim and the journal never
// disagree. It never settles for a non-owner or a frozen launch.
func (s *Store) SettleLaunch(ctx context.Context, fence bootepoch.Fence, claimID, owner string, now time.Time) error {
	return s.CommitFenced(ctx, fence, "settle launch", func(db gen.DBTX) error {
		st, ok, err := readSettlement(ctx, db, claimID)
		if err != nil {
			return err
		}
		switch {
		case !ok:
			return launchsettle.ErrNotSettleable
		case st.State == LaunchFrozen:
			return launchsettle.ErrFrozen
		case st.State == LaunchSettled && st.Owner == owner:
			return nil
		case st.State != LaunchSettling:
			return launchsettle.ErrSettlementClosed
		case st.Owner != owner:
			return launchsettle.ErrCompetingRestore
		}
		var outcome string
		err = db.QueryRowContext(ctx, `SELECT facts_digest FROM launch_journal WHERE claim_id = ? AND step = ?`,
			claimID, string(launchsettle.StepRunOutcome)).Scan(&outcome)
		if errors.Is(err, sql.ErrNoRows) {
			return launchsettle.ErrNotSettleable
		}
		if err != nil {
			return err
		}
		var facts string
		if err := db.QueryRowContext(ctx, `SELECT facts FROM launch_journal WHERE claim_id = ? AND step = ?`,
			claimID, string(launchsettle.StepRunOutcome)).Scan(&facts); err != nil {
			return err
		}
		m, err := launchsettle.ParseFacts(facts)
		if err != nil {
			return err
		}
		if m[launchsettle.FactOutcome] != "ok" {
			return launchsettle.ErrNotSettleable
		}
		res, err := db.ExecContext(ctx, `
UPDATE launch_claims SET state = 'confirmed', receipt = ?, settled_at = ? WHERE id = ? AND state = 'claimed'`,
			"journal:"+outcome, now.UTC(), claimID)
		if err != nil {
			return err
		}
		if err := requireOneRow(res, launchsettle.ErrNotSettleable); err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
UPDATE launch_settlements SET state = 'settled', updated_at = ? WHERE claim_id = ? AND state = 'settling'`, now.UTC(), claimID)
		return err
	})
}
