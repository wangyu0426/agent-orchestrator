-- +goose Up

-- One durable per-PR revision row coordinates all finding, hold, decision,
-- and allowance writes. It is independent of worker/reviewer session rows.
CREATE TABLE pr_review_finding_ledger (
    provider                       TEXT NOT NULL,
    host                           TEXT NOT NULL,
    repository                     TEXT NOT NULL,
    pr_number                      INTEGER NOT NULL CHECK (pr_number > 0),
    revision                       INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    base_sha                       TEXT NOT NULL DEFAULT '',
    target_sha                     TEXT NOT NULL DEFAULT '',
    policy_owner_id                TEXT NOT NULL DEFAULT '',
    policy_revision                TEXT NOT NULL DEFAULT '',
    policy_digest                  TEXT NOT NULL DEFAULT '',
    policy_json                    TEXT NOT NULL DEFAULT '',
    coverage_revision              INTEGER NOT NULL DEFAULT 0 CHECK (coverage_revision >= 0),
    plan_digest                    TEXT NOT NULL DEFAULT '',
    hold_active                    INTEGER NOT NULL DEFAULT 0 CHECK (hold_active IN (0, 1)),
    hold_reason                    TEXT NOT NULL DEFAULT '',
    decision_basis_json            TEXT NOT NULL DEFAULT '{}',
    owner_request_revision         INTEGER NOT NULL DEFAULT 0 CHECK (owner_request_revision >= 0),
    owner_request_payload_digest   TEXT NOT NULL DEFAULT '',
    legacy_history_unknown         INTEGER NOT NULL DEFAULT 1 CHECK (legacy_history_unknown IN (0, 1)),
    updated_at                     TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (provider, host, repository, pr_number)
);

CREATE TABLE pr_review_finding (
    id                         TEXT PRIMARY KEY,
    provider                   TEXT NOT NULL,
    host                       TEXT NOT NULL,
    repository                 TEXT NOT NULL,
    pr_number                  INTEGER NOT NULL,
    origin                     TEXT NOT NULL CHECK (origin IN ('first_pass', 'late_discovery', 'demonstrated_recurrence', 'unknown_origin')),
    origin_run_id              TEXT NOT NULL,
    origin_head_sha            TEXT NOT NULL,
    origin_policy_owner_id     TEXT NOT NULL,
    origin_policy_revision     TEXT NOT NULL,
    origin_policy_digest       TEXT NOT NULL,
    rule_id                    TEXT NOT NULL,
    state                      TEXT NOT NULL CHECK (state IN ('open', 'held', 'resolved', 'advisory', 'confirmed', 'rejected', 'deferred')),
    disposition                TEXT NOT NULL CHECK (disposition IN ('blocking', 'advisory', 'hold')),
    finding_json               TEXT NOT NULL,
    evidence_json              TEXT NOT NULL DEFAULT '[]',
    resolution_evidence_json   TEXT NOT NULL DEFAULT '[]',
    previous_finding_id        TEXT NOT NULL DEFAULT '',
    recurrence_count           INTEGER NOT NULL DEFAULT 0 CHECK (recurrence_count >= 0),
    latest_run_id              TEXT NOT NULL,
    latest_head_sha            TEXT NOT NULL,
    latest_policy_revision     TEXT NOT NULL,
    latest_policy_digest       TEXT NOT NULL,
    deferral_policy_id         TEXT NOT NULL DEFAULT '',
    deferral_predicate         TEXT NOT NULL DEFAULT '',
    deferral_containment       TEXT NOT NULL DEFAULT '',
    deferral_expiry            TEXT NOT NULL DEFAULT '',
    deferral_accountable_role  TEXT NOT NULL DEFAULT '',
    deferral_expires_at        TIMESTAMP,
    created_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

CREATE INDEX idx_pr_review_finding_active
    ON pr_review_finding (provider, host, repository, pr_number, state, id);

-- Finding identity, rule, and origin are immutable even if a future writer
-- updates the current projection through a different code path.
-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_identity_immutable
BEFORE UPDATE OF id, provider, host, repository, pr_number, origin, origin_run_id,
    origin_head_sha, origin_policy_owner_id, origin_policy_revision, origin_policy_digest, rule_id
ON pr_review_finding
BEGIN
    SELECT RAISE(ABORT, 'review finding identity and origin are immutable');
END;
-- +goose StatementEnd

-- A finding projection is retained for recurrence and audit history.
-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_no_delete
BEFORE DELETE ON pr_review_finding
BEGIN
    SELECT RAISE(ABORT, 'review findings cannot be deleted');
END;
-- +goose StatementEnd

-- This is the append-only event history. UPDATE and DELETE are prohibited by
-- triggers; mutable current state lives in pr_review_finding / ledger above.
CREATE TABLE pr_review_finding_transition (
    transition_id              TEXT PRIMARY KEY,
    provider                   TEXT NOT NULL,
    host                       TEXT NOT NULL,
    repository                 TEXT NOT NULL,
    pr_number                  INTEGER NOT NULL,
    ledger_revision            INTEGER NOT NULL CHECK (ledger_revision > 0),
    ordinal                    INTEGER NOT NULL CHECK (ordinal >= 0),
    finding_id                 TEXT NOT NULL DEFAULT '',
    transition                 TEXT NOT NULL CHECK (transition IN (
        'new', 'retained', 'resolved', 'reopened', 'advisory', 'held',
        'confirmed', 'rejected', 'deferred', 'assessment', 'owner_request', 'allowance_reserved'
    )),
    previous_finding_id        TEXT NOT NULL DEFAULT '',
    run_id                     TEXT NOT NULL DEFAULT '',
    actor                      TEXT NOT NULL DEFAULT '',
    base_sha                   TEXT NOT NULL DEFAULT '',
    head_sha                   TEXT NOT NULL DEFAULT '',
    policy_owner_id            TEXT NOT NULL DEFAULT '',
    policy_revision            TEXT NOT NULL DEFAULT '',
    policy_digest              TEXT NOT NULL DEFAULT '',
    coverage_revision          INTEGER NOT NULL DEFAULT 0 CHECK (coverage_revision >= 0),
    plan_digest                TEXT NOT NULL DEFAULT '',
    from_state                 TEXT NOT NULL DEFAULT '',
    to_state                   TEXT NOT NULL DEFAULT '',
    evidence_json              TEXT NOT NULL DEFAULT '[]',
    reason                     TEXT NOT NULL DEFAULT '',
    decision_basis_json        TEXT NOT NULL DEFAULT '{}',
    owner_request_revision     INTEGER NOT NULL DEFAULT 0 CHECK (owner_request_revision >= 0),
    owner_request_payload_digest TEXT NOT NULL DEFAULT '',
    transition_payload_json    TEXT NOT NULL DEFAULT '{}',
    created_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (provider, host, repository, pr_number, ledger_revision, ordinal),
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_transition_no_update
BEFORE UPDATE ON pr_review_finding_transition
BEGIN
    SELECT RAISE(ABORT, 'review finding transitions are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_transition_no_delete
BEFORE DELETE ON pr_review_finding_transition
BEGIN
    SELECT RAISE(ABORT, 'review finding transitions are append-only');
END;
-- +goose StatementEnd

-- One accepted assessment per run. Replays with the same digest return this
-- receipt; a different digest for the same run is a conflict.
CREATE TABLE pr_review_finding_submission (
    run_id                     TEXT PRIMARY KEY,
    provider                   TEXT NOT NULL,
    host                       TEXT NOT NULL,
    repository                 TEXT NOT NULL,
    pr_number                  INTEGER NOT NULL,
    base_sha                   TEXT NOT NULL,
    target_sha                 TEXT NOT NULL,
    policy_owner_id            TEXT NOT NULL,
    policy_revision            TEXT NOT NULL,
    policy_digest              TEXT NOT NULL,
    coverage_revision          INTEGER NOT NULL CHECK (coverage_revision >= 0),
    plan_digest                TEXT NOT NULL,
    expected_revision          INTEGER NOT NULL CHECK (expected_revision >= 0),
    ledger_revision            INTEGER NOT NULL CHECK (ledger_revision > 0),
    request_digest             TEXT NOT NULL,
    result_status              TEXT NOT NULL CHECK (result_status IN ('accepted', 'held')),
    result_verdict             TEXT NOT NULL DEFAULT '' CHECK (result_verdict IN ('', 'approved', 'changes_requested')),
    assessment_json            TEXT NOT NULL,
    receipt_json               TEXT NOT NULL,
    created_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

CREATE TABLE pr_review_finding_decision_request (
    provider                   TEXT NOT NULL,
    host                       TEXT NOT NULL,
    repository                 TEXT NOT NULL,
    pr_number                  INTEGER NOT NULL,
    request_revision           INTEGER NOT NULL CHECK (request_revision > 0),
    expected_revision          INTEGER NOT NULL CHECK (expected_revision >= 0),
    ledger_revision            INTEGER NOT NULL CHECK (ledger_revision >= 0),
    target_sha                 TEXT NOT NULL,
    policy_owner_id            TEXT NOT NULL,
    policy_revision            TEXT NOT NULL,
    policy_digest              TEXT NOT NULL,
    coverage_revision          INTEGER NOT NULL CHECK (coverage_revision >= 0),
    plan_digest                TEXT NOT NULL,
    payload_digest             TEXT NOT NULL,
    payload_json               TEXT NOT NULL,
    decision_basis_json        TEXT NOT NULL,
    created_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (provider, host, repository, pr_number, request_revision),
    UNIQUE (provider, host, repository, pr_number, expected_revision),
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

CREATE TABLE pr_review_finding_owner_disposition (
    disposition_id             TEXT PRIMARY KEY,
    provider                   TEXT NOT NULL,
    host                       TEXT NOT NULL,
    repository                 TEXT NOT NULL,
    pr_number                  INTEGER NOT NULL,
    finding_id                 TEXT NOT NULL,
    request_revision           INTEGER NOT NULL,
    expected_revision          INTEGER NOT NULL CHECK (expected_revision >= 0),
    ledger_revision            INTEGER NOT NULL CHECK (ledger_revision > 0),
    target_sha                 TEXT NOT NULL,
    policy_owner_id            TEXT NOT NULL,
    policy_revision            TEXT NOT NULL,
    policy_digest              TEXT NOT NULL,
    coverage_revision          INTEGER NOT NULL CHECK (coverage_revision >= 0),
    plan_digest                TEXT NOT NULL,
    disposition                TEXT NOT NULL CHECK (disposition IN ('confirmed', 'rejected', 'resolved', 'deferred')),
    request_digest             TEXT NOT NULL,
    evidence_json              TEXT NOT NULL,
    decision_basis_json        TEXT NOT NULL,
    reason                     TEXT NOT NULL,
    actor                      TEXT NOT NULL,
    deferral_policy_id         TEXT NOT NULL DEFAULT '',
    deferral_predicate         TEXT NOT NULL DEFAULT '',
    deferral_containment       TEXT NOT NULL DEFAULT '',
    deferral_expiry            TEXT NOT NULL DEFAULT '',
    deferral_accountable_role  TEXT NOT NULL DEFAULT '',
    deferral_expires_at        TIMESTAMP,
    created_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (provider, host, repository, pr_number, request_revision, finding_id),
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

-- Reservation keys and allowance ordinals are scoped to canonical PR and
-- allowance identity, not policy/head/session, so retries and policy changes
-- cannot refund a spent use.
CREATE TABLE pr_review_finding_admission (
    reservation_id             TEXT PRIMARY KEY,
    provider                   TEXT NOT NULL,
    host                       TEXT NOT NULL,
    repository                 TEXT NOT NULL,
    pr_number                  INTEGER NOT NULL,
    allowance_id               TEXT NOT NULL,
    ordinal                    INTEGER NOT NULL CHECK (ordinal > 0),
    configured_limit           INTEGER NOT NULL CHECK (configured_limit > 0),
    run_id                     TEXT NOT NULL,
    target_sha                 TEXT NOT NULL,
    policy_owner_id            TEXT NOT NULL,
    policy_revision            TEXT NOT NULL,
    policy_digest              TEXT NOT NULL,
    packet_digest              TEXT NOT NULL,
    state                      TEXT NOT NULL CHECK (state IN ('reserved', 'committed')),
    ledger_revision            INTEGER NOT NULL CHECK (ledger_revision > 0),
    created_at                 TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (provider, host, repository, pr_number, allowance_id, ordinal),
    UNIQUE (provider, host, repository, pr_number, allowance_id, packet_digest),
    FOREIGN KEY (provider, host, repository, pr_number)
        REFERENCES pr_review_finding_ledger (provider, host, repository, pr_number)
);

-- Decision snapshots, accepted receipts, and allowance reservations are
-- append-only companion records to the transition stream.
-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_submission_no_update
BEFORE UPDATE ON pr_review_finding_submission
BEGIN
    SELECT RAISE(ABORT, 'review finding submissions are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_submission_no_delete
BEFORE DELETE ON pr_review_finding_submission
BEGIN
    SELECT RAISE(ABORT, 'review finding submissions are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_decision_request_no_update
BEFORE UPDATE ON pr_review_finding_decision_request
BEGIN
    SELECT RAISE(ABORT, 'grouped review decision requests are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_decision_request_no_delete
BEFORE DELETE ON pr_review_finding_decision_request
BEGIN
    SELECT RAISE(ABORT, 'grouped review decision requests are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_owner_disposition_no_update
BEFORE UPDATE ON pr_review_finding_owner_disposition
BEGIN
    SELECT RAISE(ABORT, 'review finding owner dispositions are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_owner_disposition_no_delete
BEFORE DELETE ON pr_review_finding_owner_disposition
BEGIN
    SELECT RAISE(ABORT, 'review finding owner dispositions are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_admission_no_update
BEFORE UPDATE ON pr_review_finding_admission
BEGIN
    SELECT RAISE(ABORT, 'review finding admissions are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER pr_review_finding_admission_no_delete
BEFORE DELETE ON pr_review_finding_admission
BEGIN
    SELECT RAISE(ABORT, 'review finding admissions are append-only');
END;
-- +goose StatementEnd

-- +goose Down
DROP TABLE pr_review_finding_admission;
DROP TABLE pr_review_finding_owner_disposition;
DROP TABLE pr_review_finding_decision_request;
DROP TABLE pr_review_finding_submission;
DROP TRIGGER pr_review_finding_transition_no_delete;
DROP TRIGGER pr_review_finding_transition_no_update;
DROP TABLE pr_review_finding_transition;
DROP INDEX idx_pr_review_finding_active;
DROP TABLE pr_review_finding;
DROP TABLE pr_review_finding_ledger;
