-- name: GetAutoMergeEvaluation :one
SELECT * FROM auto_merge_evaluations WHERE pr_url = ?;

-- name: UpsertAutoMergeEvaluation :exec
INSERT INTO auto_merge_evaluations (
    pr_url, project_id, session_id, pr_number, head_sha, gates, failing_gate, detail, fingerprint, evaluated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (pr_url) DO UPDATE SET
    project_id = excluded.project_id,
    session_id = excluded.session_id,
    pr_number = excluded.pr_number,
    head_sha = excluded.head_sha,
    gates = excluded.gates,
    failing_gate = excluded.failing_gate,
    detail = excluded.detail,
    fingerprint = excluded.fingerprint,
    evaluated_at = excluded.evaluated_at;

-- name: ListOpenAutoMergeEvaluations :many
SELECT e.* FROM auto_merge_evaluations e
JOIN pr ON pr.url = e.pr_url
WHERE e.project_id = ? AND pr.pr_state IN ('open', 'draft')
ORDER BY e.pr_number, e.pr_url;

-- name: InsertAutoMergeRecord :exec
INSERT INTO auto_merge_records (
    id, project_id, session_id, pr_url, pr_number, head_sha, gates, outcome, merge_commit_sha, error, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: SettleAutoMergeRecord :exec
UPDATE auto_merge_records SET outcome = ?, merge_commit_sha = ?, error = ? WHERE id = ?;

-- name: ListUnsettledAutoMergeRecords :many
SELECT * FROM auto_merge_records
WHERE project_id = ? AND outcome IN ('attempting', 'unknown')
ORDER BY created_at;

-- name: ListAutoMergeRecords :many
SELECT * FROM auto_merge_records
WHERE project_id = ?
ORDER BY created_at DESC, id DESC
LIMIT ?;

-- name: GetAutoMergeOverride :one
SELECT * FROM auto_merge_overrides WHERE project_id = ?;

-- name: UpsertAutoMergeOverride :exec
INSERT INTO auto_merge_overrides (project_id, project_registered_at, enabled, paused)
VALUES (?, ?, ?, ?)
ON CONFLICT (project_id) DO UPDATE SET
    project_registered_at = excluded.project_registered_at,
    enabled = excluded.enabled,
    paused = excluded.paused;

-- name: InsertAutoMergePolicyChange :exec
INSERT INTO auto_merge_policy_changes (id, project_id, actor, target, before_state, after_state, changed_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: ListAutoMergePolicyChanges :many
SELECT * FROM auto_merge_policy_changes
WHERE project_id = ?
ORDER BY changed_at DESC, id DESC
LIMIT ?;
