-- +goose Up

-- Owner-authorized policy revisions are immutable source records. The current
-- table is only the mutable pointer/status; revisions, authorization events,
-- and run snapshots are protected by append-only triggers below.
CREATE TABLE owner_review_policy_revision (
    project_id              TEXT NOT NULL,
    source_id               TEXT NOT NULL,
    sequence                INTEGER NOT NULL CHECK (sequence > 0),
    owner_id                TEXT NOT NULL,
    policy_revision         TEXT NOT NULL,
    policy_digest           TEXT NOT NULL,
    acceptance_digest       TEXT NOT NULL,
    previous_policy_digest  TEXT NOT NULL DEFAULT '',
    lineage_digest          TEXT NOT NULL,
    policy_json             TEXT NOT NULL CHECK (json_valid(policy_json)),
    acceptance_json         TEXT NOT NULL CHECK (json_valid(acceptance_json)),
    authorization_json      TEXT NOT NULL CHECK (json_valid(authorization_json)),
    created_at              TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, source_id, sequence),
    UNIQUE (project_id, source_id, policy_revision)
);

CREATE TABLE owner_review_policy_current (
    project_id      TEXT NOT NULL,
    source_id       TEXT NOT NULL,
    sequence        INTEGER NOT NULL CHECK (sequence > 0),
    policy_digest   TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
    updated_at      TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, source_id)
);

CREATE TABLE owner_review_policy_event (
    project_id          TEXT NOT NULL,
    source_id           TEXT NOT NULL,
    sequence            INTEGER NOT NULL CHECK (sequence > 0),
    event_type          TEXT NOT NULL CHECK (event_type IN ('registered', 'revoked')),
    policy_digest       TEXT NOT NULL,
    expected_previous_digest TEXT NOT NULL DEFAULT '',
    authorization_json  TEXT NOT NULL CHECK (json_valid(authorization_json)),
    created_at          TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, source_id, sequence, event_type)
);

-- A run pin is the exact serialized, authorized policy/acceptance snapshot
-- plus its lineage. It is separate from reviewer submissions and survives
-- restart, config changes, and old-reader upgrades.
CREATE TABLE owner_review_run_authority_pin (
    run_id              TEXT PRIMARY KEY,
    pr_url              TEXT NOT NULL,
    target_sha          TEXT NOT NULL,
    project_id          TEXT NOT NULL,
    source_id           TEXT NOT NULL,
    sequence            INTEGER NOT NULL CHECK (sequence > 0),
    policy_digest       TEXT NOT NULL,
    acceptance_digest   TEXT NOT NULL,
    lineage_digest      TEXT NOT NULL,
    pin_digest          TEXT NOT NULL,
    snapshot_json       TEXT NOT NULL CHECK (json_valid(snapshot_json)),
    pinned_at           TIMESTAMP NOT NULL
);
CREATE INDEX idx_owner_review_run_authority_pr ON owner_review_run_authority_pin(pr_url, run_id);

-- These tables are audit/source records rather than mutable projections.
-- +goose StatementBegin
CREATE TRIGGER owner_review_policy_revision_no_update
BEFORE UPDATE ON owner_review_policy_revision
BEGIN
    SELECT RAISE(ABORT, 'owner review policy revisions are immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER owner_review_policy_revision_no_delete
BEFORE DELETE ON owner_review_policy_revision
BEGIN
    SELECT RAISE(ABORT, 'owner review policy revisions are immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER owner_review_policy_event_no_update
BEFORE UPDATE ON owner_review_policy_event
BEGIN
    SELECT RAISE(ABORT, 'owner review policy events are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER owner_review_policy_event_no_delete
BEFORE DELETE ON owner_review_policy_event
BEGIN
    SELECT RAISE(ABORT, 'owner review policy events are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER owner_review_run_authority_pin_no_update
BEFORE UPDATE ON owner_review_run_authority_pin
BEGIN
    SELECT RAISE(ABORT, 'owner review run authority pins are immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER owner_review_run_authority_pin_no_delete
BEFORE DELETE ON owner_review_run_authority_pin
BEGIN
    SELECT RAISE(ABORT, 'owner review run authority pins are immutable');
END;
-- +goose StatementEnd

-- +goose Down
DROP TABLE owner_review_run_authority_pin;
DROP TABLE owner_review_policy_event;
DROP TABLE owner_review_policy_current;
DROP TABLE owner_review_policy_revision;
