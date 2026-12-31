-- +goose Up

-- Auto-merge: the switch API's persisted state and its audit trail, the latest gate result per PR (why it has not merged) and the
-- audit trail of every merge attempt. Records outlive sessions and projects so
-- the owner can review them after the fact, so neither table has a foreign key.

CREATE TABLE auto_merge_evaluations (
    pr_url       TEXT PRIMARY KEY CHECK (pr_url <> ''),
    project_id   TEXT NOT NULL,
    session_id   TEXT NOT NULL,
    pr_number    INTEGER NOT NULL,
    head_sha     TEXT NOT NULL,
    gates        TEXT NOT NULL,
    failing_gate TEXT NOT NULL DEFAULT '',
    detail       TEXT NOT NULL DEFAULT '',
    fingerprint  TEXT NOT NULL,
    evaluated_at TIMESTAMP NOT NULL
);

CREATE INDEX idx_auto_merge_evaluations_project ON auto_merge_evaluations (project_id);

CREATE TABLE auto_merge_records (
    id               TEXT PRIMARY KEY,
    project_id       TEXT NOT NULL,
    session_id       TEXT NOT NULL,
    pr_url           TEXT NOT NULL,
    pr_number        INTEGER NOT NULL,
    head_sha         TEXT NOT NULL,
    gates            TEXT NOT NULL,
    outcome          TEXT NOT NULL CHECK (outcome IN ('attempting', 'merged', 'failed', 'unknown')),
    merge_commit_sha TEXT NOT NULL DEFAULT '',
    error            TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMP NOT NULL
);

CREATE INDEX idx_auto_merge_records_project ON auto_merge_records (project_id, created_at);

CREATE TABLE auto_merge_overrides (
    project_id            TEXT PRIMARY KEY,
    project_registered_at TIMESTAMP NOT NULL,
    enabled               INTEGER CHECK (enabled IN (0, 1)),
    paused                INTEGER CHECK (paused IN (0, 1))
);

CREATE TABLE auto_merge_policy_changes (
    id           TEXT PRIMARY KEY,
    project_id   TEXT NOT NULL,
    actor        TEXT NOT NULL,
    target       TEXT NOT NULL CHECK (target IN ('switch', 'config')),
    before_state TEXT NOT NULL,
    after_state  TEXT NOT NULL,
    changed_at   TIMESTAMP NOT NULL
);

CREATE INDEX idx_auto_merge_policy_changes_project ON auto_merge_policy_changes (project_id, changed_at);

-- +goose Down

DROP TABLE auto_merge_policy_changes;
DROP TABLE auto_merge_overrides;

DROP TABLE auto_merge_records;
DROP TABLE auto_merge_evaluations;
