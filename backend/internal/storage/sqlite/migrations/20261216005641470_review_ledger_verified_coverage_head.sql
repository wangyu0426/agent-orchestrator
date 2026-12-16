-- +goose Up
ALTER TABLE pr_review_finding_ledger
    ADD COLUMN verified_coverage_head_sha TEXT NOT NULL DEFAULT '';

-- Backfill the last accepted head SHA for rows that already recorded a
-- verified coverage revision. If no accepted submission matches the recorded
-- coverage_revision (for example, unknown or held coverage), keep '' so
-- regression and baseline gates fail closed.
UPDATE pr_review_finding_ledger
SET verified_coverage_head_sha = COALESCE((
    SELECT s.target_sha
    FROM pr_review_finding_submission s
    WHERE s.provider = pr_review_finding_ledger.provider
      AND s.host = pr_review_finding_ledger.host
      AND s.repository = pr_review_finding_ledger.repository
      AND s.pr_number = pr_review_finding_ledger.pr_number
      AND s.coverage_revision = pr_review_finding_ledger.coverage_revision
      AND s.result_status = 'accepted'
      AND s.target_sha != ''
    ORDER BY s.ledger_revision DESC, s.rowid DESC
    LIMIT 1
), '')
WHERE coverage_revision > 0;

-- +goose Down
ALTER TABLE pr_review_finding_ledger DROP COLUMN verified_coverage_head_sha;
