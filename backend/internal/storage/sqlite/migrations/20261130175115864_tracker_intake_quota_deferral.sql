-- +goose Up

CREATE TABLE tracker_intake_quota_deferrals (
    project_id TEXT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    issue_id TEXT NOT NULL,
    route_constraints_json TEXT NOT NULL,
    quota_windows_json TEXT NOT NULL,
    reason TEXT NOT NULL,
    reset_hint_at INTEGER NOT NULL DEFAULT 0,
    next_check_at INTEGER NOT NULL,
    last_quota_observed_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, issue_id)
);

CREATE INDEX idx_tracker_intake_quota_deferrals_next_check
    ON tracker_intake_quota_deferrals (next_check_at);

-- +goose Down

DROP TABLE tracker_intake_quota_deferrals;
