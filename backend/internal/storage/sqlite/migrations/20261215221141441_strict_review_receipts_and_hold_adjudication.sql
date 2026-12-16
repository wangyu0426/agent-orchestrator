-- +goose Up

CREATE TABLE pr_review_trusted_receipt (
    run_id                 TEXT NOT NULL,
    provider               TEXT NOT NULL,
    host                   TEXT NOT NULL,
    repository             TEXT NOT NULL,
    pr_number              INTEGER NOT NULL CHECK (pr_number > 0),
    pr_url                 TEXT NOT NULL,
    base_sha               TEXT NOT NULL,
    target_sha             TEXT NOT NULL,
    plan_digest            TEXT NOT NULL,
    policy_digest          TEXT NOT NULL,
    evidence_plan_id       TEXT NOT NULL,
    producer_id            TEXT NOT NULL,
    producer_kind          TEXT NOT NULL,
    key_id                 TEXT NOT NULL,
    receipt_sha256         TEXT NOT NULL,
    subject_sha256         TEXT NOT NULL,
    finding_digest         TEXT NOT NULL DEFAULT '',
    comparison_digest      TEXT NOT NULL DEFAULT '',
    coverage_unit_ids_json TEXT NOT NULL DEFAULT '[]',
    verified_evidence_json TEXT NOT NULL DEFAULT '[]',
    evidence_ids_json      TEXT NOT NULL DEFAULT '[]',
    active_exposure        INTEGER NOT NULL DEFAULT 0 CHECK (active_exposure IN (0, 1)),
    contained              INTEGER NOT NULL DEFAULT 0 CHECK (contained IN (0, 1)),
    signature_alg          TEXT NOT NULL,
    signature_base64       TEXT NOT NULL,
    payload_json           TEXT NOT NULL,
    source_kind            TEXT NOT NULL CHECK (source_kind IN ('external_signed', 'github_checks', 'snapshot_verifier')),
    created_at             TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (run_id, producer_id, receipt_sha256)
);

CREATE INDEX idx_pr_review_trusted_receipt_run
    ON pr_review_trusted_receipt (run_id, created_at ASC, producer_id ASC, receipt_sha256 ASC);

-- +goose StatementBegin
CREATE TRIGGER pr_review_trusted_receipt_no_update
BEFORE UPDATE ON pr_review_trusted_receipt
BEGIN
    SELECT RAISE(ABORT, 'trusted review receipts are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_trusted_receipt_no_delete
BEFORE DELETE ON pr_review_trusted_receipt
BEGIN
    SELECT RAISE(ABORT, 'trusted review receipts are append-only');
END;
-- +goose StatementEnd

CREATE TABLE pr_review_hold_adjudication (
    adjudication_id        TEXT PRIMARY KEY,
    provider               TEXT NOT NULL,
    host                   TEXT NOT NULL,
    repository             TEXT NOT NULL,
    pr_number              INTEGER NOT NULL CHECK (pr_number > 0),
    expected_revision      INTEGER NOT NULL CHECK (expected_revision >= 0),
    ledger_revision        INTEGER NOT NULL CHECK (ledger_revision > 0),
    target_sha             TEXT NOT NULL,
    current_head_sha       TEXT NOT NULL,
    previous_hold_reason   TEXT NOT NULL,
    policy_owner_id        TEXT NOT NULL,
    policy_revision        TEXT NOT NULL,
    policy_digest          TEXT NOT NULL,
    coverage_revision      INTEGER NOT NULL CHECK (coverage_revision >= 0),
    plan_digest            TEXT NOT NULL,
    action                 TEXT NOT NULL CHECK (action IN ('recover_for_rereview')),
    evidence_json          TEXT NOT NULL,
    decision_basis_json    TEXT NOT NULL,
    reason                 TEXT NOT NULL,
    actor                  TEXT NOT NULL,
    acknowledge_exposure   INTEGER NOT NULL DEFAULT 0 CHECK (acknowledge_exposure IN (0, 1)),
    request_digest         TEXT NOT NULL,
    created_at             TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

CREATE INDEX idx_pr_review_hold_adjudication_pr
    ON pr_review_hold_adjudication (provider, host, repository, pr_number, ledger_revision DESC);

-- +goose StatementBegin
CREATE TRIGGER pr_review_hold_adjudication_no_update
BEFORE UPDATE ON pr_review_hold_adjudication
BEGIN
    SELECT RAISE(ABORT, 'review hold adjudications are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_hold_adjudication_no_delete
BEFORE DELETE ON pr_review_hold_adjudication
BEGIN
    SELECT RAISE(ABORT, 'review hold adjudications are append-only');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER pr_review_hold_adjudication_no_delete;
DROP TRIGGER pr_review_hold_adjudication_no_update;
DROP INDEX idx_pr_review_hold_adjudication_pr;
DROP TABLE pr_review_hold_adjudication;
DROP TRIGGER pr_review_trusted_receipt_no_delete;
DROP TRIGGER pr_review_trusted_receipt_no_update;
DROP INDEX idx_pr_review_trusted_receipt_run;
DROP TABLE pr_review_trusted_receipt;
