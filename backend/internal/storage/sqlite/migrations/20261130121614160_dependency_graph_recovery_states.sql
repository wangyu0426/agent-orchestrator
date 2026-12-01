-- +goose Up

CREATE TABLE tracker_dependency_graph_operations_recovery (
    operation_id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repository TEXT NOT NULL,
    identity TEXT NOT NULL,
    plan_hash TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('applying', 'needs_repair', 'published', 'cancelled', 'quarantined')),
    operation_json TEXT NOT NULL CHECK (length(operation_json) <= 1048576),
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    UNIQUE (project_id, idempotency_key)
);

INSERT INTO tracker_dependency_graph_operations_recovery (
    operation_id, project_id, repository, identity, plan_hash,
    idempotency_key, state, operation_json, created_at, updated_at
)
SELECT operation_id, project_id, repository, identity, plan_hash,
       idempotency_key, state, operation_json, created_at, updated_at
FROM tracker_dependency_graph_operations;

DROP TABLE tracker_dependency_graph_operations;
ALTER TABLE tracker_dependency_graph_operations_recovery RENAME TO tracker_dependency_graph_operations;

CREATE UNIQUE INDEX tracker_dependency_graph_one_active_operation
    ON tracker_dependency_graph_operations(project_id)
    WHERE state IN ('applying', 'needs_repair');

CREATE INDEX tracker_dependency_graph_operations_recent
    ON tracker_dependency_graph_operations(project_id, updated_at DESC);

-- +goose Down

CREATE TEMP TABLE dependency_graph_recovery_down_guard (ok INTEGER CHECK (ok = 1));
INSERT INTO dependency_graph_recovery_down_guard
SELECT CASE WHEN EXISTS (
    SELECT 1 FROM tracker_dependency_graph_operations
    WHERE state IN ('cancelled', 'quarantined')
) THEN 0 ELSE 1 END;
DROP TABLE dependency_graph_recovery_down_guard;

CREATE TABLE tracker_dependency_graph_operations_legacy (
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

INSERT INTO tracker_dependency_graph_operations_legacy (
    operation_id, project_id, repository, identity, plan_hash,
    idempotency_key, state, operation_json, created_at, updated_at
)
SELECT operation_id, project_id, repository, identity, plan_hash,
       idempotency_key, state, operation_json, created_at, updated_at
FROM tracker_dependency_graph_operations;

DROP TABLE tracker_dependency_graph_operations;
ALTER TABLE tracker_dependency_graph_operations_legacy RENAME TO tracker_dependency_graph_operations;

CREATE UNIQUE INDEX tracker_dependency_graph_one_active_operation
    ON tracker_dependency_graph_operations(project_id)
    WHERE state IN ('applying', 'needs_repair');

CREATE INDEX tracker_dependency_graph_operations_recent
    ON tracker_dependency_graph_operations(project_id, updated_at DESC);
