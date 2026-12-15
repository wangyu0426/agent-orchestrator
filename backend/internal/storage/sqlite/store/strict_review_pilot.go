package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

// GetStrictPilotControl returns the durable owner stop/rollback state for
// new strict full-review pilot enrollment.
func (s *Store) GetStrictPilotControl(ctx context.Context) (reviewauthority.StrictPilotControl, error) {
	var paused int
	var reason, actor string
	var updatedAt sql.NullTime
	err := s.readDB.QueryRowContext(ctx,
		`SELECT enrollment_paused, reason, actor, updated_at FROM strict_review_pilot_control WHERE id = 1`,
	).Scan(&paused, &reason, &actor, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewauthority.StrictPilotControl{}, nil
	}
	if err != nil {
		return reviewauthority.StrictPilotControl{}, fmt.Errorf("read strict pilot control: %w", err)
	}
	out := reviewauthority.StrictPilotControl{
		EnrollmentPaused: paused != 0,
		Reason:           reason,
		Actor:            actor,
	}
	if updatedAt.Valid {
		ts := updatedAt.Time.UTC()
		out.UpdatedAt = &ts
	}
	return out, nil
}

// SetStrictPilotEnrollmentPaused durably records an owner-authorized stop or
// resume event for new strict pilot enrollment without revoking active policies
// or disturbing in-flight strict runs.
func (s *Store) SetStrictPilotEnrollmentPaused(ctx context.Context, paused bool, actor, reason string, now time.Time) (reviewauthority.StrictPilotControl, error) {
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if actor == "" || reason == "" {
		return reviewauthority.StrictPilotControl{}, fmt.Errorf("%w: actor and authorization reason are required", reviewauthority.ErrInvalid)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	action := "resumed"
	if paused {
		action = "stopped"
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return reviewauthority.StrictPilotControl{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO strict_review_pilot_control (
		id, enrollment_paused, reason, actor, updated_at
	) VALUES (1, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		enrollment_paused = excluded.enrollment_paused,
		reason = excluded.reason,
		actor = excluded.actor,
		updated_at = excluded.updated_at`, boolInt(paused), reason, actor, now); err != nil {
		return reviewauthority.StrictPilotControl{}, fmt.Errorf("persist strict pilot control: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO strict_review_pilot_event (
		action, reason, actor, created_at
	) VALUES (?, ?, ?, ?)`, action, reason, actor, now); err != nil {
		return reviewauthority.StrictPilotControl{}, fmt.Errorf("append strict pilot event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return reviewauthority.StrictPilotControl{}, err
	}
	return reviewauthority.StrictPilotControl{
		EnrollmentPaused: paused,
		Reason:           reason,
		Actor:            actor,
		UpdatedAt:        &now,
	}, nil
}

// HasStrictReviewContinuity reports whether prURL has prior strict runs, a
// finding ledger, or pinned authority that forbids falling back to legacy.
func (s *Store) HasStrictReviewContinuity(ctx context.Context, prURL string) (bool, error) {
	k, canonErr := reviewledger.CanonicalPR(prURL)
	if canonErr == nil && k.Provider == "github" {
		var prior bool
		err := s.readDB.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM review_run WHERE pr_url=? AND review_evidence_json LIKE '%"strictPlanDigest":%')
			OR EXISTS(SELECT 1 FROM pr_review_finding_ledger WHERE provider=? AND host=? AND repository=? AND pr_number=?)
			OR EXISTS(SELECT 1 FROM owner_review_run_authority_pin WHERE pr_url=?)`,
			prURL, k.Provider, k.Host, k.Repository, k.Number, prURL).Scan(&prior)
		if err != nil {
			return false, fmt.Errorf("check strict review continuity: %w", err)
		}
		return prior, nil
	}
	return false, nil
}
