-- +goose Up

CREATE TABLE tracker_dependency_graph_operations (
    operation_id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repository TEXT NOT NULL,
    identity TEXT NOT NULL,
    plan_hash TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('applying', 'needs_repair', 'published')),
    operation_json TEXT NOT NULL CHECK (length(operation_json) <= 1048576),
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    UNIQUE (project_id, idempotency_key)
);

CREATE UNIQUE INDEX tracker_dependency_graph_one_active_operation
    ON tracker_dependency_graph_operations(project_id)
    WHERE state IN ('applying', 'needs_repair');

CREATE INDEX tracker_dependency_graph_operations_recent
    ON tracker_dependency_graph_operations(project_id, updated_at DESC);

-- +goose Down

DROP INDEX tracker_dependency_graph_operations_recent;
DROP INDEX tracker_dependency_graph_one_active_operation;
DROP TABLE tracker_dependency_graph_operations;
