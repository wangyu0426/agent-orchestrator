package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// RecordTrustedReviewReceipt persists a cryptographically verified receipt row.
// Replaying the exact same (runID, producerID, receiptSHA256) and payload returns replay=true.
func (s *Store) RecordTrustedReviewReceipt(ctx context.Context, rec domain.TrustedReviewReceiptRecord) (replay bool, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	err = s.reviewBudgetTx(ctx, "record trusted review receipt", func(tx *sql.Tx, _ *gen.Queries) error {
		r, txErr := insertTrustedReviewReceiptTx(ctx, tx, rec)
		replay = r
		return txErr
	})
	return replay, err
}

// RecordTrustedReviewReceipts persists a batch of verified receipt rows inside
// one atomic SQLite transaction so partial failure leaves zero new receipts.
func (s *Store) RecordTrustedReviewReceipts(ctx context.Context, recs []domain.TrustedReviewReceiptRecord) error {
	if len(recs) == 0 {
		return nil
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.reviewBudgetTx(ctx, "record trusted review receipts batch", func(tx *sql.Tx, _ *gen.Queries) error {
		for _, rec := range recs {
			if _, err := insertTrustedReviewReceiptTx(ctx, tx, rec); err != nil {
				return err
			}
		}
		return nil
	})
}

func insertTrustedReviewReceiptTx(ctx context.Context, tx *sql.Tx, rec domain.TrustedReviewReceiptRecord) (bool, error) {
	if rec.RunID == "" || rec.ProducerID == "" || rec.ReceiptSHA256 == "" {
		return false, fmt.Errorf("%w: runId, producerId, and receiptSha256 are required", reviewledger.ErrInvalid)
	}
	var existingPayload, existingSig, existingSource string
	scanErr := tx.QueryRowContext(ctx, `SELECT payload_json, signature_base64, source_kind
		FROM pr_review_trusted_receipt WHERE run_id = ? AND producer_id = ? AND receipt_sha256 = ?`,
		rec.RunID, rec.ProducerID, rec.ReceiptSHA256).Scan(&existingPayload, &existingSig, &existingSource)
	if scanErr == nil {
		if existingPayload != rec.PayloadJSON || existingSig != rec.SignatureBase64 || existingSource != rec.SourceKind {
			return false, fmt.Errorf("%w: trusted receipt %q already recorded with different content", reviewledger.ErrConflict, rec.ReceiptSHA256)
		}
		return true, nil
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		return false, fmt.Errorf("read existing trusted receipt: %w", scanErr)
	}
	_, insertErr := tx.ExecContext(ctx, `INSERT INTO pr_review_trusted_receipt (
		run_id, provider, host, repository, pr_number, pr_url, base_sha, target_sha,
		plan_digest, policy_digest, evidence_plan_id, producer_id, producer_kind, key_id,
		receipt_sha256, subject_sha256, finding_digest, comparison_digest,
		coverage_unit_ids_json, verified_evidence_json, evidence_ids_json,
		active_exposure, contained, signature_alg, signature_base64, payload_json, source_kind
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.RunID, rec.Provider, rec.Host, rec.Repository, rec.PRNumber, rec.PRURL, rec.BaseSHA, rec.TargetSHA,
		rec.PlanDigest, rec.PolicyDigest, rec.EvidencePlanID, rec.ProducerID, rec.ProducerKind, rec.KeyID,
		rec.ReceiptSHA256, rec.SubjectSHA256, rec.FindingDigest, rec.ComparisonDigest,
		rec.CoverageUnitIDsJSON, rec.VerifiedEvidenceJSON, rec.EvidenceIDsJSON,
		boolInt(rec.ActiveExposure), boolInt(rec.Contained), rec.SignatureAlg, rec.SignatureBase64,
		rec.PayloadJSON, rec.SourceKind)
	if insertErr != nil {
		return false, fmt.Errorf("persist trusted receipt: %w", insertErr)
	}
	return false, nil
}

// GetTrustedReviewReceipt loads one persisted receipt record by its primary identity.
func (s *Store) GetTrustedReviewReceipt(ctx context.Context, runID, producerID, receiptSHA256 string) (domain.TrustedReviewReceiptRecord, bool, error) {
	var rec domain.TrustedReviewReceiptRecord
	var activeExposure, contained int
	err := s.readDB.QueryRowContext(ctx, `SELECT run_id, provider, host, repository, pr_number, pr_url,
		base_sha, target_sha, plan_digest, policy_digest, evidence_plan_id, producer_id, producer_kind,
		key_id, receipt_sha256, subject_sha256, finding_digest, comparison_digest,
		coverage_unit_ids_json, verified_evidence_json, evidence_ids_json,
		active_exposure, contained, signature_alg, signature_base64, payload_json, source_kind, created_at
		FROM pr_review_trusted_receipt
		WHERE run_id = ? AND producer_id = ? AND receipt_sha256 = ?`,
		runID, producerID, receiptSHA256).Scan(
		&rec.RunID, &rec.Provider, &rec.Host, &rec.Repository, &rec.PRNumber, &rec.PRURL,
		&rec.BaseSHA, &rec.TargetSHA, &rec.PlanDigest, &rec.PolicyDigest, &rec.EvidencePlanID,
		&rec.ProducerID, &rec.ProducerKind, &rec.KeyID, &rec.ReceiptSHA256, &rec.SubjectSHA256,
		&rec.FindingDigest, &rec.ComparisonDigest, &rec.CoverageUnitIDsJSON, &rec.VerifiedEvidenceJSON,
		&rec.EvidenceIDsJSON, &activeExposure, &contained, &rec.SignatureAlg, &rec.SignatureBase64,
		&rec.PayloadJSON, &rec.SourceKind, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrustedReviewReceiptRecord{}, false, nil
	}
	if err != nil {
		return domain.TrustedReviewReceiptRecord{}, false, fmt.Errorf("read trusted receipt: %w", err)
	}
	rec.ActiveExposure = activeExposure != 0
	rec.Contained = contained != 0
	return rec, true, nil
}

// ListTrustedReviewReceiptsByRun lists persisted receipt rows for a single run.
func (s *Store) ListTrustedReviewReceiptsByRun(ctx context.Context, runID string) ([]domain.TrustedReviewReceiptRecord, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT run_id, provider, host, repository, pr_number, pr_url,
		base_sha, target_sha, plan_digest, policy_digest, evidence_plan_id, producer_id, producer_kind,
		key_id, receipt_sha256, subject_sha256, finding_digest, comparison_digest,
		coverage_unit_ids_json, verified_evidence_json, evidence_ids_json,
		active_exposure, contained, signature_alg, signature_base64, payload_json, source_kind, created_at
		FROM pr_review_trusted_receipt
		WHERE run_id = ?
		ORDER BY created_at ASC, producer_id ASC, receipt_sha256 ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("list trusted receipts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []domain.TrustedReviewReceiptRecord
	for rows.Next() {
		var rec domain.TrustedReviewReceiptRecord
		var activeExposure, contained int
		if err := rows.Scan(
			&rec.RunID, &rec.Provider, &rec.Host, &rec.Repository, &rec.PRNumber, &rec.PRURL,
			&rec.BaseSHA, &rec.TargetSHA, &rec.PlanDigest, &rec.PolicyDigest, &rec.EvidencePlanID,
			&rec.ProducerID, &rec.ProducerKind, &rec.KeyID, &rec.ReceiptSHA256, &rec.SubjectSHA256,
			&rec.FindingDigest, &rec.ComparisonDigest, &rec.CoverageUnitIDsJSON, &rec.VerifiedEvidenceJSON,
			&rec.EvidenceIDsJSON, &activeExposure, &contained, &rec.SignatureAlg, &rec.SignatureBase64,
			&rec.PayloadJSON, &rec.SourceKind, &rec.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan trusted receipt: %w", err)
		}
		rec.ActiveExposure = activeExposure != 0
		rec.Contained = contained != 0
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate trusted receipts: %w", err)
	}
	return out, nil
}
