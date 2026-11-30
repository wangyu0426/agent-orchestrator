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
