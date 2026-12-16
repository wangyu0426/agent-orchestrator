-- +goose Up
ALTER TABLE pr_review_finding_ledger
    ADD COLUMN verified_coverage_head_sha TEXT NOT NULL DEFAULT '';

-- Backfill the last qualified full-review head SHA for rows that already
-- recorded a coverage_revision. Qualification requires durable proof across
-- the submission, its assessment transition decision basis, and the strict
-- review_run evidence; unqualified accepted rows or held rows leave '' so
-- regression and baseline gates fail closed.
UPDATE pr_review_finding_ledger
SET verified_coverage_head_sha = COALESCE((
    SELECT s.target_sha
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
    WHERE s.provider = pr_review_finding_ledger.provider
      AND s.host = pr_review_finding_ledger.host
      AND s.repository = pr_review_finding_ledger.repository
      AND s.pr_number = pr_review_finding_ledger.pr_number
      AND s.coverage_revision = pr_review_finding_ledger.coverage_revision
      AND s.result_status = 'accepted'
      AND s.result_verdict IN ('approved', 'changes_requested')
      AND s.target_sha != ''
      AND s.plan_digest != ''
      AND t.head_sha = s.target_sha
      AND r.target_sha = s.target_sha
      AND r.status IN ('complete', 'delivered')
      AND r.verdict = s.result_verdict
      AND json_valid(r.review_evidence_json) = 1
      AND json_extract(r.review_evidence_json, '$.strictPlanDigest') = s.plan_digest
      AND (
          json_type(r.review_evidence_json, '$.reviewPlan') IS NULL
          OR json_extract(r.review_evidence_json, '$.reviewPlan.coverageOutcome') = 'complete'
      )
      AND json_valid(t.decision_basis_json) = 1
      AND json_extract(t.decision_basis_json, '$.Authority.planDigest') = s.plan_digest
      AND json_extract(t.decision_basis_json, '$.Record.Scope') = 'full'
      AND json_extract(t.decision_basis_json, '$.Record.QualificationVersion') = 1
      AND COALESCE(json_extract(t.decision_basis_json, '$.Record.QualificationDigest'), '') != ''
      AND json_extract(t.decision_basis_json, '$.Record.PolicyDigest') = s.policy_digest
      AND json_type(t.decision_basis_json, '$.Record.VerifiedCoverage') = 'array'
      AND json_array_length(t.decision_basis_json, '$.Record.VerifiedCoverage') > 0
      AND COALESCE(json_array_length(t.decision_basis_json, '$.Record.HoldReasons'), 0) = 0
      AND json_extract(t.decision_basis_json, '$.Decision.Verdict') = s.result_verdict
    ORDER BY s.ledger_revision DESC, s.rowid DESC
    LIMIT 1
), '')
WHERE coverage_revision > 0;

-- +goose Down
ALTER TABLE pr_review_finding_ledger DROP COLUMN verified_coverage_head_sha;
