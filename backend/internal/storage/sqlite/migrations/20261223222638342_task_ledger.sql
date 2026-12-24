-- +goose Up

-- Task ledger: stable task, incarnation and attempt identity bound onto the
-- existing session, worktree and PR rows. The ledger holds identity and write
-- claims only. Sessions and PR facts stay authoritative, and nothing here is a
-- task status or a scheduling input.

CREATE TABLE task_ledger_tasks (
    id          TEXT PRIMARY KEY,
    -- '' for standalone sessions, which have no project.
    project_id  TEXT NOT NULL DEFAULT '',
    origin_kind TEXT NOT NULL CHECK (origin_kind IN ('issue', 'automation_run', 'client_request', 'session')),
    -- The key as first seen. A renamed repository resolves to this row through
    -- repository_renames; the key itself is never rewritten.
    origin_key  TEXT NOT NULL CHECK (origin_key <> ''),
    incarnation INTEGER NOT NULL DEFAULT 1 CHECK (incarnation >= 1),
    created_at  TIMESTAMP NOT NULL,
    UNIQUE (project_id, origin_kind, origin_key, incarnation)
);

CREATE TABLE task_ledger_attempts (
    id                     TEXT PRIMARY KEY,
    task_id                TEXT NOT NULL REFERENCES task_ledger_tasks (id),
    ordinal                INTEGER NOT NULL CHECK (ordinal >= 1),
    -- NULL when no earlier attempt is proven to have ended first.
    predecessor_attempt_id TEXT,
    -- Plain text, not a foreign key: lineage outlives a deleted session.
    session_id             TEXT NOT NULL CHECK (session_id <> ''),
    reason                 TEXT NOT NULL CHECK (reason <> ''),
    evidence               TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMP NOT NULL,
    UNIQUE (task_id, ordinal),
    UNIQUE (task_id, id),
    UNIQUE (predecessor_attempt_id),
    CHECK (predecessor_attempt_id <> id),
    -- A predecessor always belongs to the same task.
    FOREIGN KEY (task_id, predecessor_attempt_id) REFERENCES task_ledger_attempts (task_id, id)
);

-- One row per resource an attempt may write. Released rows stay as history.
CREATE TABLE task_ledger_claims (
    attempt_id       TEXT NOT NULL REFERENCES task_ledger_attempts (id),
    resource_kind    TEXT NOT NULL CHECK (resource_kind IN ('task', 'workspace', 'pr')),
    resource_key     TEXT NOT NULL CHECK (resource_key <> ''),
    claimed_at       TIMESTAMP NOT NULL,
    released_at      TIMESTAMP,
    release_evidence TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (attempt_id, resource_kind, resource_key)
);

-- The exclusive active-write constraint for task, workspace and PR.
CREATE UNIQUE INDEX idx_task_ledger_claims_active
    ON task_ledger_claims (resource_kind, resource_key)
    WHERE released_at IS NULL;

-- Sessions whose identity is conflicting or unknown. They are held, not guessed.
CREATE TABLE task_ledger_quarantine (
    session_id  TEXT PRIMARY KEY REFERENCES sessions (id) ON DELETE CASCADE,
    reason      TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    observed_at TIMESTAMP NOT NULL
);

ALTER TABLE sessions ADD COLUMN task_attempt_id TEXT REFERENCES task_ledger_attempts (id);
ALTER TABLE session_worktrees ADD COLUMN task_attempt_id TEXT REFERENCES task_ledger_attempts (id);
ALTER TABLE pr ADD COLUMN task_attempt_id TEXT REFERENCES task_ledger_attempts (id);

CREATE INDEX idx_sessions_task_ledger_pending
    ON sessions (created_at, id)
    WHERE task_attempt_id IS NULL AND is_task_preparation = 0;
CREATE INDEX idx_session_worktrees_task_ledger_pending
    ON session_worktrees (session_id, repo_name)
    WHERE task_attempt_id IS NULL;
CREATE INDEX idx_pr_task_ledger_pending
    ON pr (url)
    WHERE task_attempt_id IS NULL;

-- Lifecycle transitions compare-and-swap on sessions.revision. A ledger pointer
-- write changes no session fact, so it must not make a transition in flight
-- look stale.
DROP TRIGGER sessions_revision_update;
-- +goose StatementBegin
CREATE TRIGGER sessions_revision_update
AFTER UPDATE ON sessions
WHEN NEW.revision = OLD.revision
    AND NEW.task_attempt_id IS OLD.task_attempt_id
BEGIN
    UPDATE sessions SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;
-- +goose StatementEnd

-- Canonicalizing a PR replaces its row under a new URL and records the old URL
-- as an alias. The claim follows in the same transaction. OR IGNORE: a claim
-- collision must never fail the authoritative PR write; the parity report
-- shows the claim left behind.
-- +goose StatementBegin
CREATE TRIGGER task_ledger_pr_alias_insert
AFTER INSERT ON pr_url_alias
BEGIN
    UPDATE OR IGNORE task_ledger_claims SET resource_key = NEW.canonical_url
    WHERE resource_kind = 'pr' AND resource_key = NEW.alias_url;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER task_ledger_pr_alias_update
AFTER UPDATE OF canonical_url ON pr_url_alias
BEGIN
    UPDATE OR IGNORE task_ledger_claims SET resource_key = NEW.canonical_url
    WHERE resource_kind = 'pr' AND resource_key IN (NEW.alias_url, OLD.canonical_url);
END;
-- +goose StatementEnd

-- +goose Down
-- Refuse once the ledger holds rows: dropping them would lose lineage that
-- cannot be derived again. The failed check rolls everything back, so the
-- migration stays recorded as applied. Earlier builds run on this schema as is.
CREATE TABLE task_ledger_down_guard (
    ledger_rows INTEGER NOT NULL,
    CONSTRAINT task_ledger_must_be_empty CHECK (ledger_rows = 0)
);
INSERT INTO task_ledger_down_guard (ledger_rows)
SELECT (SELECT COUNT(*) FROM task_ledger_tasks) + (SELECT COUNT(*) FROM task_ledger_quarantine);
DROP TABLE task_ledger_down_guard;

DROP TRIGGER task_ledger_pr_alias_update;
DROP TRIGGER task_ledger_pr_alias_insert;
DROP TRIGGER sessions_revision_update;
-- +goose StatementBegin
CREATE TRIGGER sessions_revision_update
AFTER UPDATE ON sessions
WHEN NEW.revision = OLD.revision
BEGIN
    UPDATE sessions SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;
-- +goose StatementEnd
DROP INDEX idx_pr_task_ledger_pending;
DROP INDEX idx_session_worktrees_task_ledger_pending;
DROP INDEX idx_sessions_task_ledger_pending;
ALTER TABLE pr DROP COLUMN task_attempt_id;
ALTER TABLE session_worktrees DROP COLUMN task_attempt_id;
ALTER TABLE sessions DROP COLUMN task_attempt_id;
DROP TABLE task_ledger_quarantine;
DROP TABLE task_ledger_claims;
DROP TABLE task_ledger_attempts;
DROP TABLE task_ledger_tasks;
