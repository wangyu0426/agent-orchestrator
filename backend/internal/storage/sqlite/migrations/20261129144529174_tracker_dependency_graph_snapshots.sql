-- +goose Up

CREATE TABLE tracker_dependency_graph_observations (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    snapshot_json TEXT NOT NULL DEFAULT '',
    last_attempt_at TIMESTAMP NOT NULL,
    last_scan_error TEXT NOT NULL DEFAULT ''
);

-- +goose Down

DROP TABLE tracker_dependency_graph_observations;
