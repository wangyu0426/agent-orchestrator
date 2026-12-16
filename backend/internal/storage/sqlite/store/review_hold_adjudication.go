package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// ReviewHoldSnapshot is the read-only durable state of one PR's finding ledger,
// active grouped owner request, and immutable adjudication history.
type ReviewHoldSnapshot = reviewledger.HoldSnapshot

// InspectReviewHold reads the durable ledger, active grouped request, transitions,
// and hold adjudications for prURL without performing any side effect.
func (s *Store) InspectReviewHold(ctx context.Context, prURL string) (ReviewHoldSnapshot, error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return ReviewHoldSnapshot{}, err
	}
	ledger, found, err := loadReviewFindingLedger(ctx, s.readDB, key)
	if err != nil {
		return ReviewHoldSnapshot{}, err
	}
	currentHead, headErr := readCurrentPRHead(ctx, s.readDB, prURL)
	if headErr != nil && !errors.Is(headErr, sql.ErrNoRows) {
		return ReviewHoldSnapshot{}, headErr
	}
	if !found {
		ledger = reviewledger.Ledger{Key: key, Findings: map[string]reviewledger.Finding{}}
		ledger.LegacyHistoryUnknown, err = hasLegacyReviewHistory(ctx, s.readDB, key, "")
		if err != nil {
			return ReviewHoldSnapshot{}, err
		}
		return ReviewHoldSnapshot{
			LedgerExists:   false,
			Ledger:         ledger,
			CurrentHeadSHA: currentHead,
		}, nil
	}
	out := ReviewHoldSnapshot{
		LedgerExists:   true,
		Ledger:         ledger,
		CurrentHeadSHA: currentHead,
	}
	if ledger.OwnerRequestRevision > 0 {
		req, reqErr := loadDecisionRequest(ctx, s.readDB, key, ledger.OwnerRequestRevision)
		if reqErr == nil {
			out.DecisionRequest = &req
		} else if !errors.Is(reqErr, sql.ErrNoRows) {
			return ReviewHoldSnapshot{}, reqErr
		}
	}
	page, err := s.ListReviewFindingTransitions(ctx, prURL, 25, nil)
	if err != nil {
		return ReviewHoldSnapshot{}, err
	}
	out.Transitions = page.Items
	adjudications, err := listHoldAdjudications(ctx, s.readDB, key, 25)
	if err != nil {
		return ReviewHoldSnapshot{}, err
	}
	out.Adjudications = adjudications
	return out, nil
}

// RecoverReviewHold atomically verifies the owner hold-recovery preconditions
// against the current durable ledger, records an immutable audit row, and clears
// hold_active without modifying unresolved findings, coverage, budgets, or receipts.
func (s *Store) RecoverReviewHold(ctx context.Context, prURL string, input reviewledger.HoldRecoveryInput) (adjudication reviewledger.HoldAdjudication, replay bool, err error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.HoldAdjudication{}, false, err
	}
	if input.AdjudicationID == "" {
		return reviewledger.HoldAdjudication{}, false, fmt.Errorf("%w: adjudication ID is required", reviewledger.ErrInvalid)
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return reviewledger.HoldAdjudication{}, false, err
	}
	defer s.writeMu.Unlock()
	err = s.reviewBudgetTx(ctx, "recover review hold", func(tx *sql.Tx, _ *gen.Queries) error {
		var storedKey reviewledger.Key
		var storedDigest string
		scanErr := tx.QueryRowContext(ctx, `SELECT provider, host, repository, pr_number, request_digest
			FROM pr_review_hold_adjudication WHERE adjudication_id = ?`, input.AdjudicationID).Scan(
			&storedKey.Provider, &storedKey.Host, &storedKey.Repository, &storedKey.Number, &storedDigest)
		if scanErr == nil {
			if storedKey != key {
				return fmt.Errorf("%w: adjudication ID was reused for another canonical PR", reviewledger.ErrConflict)
			}
			digest, digestErr := reviewledger.HoldRecoveryDigest(input)
			if digestErr != nil {
				return digestErr
			}
			if storedDigest != digest {
				return fmt.Errorf("%w: adjudication ID was reused with different content", reviewledger.ErrConflict)
			}
			adjudication, err = loadHoldAdjudication(ctx, tx, input.AdjudicationID)
			if err != nil {
				return err
			}
			replay = true
			return nil
		}
		if !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("read hold adjudication receipt: %w", scanErr)
		}

		current, found, err := loadReviewFindingLedger(ctx, tx, key)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: no structured finding ledger exists", reviewledger.ErrInvalid)
		}
		currentHead, err := readCurrentPRHead(ctx, tx, prURL)
		if err != nil {
			return fmt.Errorf("%w: %w", reviewledger.ErrStale, err)
		}
		if input.CurrentHeadSHA != "" && input.CurrentHeadSHA != currentHead {
			return fmt.Errorf("%w: current PR head %q does not match %q", reviewledger.ErrStale, currentHead, input.CurrentHeadSHA)
		}
		adjudication, err = reviewledger.PrepareHoldRecovery(current, currentHead, input)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE pr_review_finding_ledger
			SET revision = ?, hold_active = 0, hold_reason = '', decision_basis_json = ?, updated_at = CURRENT_TIMESTAMP
			WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND revision = ? AND hold_active = 1`,
			adjudication.LedgerRevision, adjudication.DecisionBasisJSON,
			key.Provider, key.Host, key.Repository, key.Number, adjudication.ExpectedRevision)
		if err != nil {
			return fmt.Errorf("clear hold fence: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: hold recovery lost ledger compare-and-swap", reviewledger.ErrStale)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_review_hold_adjudication (
			adjudication_id, provider, host, repository, pr_number, expected_revision, ledger_revision,
			target_sha, current_head_sha, previous_hold_reason, policy_owner_id, policy_revision,
			policy_digest, coverage_revision, plan_digest, action, evidence_json, decision_basis_json,
			reason, actor, acknowledge_exposure, request_digest
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			adjudication.ID, key.Provider, key.Host, key.Repository, key.Number,
			adjudication.ExpectedRevision, adjudication.LedgerRevision,
			adjudication.TargetSHA, adjudication.CurrentHeadSHA, adjudication.PreviousHoldReason,
			adjudication.PolicyOwnerID, adjudication.PolicyRevision, adjudication.PolicyDigest,
			adjudication.CoverageRevision, adjudication.PlanDigest, adjudication.Action,
			adjudication.EvidenceJSON, adjudication.DecisionBasisJSON, adjudication.Reason,
			adjudication.Actor, boolInt(adjudication.AcknowledgeActiveExposure), adjudication.RequestDigest); err != nil {
			return fmt.Errorf("persist hold adjudication: %w", err)
		}
		return nil
	})
	if err != nil {
		return reviewledger.HoldAdjudication{}, false, err
	}
	return adjudication, replay, nil
}

func loadHoldAdjudication(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (reviewledger.HoldAdjudication, error) {
	var out reviewledger.HoldAdjudication
	var ack int
	err := q.QueryRowContext(ctx, `SELECT adjudication_id, expected_revision, ledger_revision,
		target_sha, current_head_sha, previous_hold_reason, policy_owner_id, policy_revision,
		policy_digest, coverage_revision, plan_digest, action, evidence_json, decision_basis_json,
		reason, actor, acknowledge_exposure, request_digest, created_at
		FROM pr_review_hold_adjudication WHERE adjudication_id = ?`, id).Scan(
		&out.ID, &out.ExpectedRevision, &out.LedgerRevision, &out.TargetSHA, &out.CurrentHeadSHA,
		&out.PreviousHoldReason, &out.PolicyOwnerID, &out.PolicyRevision, &out.PolicyDigest,
		&out.CoverageRevision, &out.PlanDigest, &out.Action, &out.EvidenceJSON, &out.DecisionBasisJSON,
		&out.Reason, &out.Actor, &ack, &out.RequestDigest, &out.CreatedAt)
	if err != nil {
		return reviewledger.HoldAdjudication{}, fmt.Errorf("read hold adjudication: %w", err)
	}
	out.AcknowledgeActiveExposure = ack != 0
	return out, nil
}

func listHoldAdjudications(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, key reviewledger.Key, limit int) ([]reviewledger.HoldAdjudication, error) {
	rows, err := q.QueryContext(ctx, `SELECT adjudication_id, expected_revision, ledger_revision,
		target_sha, current_head_sha, previous_hold_reason, policy_owner_id, policy_revision,
		policy_digest, coverage_revision, plan_digest, action, evidence_json, decision_basis_json,
		reason, actor, acknowledge_exposure, request_digest, created_at
		FROM pr_review_hold_adjudication
		WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?
		ORDER BY ledger_revision DESC LIMIT ?`,
		key.Provider, key.Host, key.Repository, key.Number, limit)
	if err != nil {
		return nil, fmt.Errorf("list hold adjudications: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []reviewledger.HoldAdjudication
	for rows.Next() {
		var item reviewledger.HoldAdjudication
		var ack int
		if err := rows.Scan(
			&item.ID, &item.ExpectedRevision, &item.LedgerRevision, &item.TargetSHA, &item.CurrentHeadSHA,
			&item.PreviousHoldReason, &item.PolicyOwnerID, &item.PolicyRevision, &item.PolicyDigest,
			&item.CoverageRevision, &item.PlanDigest, &item.Action, &item.EvidenceJSON, &item.DecisionBasisJSON,
			&item.Reason, &item.Actor, &ack, &item.RequestDigest, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan hold adjudication: %w", err)
		}
		item.AcknowledgeActiveExposure = ack != 0
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hold adjudications: %w", err)
	}
	return out, nil
}

// LookupReviewFindingOwnerDisposition loads one recorded owner disposition by ID
// along with its grouped request's expected CAS revision, payload digest, and canonical PR key.
func (s *Store) LookupReviewFindingOwnerDisposition(ctx context.Context, dispositionID string) (reviewledger.OwnerDispositionLookup, bool, error) {
	if dispositionID == "" {
		return reviewledger.OwnerDispositionLookup{}, false, nil
	}
	var out reviewledger.OwnerDispositionLookup
	err := s.readDB.QueryRowContext(ctx, `SELECT d.provider, d.host, d.repository, d.pr_number, COALESCE(r.expected_revision, 0), COALESCE(r.payload_digest, '')
		FROM pr_review_finding_owner_disposition d
		LEFT JOIN pr_review_finding_decision_request r
			ON r.provider = d.provider AND r.host = d.host AND r.repository = d.repository AND r.pr_number = d.pr_number AND r.request_revision = d.request_revision
		WHERE d.disposition_id = ?`, dispositionID).Scan(
		&out.Key.Provider, &out.Key.Host, &out.Key.Repository, &out.Key.Number, &out.RequestExpectedRevision, &out.RequestPayloadDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewledger.OwnerDispositionLookup{}, false, nil
	}
	if err != nil {
		return reviewledger.OwnerDispositionLookup{}, false, fmt.Errorf("lookup owner disposition: %w", err)
	}
	disp, err := loadOwnerDisposition(ctx, s.readDB, dispositionID)
	if err != nil {
		return reviewledger.OwnerDispositionLookup{}, false, err
	}
	out.Disposition = disp
	return out, true, nil
}
