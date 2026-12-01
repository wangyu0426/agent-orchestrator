-- +goose Up

CREATE TABLE tracker_scheduled_intakes (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    issue_id TEXT NOT NULL,
    not_before INTEGER NOT NULL,
    harness TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    allow_fallback INTEGER NOT NULL DEFAULT 0 CHECK (allow_fallback IN (0, 1)),
    status TEXT NOT NULL CHECK (status IN ('scheduled', 'pending_quota', 'dispatched', 'cancelled')),
    status_reason TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    last_evaluated_at INTEGER NOT NULL DEFAULT 0,
    dispatched_at INTEGER NOT NULL DEFAULT 0,
    cancelled_at INTEGER NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX idx_tracker_scheduled_intakes_active_issue
    ON tracker_scheduled_intakes (project_id, issue_id)
    WHERE status IN ('scheduled', 'pending_quota');

CREATE INDEX idx_tracker_scheduled_intakes_project_status
    ON tracker_scheduled_intakes (project_id, status, not_before);

-- +goose Down

DROP TABLE tracker_scheduled_intakes;
