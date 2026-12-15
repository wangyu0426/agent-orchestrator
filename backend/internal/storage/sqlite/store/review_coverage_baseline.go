package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

// GetLatestAcceptedReviewBaseline finds the run that produced the ledger's
// current accepted coverage revision. A held ledger is never an incremental
// baseline, and legacy prose is never promoted into coverage.
func (s *Store) GetLatestAcceptedReviewBaseline(ctx context.Context, ledger reviewledger.Ledger) (domain.ReviewRun, bool, error) {
	if ledger.HoldActive || ledger.CoverageRevision < 1 || ledger.TargetSHA == "" || ledger.PolicyDigest == "" || ledger.Key == (reviewledger.Key{}) {
		return domain.ReviewRun{}, false, nil
	}
	var runID string
	err := s.readDB.QueryRowContext(ctx, `SELECT run_id FROM pr_review_finding_submission
		WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?
			AND coverage_revision = ? AND target_sha = ? AND base_sha = ? AND policy_digest = ? AND result_status = 'accepted'
		ORDER BY ledger_revision DESC, run_id DESC LIMIT 1`,
		ledger.Key.Provider, ledger.Key.Host, ledger.Key.Repository, ledger.Key.Number,
		ledger.CoverageRevision, ledger.TargetSHA, ledger.BaseSHA, ledger.PolicyDigest).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("find accepted review coverage baseline: %w", err)
	}
	run, found, err := s.GetReviewRun(ctx, runID)
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("load accepted review coverage baseline %s: %w", runID, err)
	}
	if !found {
		return domain.ReviewRun{}, false, fmt.Errorf("accepted review coverage baseline %s is missing", runID)
	}
	return run, true, nil
}
