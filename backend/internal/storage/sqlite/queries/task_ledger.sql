-- name: ListTaskLedgerPendingSessions :many
SELECT id, project_id, issue_id, automation_run_id, client_request_id, workspace_path,
    is_terminated, is_task_preparation, created_at, task_attempt_id
FROM sessions
WHERE task_attempt_id IS NULL AND is_task_preparation = 0
  AND NOT EXISTS (SELECT 1 FROM task_ledger_quarantine q WHERE q.session_id = sessions.id)
ORDER BY created_at, id
LIMIT ?;

-- name: GetTaskLedgerSession :one
SELECT id, project_id, issue_id, automation_run_id, client_request_id, workspace_path,
    is_terminated, is_task_preparation, created_at, task_attempt_id
FROM sessions WHERE id = ?;

-- name: ListTaskLedgerBoundSessions :many
SELECT s.id, s.project_id, s.issue_id, t.project_id AS task_project_id, t.origin_kind, t.origin_key
FROM sessions s
JOIN task_ledger_attempts a ON a.id = s.task_attempt_id
JOIN task_ledger_tasks t ON t.id = a.task_id
ORDER BY s.created_at, s.id;

-- name: ListTaskLedgerLiveSessions :many
SELECT id, project_id, issue_id, workspace_path
FROM sessions WHERE is_terminated = 0 AND is_task_preparation = 0;

-- name: ListTaskLedgerLiveWorktrees :many
SELECT w.session_id, w.worktree_path
FROM session_worktrees w
JOIN sessions s ON s.id = w.session_id
WHERE s.is_terminated = 0 AND s.is_task_preparation = 0;

-- name: GetAutomationRunSession :one
SELECT session_id FROM automation_runs WHERE id = ?;

-- name: GetTaskLedgerTask :one
SELECT * FROM task_ledger_tasks
WHERE project_id = ? AND origin_kind = ? AND origin_key = ?
ORDER BY incarnation DESC
LIMIT 1;

-- name: InsertTaskLedgerTask :exec
INSERT INTO task_ledger_tasks (id, project_id, origin_kind, origin_key, created_at)
VALUES (?, ?, ?, ?, ?);

-- name: GetTaskLedgerAttempt :one
SELECT * FROM task_ledger_attempts WHERE id = ?;

-- name: GetLatestTaskLedgerAttempt :one
SELECT * FROM task_ledger_attempts WHERE task_id = ? ORDER BY ordinal DESC LIMIT 1;

-- name: InsertTaskLedgerAttempt :exec
INSERT INTO task_ledger_attempts (id, task_id, ordinal, predecessor_attempt_id, session_id, reason, evidence, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetTaskLedgerSessionEnd :one
SELECT is_terminated, terminated_at FROM sessions WHERE id = ? AND task_attempt_id = ?;

-- name: SetSessionTaskAttempt :exec
UPDATE sessions SET task_attempt_id = ? WHERE id = ?;

-- name: SetSessionWorktreesTaskAttempt :exec
UPDATE session_worktrees SET task_attempt_id = sqlc.arg(attempt_id)
WHERE session_id = sqlc.arg(session_id) AND task_attempt_id IS NOT sqlc.arg(attempt_id);

-- name: SetSessionPRsTaskAttempt :exec
UPDATE pr SET task_attempt_id = sqlc.arg(attempt_id)
WHERE session_id = sqlc.arg(session_id) AND task_attempt_id IS NOT sqlc.arg(attempt_id);

-- name: BackfillWorktreeTaskAttempts :execrows
UPDATE session_worktrees
SET task_attempt_id = (SELECT s.task_attempt_id FROM sessions s WHERE s.id = session_worktrees.session_id)
WHERE rowid IN (
    SELECT w.rowid FROM session_worktrees w
    JOIN sessions s ON s.id = w.session_id
    WHERE w.task_attempt_id IS NULL AND s.task_attempt_id IS NOT NULL
    ORDER BY w.session_id, w.repo_name
    LIMIT sqlc.arg(batch));

-- name: BackfillPRTaskAttempts :execrows
UPDATE pr
SET task_attempt_id = (SELECT s.task_attempt_id FROM sessions s WHERE s.id = pr.session_id)
WHERE url IN (
    SELECT p.url FROM pr p
    JOIN sessions s ON s.id = p.session_id
    WHERE p.task_attempt_id IS NULL AND s.task_attempt_id IS NOT NULL
    ORDER BY p.url
    LIMIT sqlc.arg(batch));

-- name: ListSessionPRURLs :many
SELECT url FROM pr WHERE session_id = ? ORDER BY url;

-- name: GetActiveTaskLedgerClaim :one
SELECT * FROM task_ledger_claims
WHERE resource_kind = ? AND resource_key = ? AND released_at IS NULL;

-- name: CountTaskLedgerAttemptClaims :one
SELECT COUNT(*) FROM task_ledger_claims WHERE attempt_id = ?;

-- name: InsertTaskLedgerClaim :exec
INSERT INTO task_ledger_claims (attempt_id, resource_kind, resource_key, claimed_at)
VALUES (?, ?, ?, ?);

-- name: ReleaseTaskLedgerClaims :execrows
UPDATE task_ledger_claims SET released_at = ?, release_evidence = ?
WHERE attempt_id = ? AND released_at IS NULL;

-- name: UpsertTaskLedgerQuarantine :exec
INSERT INTO task_ledger_quarantine (session_id, reason, detail, observed_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (session_id) DO UPDATE SET
    reason = excluded.reason, detail = excluded.detail, observed_at = excluded.observed_at;

-- name: GetTaskLedgerQuarantine :one
SELECT * FROM task_ledger_quarantine WHERE session_id = ?;

-- name: ListTaskLedgerQuarantine :many
SELECT * FROM task_ledger_quarantine ORDER BY session_id;

-- name: ClearTaskLedgerQuarantine :execrows
DELETE FROM task_ledger_quarantine;

-- name: CountTaskLedgerSessions :one
SELECT COUNT(*) AS eligible, COUNT(task_attempt_id) AS bound
FROM sessions WHERE is_task_preparation = 0;

-- name: CountTaskLedgerPreparations :one
SELECT COUNT(*) FROM sessions WHERE is_task_preparation = 1;

-- name: CountTaskLedgerSessionMismatches :one
SELECT COUNT(*) FROM sessions s
JOIN task_ledger_attempts a ON a.id = s.task_attempt_id
WHERE a.session_id <> s.id;

-- name: CountTaskLedgerWorktrees :one
SELECT COUNT(*) AS total, COUNT(w.task_attempt_id) AS bound,
    COUNT(CASE WHEN w.task_attempt_id IS NULL AND s.task_attempt_id IS NOT NULL THEN 1 END) AS pending,
    COUNT(CASE WHEN w.task_attempt_id IS NOT NULL AND w.task_attempt_id IS NOT s.task_attempt_id THEN 1 END) AS mismatched
FROM session_worktrees w JOIN sessions s ON s.id = w.session_id;

-- name: CountTaskLedgerPRs :one
SELECT COUNT(*) AS total, COUNT(p.task_attempt_id) AS bound,
    COUNT(CASE WHEN p.task_attempt_id IS NULL AND s.task_attempt_id IS NOT NULL THEN 1 END) AS pending,
    COUNT(CASE WHEN p.task_attempt_id IS NOT NULL AND p.task_attempt_id IS NOT s.task_attempt_id THEN 1 END) AS mismatched
FROM pr p JOIN sessions s ON s.id = p.session_id;

-- name: CountTaskLedgerTasks :one
SELECT COUNT(*) FROM task_ledger_tasks;

-- name: CountTaskLedgerAttempts :one
SELECT COUNT(*) FROM task_ledger_attempts;

-- name: CountTaskLedgerActiveClaims :one
SELECT COUNT(*) FROM task_ledger_claims WHERE released_at IS NULL;

-- name: CountTaskLedgerStaleClaims :one
-- Active claims whose attempt no longer has a live session, or whose PR row is gone.
SELECT COUNT(*) FROM task_ledger_claims c
WHERE c.released_at IS NULL AND (
    NOT EXISTS (SELECT 1 FROM sessions s WHERE s.task_attempt_id = c.attempt_id AND s.is_terminated = 0)
    OR (c.resource_kind = 'pr' AND NOT EXISTS (SELECT 1 FROM pr p WHERE p.url = c.resource_key)));
