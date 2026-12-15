package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// GetAutoReviewRoundBudget resolves the effective per-PR cap and reports
// whether an owner decision is needed before another automatic review.
func (s *Store) GetAutoReviewRoundBudget(ctx context.Context, prURL, currentHead string, baseLimit int, source string) (domain.AutoReviewRoundBudget, error) {
	if strings.TrimSpace(prURL) == "" {
		return domain.AutoReviewRoundBudget{}, errors.New("pull request URL is required")
	}
	if baseLimit < 1 {
		baseLimit = domain.DefaultAutoReviewRoundLimit
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var budget domain.AutoReviewRoundBudget
	err := s.reviewBudgetTx(ctx, "read automatic review round budget", func(tx *sql.Tx, _ *gen.Queries) error {
		if err := ensureAutoReviewBudgetRow(ctx, tx, prURL, baseLimit, source, time.Now().UTC()); err != nil {
			return err
		}
		var err error
		budget, err = readAutoReviewBudget(ctx, tx, prURL, currentHead)
		return err
	})
	return budget, err
}

// GetStoredAutoReviewRoundBudget reads an existing PR budget without applying
// current configuration. It is used by verdict delivery recovery, where a
// default value must not overwrite a project's effective limit.
func (s *Store) GetStoredAutoReviewRoundBudget(ctx context.Context, prURL, currentHead string) (domain.AutoReviewRoundBudget, error) {
	if strings.TrimSpace(prURL) == "" {
		return domain.AutoReviewRoundBudget{}, errors.New("pull request URL is required")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var budget domain.AutoReviewRoundBudget
	err := s.reviewBudgetTx(ctx, "read stored automatic review round budget", func(tx *sql.Tx, _ *gen.Queries) error {
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM pr_review_round_budget WHERE pr_url = ?`, prURL).Scan(new(int)); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		var err error
		budget, err = readAutoReviewBudget(ctx, tx, prURL, currentHead)
		return err
	})
	return budget, err
}

// TryInsertAutomaticReviewRun atomically reserves the PR's next logical round
// and inserts the review run. Failed executions release the reservation without
// consuming a verdict round.
func (s *Store) TryInsertAutomaticReviewRun(ctx context.Context, run domain.ReviewRun, baseLimit int, source string) (domain.AutoReviewRoundBudget, bool, string, error) {
	if run.TriggerSource != domain.ReviewTriggerAuto {
		return domain.AutoReviewRoundBudget{}, false, "invalid_trigger_source", errors.New("automatic round admission requires an automatic review run")
	}
	if run.PRURL == "" || run.TargetSHA == "" || run.ID == "" {
		return domain.AutoReviewRoundBudget{}, false, "invalid_review_run", errors.New("automatic review run requires id, PR URL, and head SHA")
	}
	if baseLimit < 1 {
		baseLimit = domain.DefaultAutoReviewRoundLimit
	}
	evidenceJSON, err := reviewEvidenceJSON(run)
	if err != nil {
		return domain.AutoReviewRoundBudget{}, false, "", err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var budget domain.AutoReviewRoundBudget
	admitted := false
	reason := ""
	err = s.reviewBudgetTx(ctx, "admit automatic review round", func(tx *sql.Tx, _ *gen.Queries) error {
		if err := checkStrictContinuity(ctx, tx, run); err != nil {
			return err
		}
		now := run.CreatedAt
		if now.IsZero() {
			now = time.Now().UTC()
		}
		if err := ensureAutoReviewBudgetRow(ctx, tx, run.PRURL, baseLimit, source, now); err != nil {
			return err
		}
		var currentHead string
		if err := tx.QueryRowContext(ctx, `SELECT head_sha FROM pr WHERE url = ?`, run.PRURL).Scan(&currentHead); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				reason = "pr_not_tracked"
				return readBudgetForAdmission(ctx, tx, run.PRURL, currentHead, &budget)
			}
			return err
		}
		if currentHead != run.TargetSHA {
			reason = "stale_head"
			return readBudgetForAdmission(ctx, tx, run.PRURL, currentHead, &budget)
		}
		if err := readBudgetForAdmission(ctx, tx, run.PRURL, currentHead, &budget); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM review_run
			WHERE pr_url = ? AND target_sha = ? AND trigger_source = 'auto' AND status = 'running'
		)`, run.PRURL, run.TargetSHA).Scan(&active); err != nil {
			return err
		}
		if active != 0 {
			reason = "review_running"
			return nil
		}
		var reviewed int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pr_review_round WHERE pr_url = ? AND target_sha = ?
		)`, run.PRURL, run.TargetSHA).Scan(&reviewed); err != nil {
			return err
		}
		if reviewed != 0 {
			reason = "already_reviewed_same_head"
			return nil
		}
		if budget.Exhausted || budget.RoundsUsed >= budget.EffectiveLimit {
			reason = "automatic_review_round_limit_reached"
			_, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget
				SET exhausted = 1, exhaustion_reason = CASE WHEN exhaustion_reason = '' THEN ? ELSE exhaustion_reason END,
				updated_at = ? WHERE pr_url = ?`, reason, now, run.PRURL)
			return err
		}
		roundNumber := budget.RoundsUsed + 1
		_, err := tx.ExecContext(ctx, `INSERT INTO review_run (
			id, review_id, session_id, batch_id, harness, trigger_source, pr_url, target_sha,
			status, verdict, body, github_review_id, created_at, auto_inject_review, review_evidence_json
		) VALUES (?, ?, ?, ?, ?, 'auto', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			run.ID, run.ReviewID, run.SessionID, run.BatchID, run.Harness, run.PRURL, run.TargetSHA,
			run.Status, run.Verdict, run.Body, run.GithubReviewID, now, run.AutoInjectReview, evidenceJSON)
		if err != nil {
			if isSQLiteUnique(err) {
				return fmt.Errorf("insert automatic review run: %w", domain.ErrDuplicateReviewRun)
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget
			SET active_run_id = ?, active_head_sha = ?, active_round_number = ?, updated_at = ?
			WHERE pr_url = ? AND exhausted = 0`, run.ID, run.TargetSHA, roundNumber, now, run.PRURL); err != nil {
			return err
		}
		budget.NeedsHuman = false
		budget.Reason = ""
		admitted = true
		return nil
	})
	return budget, admitted, reason, err
}

// SetPRReviewRoundLimit records an owner-authored per-PR override. Raising the
// cap above rounds already used is the explicit authorization that clears a
// previously exhausted state; ordinary config changes cannot clear it.
func (s *Store) SetPRReviewRoundLimit(ctx context.Context, prURL string, limit *int, baseLimit int, source, reason string, now time.Time) (domain.AutoReviewRoundBudget, error) {
	if strings.TrimSpace(prURL) == "" || strings.TrimSpace(reason) == "" {
		return domain.AutoReviewRoundBudget{}, errors.New("pull request URL and authorization reason are required")
	}
	if limit != nil && *limit < 1 {
		return domain.AutoReviewRoundBudget{}, errors.New("automatic review round limit must be a positive integer")
	}
	if baseLimit < 1 {
		baseLimit = domain.DefaultAutoReviewRoundLimit
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var budget domain.AutoReviewRoundBudget
	err := s.reviewBudgetTx(ctx, "authorize automatic review rounds", func(tx *sql.Tx, _ *gen.Queries) error {
		if err := ensureAutoReviewBudgetRow(ctx, tx, prURL, baseLimit, source, now); err != nil {
			return err
		}
		var previous sql.NullInt64
		var used int
		if err := tx.QueryRowContext(ctx, `SELECT limit_override, rounds_used FROM pr_review_round_budget WHERE pr_url = ?`, prURL).Scan(&previous, &used); err != nil {
			return err
		}
		newLimit := baseLimit
		limitSource := source
		var newOverride any
		if limit != nil {
			newLimit = *limit
			limitSource = "pull_request"
			newOverride = *limit
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_review_round_authorization (
			id, pr_url, previous_limit, requested_limit, rounds_used, reason, actor, created_at
		) VALUES (?, ?, ?, ?, ?, ?, 'local-owner', ?)`,
			uuid.NewString(), prURL, nullIntValue(previous), newOverride, used, strings.TrimSpace(reason), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget
			SET limit_override = ?, effective_limit = ?, limit_source = ?,
				exhausted = CASE WHEN rounds_used >= ? THEN 1 WHEN ? THEN 0 ELSE exhausted END,
				exhaustion_reason = CASE WHEN rounds_used >= ? THEN 'automatic_review_round_limit_reached' WHEN ? THEN '' ELSE exhaustion_reason END,
				updated_at = ? WHERE pr_url = ?`,
			newOverride, newLimit, limitSource, newLimit, newLimit > used, newLimit, newLimit > used, now, prURL); err != nil {
			return err
		}
		var currentHead string
		_ = tx.QueryRowContext(ctx, `SELECT head_sha FROM pr WHERE url = ?`, prURL).Scan(&currentHead)
		var err error
		budget, err = readAutoReviewBudget(ctx, tx, prURL, currentHead)
		return err
	})
	return budget, err
}

func (s *Store) reviewBudgetTx(ctx context.Context, what string, fn func(*sql.Tx, *gen.Queries) error) error {
	if q, ok := ctx.Value(conversationProjectionTxKey{}).(*gen.Queries); ok && q != nil {
		return fmt.Errorf("%s cannot run inside a conversation projection transaction", what)
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx, s.qw.WithTx(tx)); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return tx.Commit()
}

func ensureAutoReviewBudgetRow(ctx context.Context, tx *sql.Tx, prURL string, baseLimit int, source string, now time.Time) error {
	if source == "" {
		source = "default"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO pr_review_round_budget (
		pr_url, rounds_used, effective_limit, limit_source, updated_at
	) VALUES (?, (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?), ?, ?, ?)
	ON CONFLICT(pr_url) DO UPDATE SET
		rounds_used = (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = excluded.pr_url),
		effective_limit = CASE WHEN pr_review_round_budget.limit_override IS NULL THEN excluded.effective_limit ELSE pr_review_round_budget.limit_override END,
		limit_source = CASE WHEN pr_review_round_budget.limit_override IS NULL THEN excluded.limit_source ELSE 'pull_request' END,
		exhausted = CASE WHEN pr_review_round_budget.exhausted = 1 OR
			(SELECT COUNT(*) FROM pr_review_round WHERE pr_url = excluded.pr_url) >=
				CASE WHEN pr_review_round_budget.limit_override IS NULL THEN excluded.effective_limit ELSE pr_review_round_budget.limit_override END
			THEN 1 ELSE 0 END,
		exhaustion_reason = CASE WHEN pr_review_round_budget.exhausted = 1 THEN pr_review_round_budget.exhaustion_reason
			WHEN (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = excluded.pr_url) >=
				CASE WHEN pr_review_round_budget.limit_override IS NULL THEN excluded.effective_limit ELSE pr_review_round_budget.limit_override END
			THEN 'automatic_review_round_limit_reached' ELSE '' END,
		updated_at = excluded.updated_at`, prURL, prURL, baseLimit, source, now)
	return err
}

func readBudgetForAdmission(ctx context.Context, tx *sql.Tx, prURL, currentHead string, budget *domain.AutoReviewRoundBudget) error {
	var err error
	*budget, err = readAutoReviewBudget(ctx, tx, prURL, currentHead)
	return err
}

func readAutoReviewBudget(ctx context.Context, tx *sql.Tx, prURL, currentHead string) (domain.AutoReviewRoundBudget, error) {
	var out domain.AutoReviewRoundBudget
	var override sql.NullInt64
	var exhausted int
	if err := tx.QueryRowContext(ctx, `SELECT rounds_used, effective_limit, limit_source, limit_override,
		exhausted, latest_head_sha, latest_verdict, latest_run_id
		FROM pr_review_round_budget WHERE pr_url = ?`, prURL).Scan(
		&out.RoundsUsed, &out.EffectiveLimit, &out.LimitSource, &override, &exhausted,
		&out.LatestHeadSHA, &out.LatestVerdict, &out.LatestReviewRunID); err != nil {
		return domain.AutoReviewRoundBudget{}, err
	}
	if override.Valid {
		value := int(override.Int64)
		out.LimitOverride = &value
	}
	out.Exhausted = exhausted != 0
	if out.Exhausted && (currentHead == "" || currentHead != out.LatestHeadSHA || out.LatestVerdict != domain.VerdictApproved) {
		out.NeedsHuman = true
		out.Reason = fmt.Sprintf("Automatic reviews are paused after %d of %d rounds. Set a higher per-PR limit to authorize continuation.", out.RoundsUsed, out.EffectiveLimit)
	}
	var authorizationReason string
	var authorizationAt sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT reason, created_at FROM pr_review_round_authorization
		WHERE pr_url = ? ORDER BY created_at DESC, id DESC LIMIT 1`, prURL).Scan(&authorizationReason, &authorizationAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.AutoReviewRoundBudget{}, err
	}
	if err == nil {
		out.LatestAuthorizationReason = authorizationReason
		if authorizationAt.Valid {
			at := authorizationAt.Time
			out.LatestAuthorizationAt = &at
		}
	}
	return out, nil
}

func nullIntValue(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func recordAutomaticReviewVerdictTx(ctx context.Context, tx *sql.Tx, run domain.ReviewRun, status domain.ReviewRunStatus, verdict domain.ReviewVerdict) error {
	if run.TriggerSource != domain.ReviewTriggerAuto {
		return nil
	}
	if status == domain.ReviewRunFailed || status == domain.ReviewRunCancelled {
		_, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget
			SET active_run_id = '', active_head_sha = '', active_round_number = 0, updated_at = CURRENT_TIMESTAMP
			WHERE pr_url = ? AND active_run_id = ?`, run.PRURL, run.ID)
		return err
	}
	if (status != domain.ReviewRunComplete && status != domain.ReviewRunDelivered) ||
		(verdict != domain.VerdictApproved && verdict != domain.VerdictChangesRequested) {
		return nil
	}
	if err := recordShadowMissingnessTx(ctx, tx, run); err != nil {
		return err
	}
	var currentHead string
	if err := tx.QueryRowContext(ctx, `SELECT head_sha FROM pr WHERE url = ?`, run.PRURL).Scan(&currentHead); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			currentHead = ""
		} else {
			return err
		}
	}
	if currentHead != run.TargetSHA {
		_, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget
			SET active_run_id = '', active_head_sha = '', active_round_number = 0, updated_at = CURRENT_TIMESTAMP
			WHERE pr_url = ? AND active_run_id = ?`, run.PRURL, run.ID)
		return err
	}
	if err := insertAutoReviewBudgetRowIfMissing(ctx, tx, run.PRURL, domain.DefaultAutoReviewRoundLimit, time.Now().UTC()); err != nil {
		return err
	}
	var roundNumber int
	err := tx.QueryRowContext(ctx, `SELECT active_round_number FROM pr_review_round_budget
		WHERE pr_url = ? AND active_run_id = ?`, run.PRURL, run.ID).Scan(&roundNumber)
	if errors.Is(err, sql.ErrNoRows) || roundNumber < 1 {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(round_number), 0) + 1 FROM pr_review_round WHERE pr_url = ?`, run.PRURL).Scan(&roundNumber); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO pr_review_round (
		pr_url, round_number, review_run_id, target_sha, verdict, created_at
	) VALUES (?, ?, ?, ?, ?, COALESCE((SELECT completed_at FROM review_run WHERE id = ?), (SELECT created_at FROM review_run WHERE id = ?)))`,
		run.PRURL, roundNumber, run.ID, run.TargetSHA, verdict, run.ID, run.ID)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget SET
			rounds_used = (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?),
			latest_run_id = ?, latest_head_sha = ?, latest_verdict = ?,
			exhausted = CASE WHEN exhausted = 1 OR (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?) >= effective_limit THEN 1 ELSE 0 END,
			exhaustion_reason = CASE WHEN exhausted = 1 THEN exhaustion_reason
				WHEN (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?) >= effective_limit THEN 'automatic_review_round_limit_reached' ELSE '' END,
			updated_at = CURRENT_TIMESTAMP
			WHERE pr_url = ?`, run.PRURL, run.ID, run.TargetSHA, verdict, run.PRURL, run.PRURL, run.PRURL); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE pr_review_round_budget
		SET active_run_id = '', active_head_sha = '', active_round_number = 0, updated_at = CURRENT_TIMESTAMP
		WHERE pr_url = ? AND active_run_id = ?`, run.PRURL, run.ID)
	return err
}

func recordShadowMissingnessTx(ctx context.Context, tx *sql.Tx, run domain.ReviewRun) error {
	if run.StrictPlanDigest != "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO review_run_shadow_evaluation
		(run_id,version,kind,missing_reason,recorded_at)
		SELECT id,1,'missing','no_server_selected_full_plan',CURRENT_TIMESTAMP
		FROM review_run
		WHERE id=? AND trigger_source='auto' AND review_evidence_json<>''
		AND json_valid(review_evidence_json)=1 AND json_type(review_evidence_json,'$.strictPlanDigest') IS NULL`, run.ID)
	return err
}

func insertAutoReviewBudgetRowIfMissing(ctx context.Context, tx *sql.Tx, prURL string, defaultLimit int, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO pr_review_round_budget (
		pr_url, rounds_used, effective_limit, limit_source, exhausted, exhaustion_reason, updated_at
	) VALUES (?, (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?), ?, 'default',
		CASE WHEN (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?) >= ? THEN 1 ELSE 0 END,
		CASE WHEN (SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?) >= ? THEN 'automatic_review_round_limit_reached' ELSE '' END,
		?)`, prURL, prURL, defaultLimit, prURL, defaultLimit, prURL, defaultLimit, now)
	return err
}

func clearInactiveAutomaticReviewReservationsTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE pr_review_round_budget
		SET active_run_id = '', active_head_sha = '', active_round_number = 0, updated_at = CURRENT_TIMESTAMP
		WHERE active_run_id IN (SELECT id FROM review_run WHERE status IN ('failed', 'cancelled'))`)
	return err
}
