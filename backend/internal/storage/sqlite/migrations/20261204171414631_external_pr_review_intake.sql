-- +goose Up
-- +goose StatementBegin
CREATE TABLE external_pr_admissions (
    id                  TEXT PRIMARY KEY,
    project_id          TEXT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    provider            TEXT NOT NULL DEFAULT 'github',
    host                TEXT NOT NULL DEFAULT 'github.com',
    repo                TEXT NOT NULL,
    pr_number           INTEGER NOT NULL,
    pr_url              TEXT NOT NULL,
    expected_base_sha   TEXT NOT NULL,
    expected_head_sha   TEXT NOT NULL,
    linked_issue        TEXT NOT NULL,
    allowed_actor       TEXT NOT NULL,
    admitted_by         TEXT NOT NULL DEFAULT '',
    admitted_at         TIMESTAMP NOT NULL,
    provider_pr_id      TEXT NOT NULL DEFAULT '',
    pr_state            TEXT NOT NULL DEFAULT 'open'
        CHECK (pr_state IN ('draft', 'open', 'merged', 'closed')),
    is_draft            BOOLEAN NOT NULL DEFAULT FALSE,
    is_merged           BOOLEAN NOT NULL DEFAULT FALSE,
    is_closed           BOOLEAN NOT NULL DEFAULT FALSE,
    live_head_sha       TEXT NOT NULL DEFAULT '',
    live_base_sha       TEXT NOT NULL DEFAULT '',
    live_author         TEXT NOT NULL DEFAULT '',
    live_author_type    TEXT NOT NULL DEFAULT '',
    live_author_id      INTEGER NOT NULL DEFAULT 0,
    pr_title            TEXT NOT NULL DEFAULT '',
    source_branch       TEXT NOT NULL DEFAULT '',
    target_branch       TEXT NOT NULL DEFAULT '',
    review_checkout_path TEXT NOT NULL DEFAULT '',
    observed_at         TIMESTAMP,
    updated_at          TIMESTAMP NOT NULL,
    UNIQUE (pr_url COLLATE NOCASE, expected_head_sha COLLATE NOCASE)
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_external_pr_admissions_project ON external_pr_admissions (project_id, admitted_at DESC);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_external_pr_admissions_pr_url ON external_pr_admissions (pr_url COLLATE NOCASE);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE external_pr_review_runs (
    id                               TEXT PRIMARY KEY,
    admission_id                     TEXT NOT NULL REFERENCES external_pr_admissions (id) ON DELETE CASCADE,
    project_id                       TEXT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    pr_url                           TEXT NOT NULL,
    target_head_sha                  TEXT NOT NULL,
    target_base_sha                  TEXT NOT NULL,
    harness                          TEXT NOT NULL,
    model                            TEXT NOT NULL DEFAULT '',
    effort                           TEXT NOT NULL DEFAULT '',
    interface_mode                   TEXT NOT NULL DEFAULT 'tui',
    trigger_source                   TEXT NOT NULL DEFAULT 'manual',
    review_intent                    TEXT NOT NULL DEFAULT 'initial',
    rereview_reason                  TEXT NOT NULL DEFAULT '',
    requested_by                     TEXT NOT NULL DEFAULT '',
    status                           TEXT NOT NULL DEFAULT 'running'
        CHECK (status IN ('running', 'complete', 'failed', 'cancelled', 'deferred')),
    verdict                          TEXT NOT NULL DEFAULT ''
        CHECK (verdict IN ('', 'approved', 'changes_requested')),
    body                             TEXT NOT NULL DEFAULT '',
    findings_json                    TEXT NOT NULL DEFAULT '[]',
    reviewer_handle_id               TEXT NOT NULL DEFAULT '',
    deferral_reason                  TEXT NOT NULL DEFAULT '',
    deferral_retry_at                TIMESTAMP,
    github_review_id                 TEXT NOT NULL DEFAULT '',
    github_review_state              TEXT NOT NULL DEFAULT '',
    github_review_author             TEXT NOT NULL DEFAULT '',
    github_review_commit_sha         TEXT NOT NULL DEFAULT '',
    github_review_error              TEXT NOT NULL DEFAULT '',
    github_review_request_fingerprint TEXT NOT NULL DEFAULT '',
    github_review_event              TEXT NOT NULL DEFAULT '',
    github_review_expected_actor     TEXT NOT NULL DEFAULT '',
    github_review_pr_author          TEXT NOT NULL DEFAULT '',
    handoff_status                   TEXT NOT NULL DEFAULT '',
    created_at                       TIMESTAMP NOT NULL,
    completed_at                     TIMESTAMP,
    updated_at                       TIMESTAMP NOT NULL
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX idx_external_pr_review_runs_dedupe
    ON external_pr_review_runs (pr_url COLLATE NOCASE, target_head_sha COLLATE NOCASE, review_intent)
    WHERE status IN ('running', 'complete', 'deferred');
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX idx_external_pr_review_runs_one_running
    ON external_pr_review_runs (pr_url COLLATE NOCASE, target_head_sha COLLATE NOCASE)
    WHERE status = 'running';
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_external_pr_review_runs_running
    ON external_pr_review_runs (status, updated_at)
    WHERE status = 'running';
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_external_pr_review_runs_admission
    ON external_pr_review_runs (admission_id, created_at DESC);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_external_pr_review_runs_pending_pub
    ON external_pr_review_runs (github_review_state, completed_at)
    WHERE github_review_event != '' AND github_review_state IN ('PENDING', 'DEGRADED');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_review_runs_pending_pub;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_review_runs_admission;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_review_runs_running;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_review_runs_one_running;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_review_runs_dedupe;
-- +goose StatementEnd
-- +goose StatementBegin
DROP TABLE IF EXISTS external_pr_review_runs;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_admissions_pr_url;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_external_pr_admissions_project;
-- +goose StatementEnd
-- +goose StatementBegin
DROP TABLE IF EXISTS external_pr_admissions;
-- +goose StatementEnd
