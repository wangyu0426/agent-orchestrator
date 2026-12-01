-- name: UpsertTrackerDependencyGraphSnapshot :exec
INSERT INTO tracker_dependency_graph_observations (project_id, snapshot_json, last_attempt_at, last_scan_error)
VALUES (?, ?, ?, '')
ON CONFLICT (project_id) DO UPDATE SET
    snapshot_json = excluded.snapshot_json,
    last_attempt_at = excluded.last_attempt_at,
    last_scan_error = '';

-- name: RecordTrackerDependencyGraphFailure :exec
INSERT INTO tracker_dependency_graph_observations (project_id, snapshot_json, last_attempt_at, last_scan_error)
VALUES (?, '', ?, ?)
ON CONFLICT (project_id) DO UPDATE SET
    last_attempt_at = excluded.last_attempt_at,
    last_scan_error = excluded.last_scan_error;

-- name: GetTrackerDependencyGraphObservation :one
SELECT snapshot_json, last_attempt_at, last_scan_error
FROM tracker_dependency_graph_observations
WHERE project_id = ?;

-- name: InsertTrackerDependencyGraphOperation :exec
INSERT INTO tracker_dependency_graph_operations (
    operation_id, project_id, repository, identity, plan_hash,
    idempotency_key, state, operation_json, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetTrackerDependencyGraphOperationByKey :one
SELECT operation_id, project_id, repository, identity, plan_hash,
       idempotency_key, state, operation_json, created_at, updated_at
FROM tracker_dependency_graph_operations
WHERE project_id = ? AND idempotency_key = ?;

-- name: GetTrackerDependencyGraphOperationByID :one
SELECT operation_id, project_id, repository, identity, plan_hash,
       idempotency_key, state, operation_json, created_at, updated_at
FROM tracker_dependency_graph_operations
WHERE operation_id = ?;

-- name: UpdateTrackerDependencyGraphOperation :execrows
UPDATE tracker_dependency_graph_operations
SET state = ?, operation_json = ?, updated_at = ?
WHERE operation_id = ? AND state IN ('applying', 'needs_repair');

-- name: TerminateTrackerDependencyGraphOperation :execrows
UPDATE tracker_dependency_graph_operations
SET state = ?, operation_json = ?, updated_at = ?
WHERE operation_id = ? AND state IN ('applying', 'needs_repair');

-- name: ListFencedTrackerDependencyGraphOperations :many
SELECT operation_json
FROM tracker_dependency_graph_operations
WHERE project_id = ? AND state IN ('applying', 'needs_repair', 'quarantined');

-- name: TrimPublishedTrackerDependencyGraphOperations :exec
DELETE FROM tracker_dependency_graph_operations AS operations
WHERE operations.project_id = ? AND operations.state = 'published'
  AND operations.operation_id NOT IN (
      SELECT retained.operation_id
      FROM tracker_dependency_graph_operations AS retained
      WHERE retained.project_id = ? AND retained.state = 'published'
      ORDER BY retained.updated_at DESC
      LIMIT 19
  );
