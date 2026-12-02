-- name: InsertTrackerScheduledIntake :exec
INSERT INTO tracker_scheduled_intakes (
    id, project_id, issue_id, not_before,
    harness, model, effort, allow_fallback,
    status, status_reason, session_id,
    created_at, updated_at, last_evaluated_at, dispatched_at, cancelled_at,
    assignment_assignee, assignment_confirmed
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetTrackerScheduledIntake :one
SELECT id, project_id, issue_id, not_before,
       harness, model, effort, allow_fallback,
       status, status_reason, session_id,
       created_at, updated_at, last_evaluated_at, dispatched_at, cancelled_at,
       assignment_assignee, assignment_confirmed
FROM tracker_scheduled_intakes
WHERE id = ?;

-- name: GetActiveTrackerScheduledIntakeByIssue :one
SELECT id, project_id, issue_id, not_before,
       harness, model, effort, allow_fallback,
       status, status_reason, session_id,
       created_at, updated_at, last_evaluated_at, dispatched_at, cancelled_at,
       assignment_assignee, assignment_confirmed
FROM tracker_scheduled_intakes
WHERE project_id = ? AND issue_id = ? AND status IN ('scheduled', 'pending_quota');

-- name: ListTrackerScheduledIntakes :many
SELECT id, project_id, issue_id, not_before,
       harness, model, effort, allow_fallback,
       status, status_reason, session_id,
       created_at, updated_at, last_evaluated_at, dispatched_at, cancelled_at,
       assignment_assignee, assignment_confirmed
FROM tracker_scheduled_intakes
ORDER BY not_before ASC, created_at ASC;

-- name: ListTrackerScheduledIntakesByProject :many
SELECT id, project_id, issue_id, not_before,
       harness, model, effort, allow_fallback,
       status, status_reason, session_id,
       created_at, updated_at, last_evaluated_at, dispatched_at, cancelled_at,
       assignment_assignee, assignment_confirmed
FROM tracker_scheduled_intakes
WHERE project_id = ?
ORDER BY not_before ASC, created_at ASC;

-- name: ListActiveTrackerScheduledIntakesByProject :many
SELECT id, project_id, issue_id, not_before,
       harness, model, effort, allow_fallback,
       status, status_reason, session_id,
       created_at, updated_at, last_evaluated_at, dispatched_at, cancelled_at,
       assignment_assignee, assignment_confirmed
FROM tracker_scheduled_intakes
WHERE project_id = ? AND status IN ('scheduled', 'pending_quota')
ORDER BY not_before ASC, created_at ASC;

-- name: UpdateTrackerScheduledIntakeState :exec
UPDATE tracker_scheduled_intakes
SET status = ?,
    status_reason = ?,
    session_id = ?,
    updated_at = ?,
    last_evaluated_at = ?,
    dispatched_at = ?,
    cancelled_at = ?,
    assignment_confirmed = ?
WHERE id = ?;
