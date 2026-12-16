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
	if ledger.HoldActive || ledger.CoverageRevision < 1 || ledger.VerifiedCoverageHeadSHA == "" || ledger.PolicyDigest == "" || ledger.Key == (reviewledger.Key{}) {
		return domain.ReviewRun{}, false, nil
	}
	var runID string
	err := s.readDB.QueryRowContext(ctx, `SELECT s.run_id
		FROM pr_review_finding_submission s
		JOIN pr_review_finding_transition t
			ON t.provider = s.provider
			AND t.host = s.host
			AND t.repository = s.repository
			AND t.pr_number = s.pr_number
			AND t.ledger_revision = s.ledger_revision
			AND t.ordinal = 0
			AND t.transition = 'assessment'
			AND t.run_id = s.run_id
		JOIN review_run r
			ON r.id = s.run_id
		WHERE s.provider = ? AND s.host = ? AND s.repository = ? AND s.pr_number = ?
			AND s.coverage_revision = ? AND s.target_sha = ?
			AND s.result_status = 'accepted'
			AND s.result_verdict IN ('approved', 'changes_requested')
			AND s.plan_digest != ''
			AND t.head_sha = s.target_sha
			AND r.target_sha = s.target_sha
			AND r.status IN ('complete', 'delivered')
			AND r.verdict = s.result_verdict
			AND json_valid(r.review_evidence_json) = 1
			AND json_extract(r.review_evidence_json, '$.strictPlanDigest') = s.plan_digest
			AND COALESCE(json_extract(r.review_evidence_json, '$.reviewPlan.qualificationProfile'), 'receipt_qualified') != 'structural_only'
			AND (json_type(r.review_evidence_json, '$.reviewPlan') IS NULL OR json_extract(r.review_evidence_json, '$.reviewPlan.coverageOutcome') = 'complete')
			AND json_valid(t.decision_basis_json) = 1
			AND json_extract(t.decision_basis_json, '$.Authority.planDigest') = s.plan_digest
			AND json_extract(t.decision_basis_json, '$.Record.Scope') = 'full'
			AND json_extract(t.decision_basis_json, '$.Record.QualificationVersion') = 1
			AND COALESCE(json_extract(t.decision_basis_json, '$.Record.QualificationProfile'), 'receipt_qualified') != 'structural_only'
			AND COALESCE(json_extract(t.decision_basis_json, '$.Record.QualificationDigest'), '') != ''
			AND json_extract(t.decision_basis_json, '$.Record.PolicyDigest') = s.policy_digest
			AND json_type(t.decision_basis_json, '$.Record.VerifiedCoverage') = 'array'
			AND json_array_length(t.decision_basis_json, '$.Record.VerifiedCoverage') > 0
			AND COALESCE(json_array_length(t.decision_basis_json, '$.Record.HoldReasons'), 0) = 0
			AND json_extract(t.decision_basis_json, '$.Decision.Verdict') = s.result_verdict
		ORDER BY s.ledger_revision DESC, s.run_id DESC LIMIT 1`,
		ledger.Key.Provider, ledger.Key.Host, ledger.Key.Repository, ledger.Key.Number,
		ledger.CoverageRevision, ledger.VerifiedCoverageHeadSHA).Scan(&runID)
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
