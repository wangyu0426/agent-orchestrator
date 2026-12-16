-- name: UpsertReview :exec
INSERT INTO review (id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (session_id, harness) DO UPDATE SET
    project_id = excluded.project_id,
    pr_url = excluded.pr_url,
    reviewer_handle_id = excluded.reviewer_handle_id,
    agent_session_id = CASE WHEN excluded.agent_session_id != '' THEN excluded.agent_session_id ELSE review.agent_session_id END,
    reviewer_activity_state = CASE WHEN excluded.reviewer_activity_state != '' THEN excluded.reviewer_activity_state ELSE review.reviewer_activity_state END,
    reviewer_launch_id = CASE WHEN excluded.reviewer_launch_id != '' THEN excluded.reviewer_launch_id ELSE review.reviewer_launch_id END,
	interface_mode = excluded.interface_mode,
	provider_conversation_id = CASE WHEN excluded.provider_conversation_id != '' THEN excluded.provider_conversation_id ELSE review.provider_conversation_id END,
	controller_generation = CASE WHEN excluded.controller_generation != '' THEN excluded.controller_generation ELSE review.controller_generation END,
	controller_error = excluded.controller_error,
    is_archived = excluded.is_archived,
    updated_at = excluded.updated_at;

-- name: GetReviewBySession :one
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE session_id = ? ORDER BY updated_at DESC, created_at DESC, id DESC LIMIT 1;

-- name: GetReviewBySessionAndHarness :one
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE session_id = ? AND harness = ?;

-- name: GetReviewByID :one
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE id = ?;

-- name: ListReviewsBySession :many
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE session_id = ? ORDER BY updated_at DESC, created_at DESC, id DESC;

-- name: ListLiveReviewerHandles :many
-- Every review row that currently owns a live TUI reviewer pane, across the
-- whole daemon: reviewer processes have no session row of their own (their
-- identity is this table's reviewer_handle_id), and a reviewer outlives the
-- worker that spawned it, so this is the only way to find one that survived
-- its worker's death.
SELECT id, session_id, harness, reviewer_handle_id
FROM review WHERE reviewer_handle_id != '';

-- name: SetReviewInterfaceMode :execrows
UPDATE review SET interface_mode = ?, reviewer_handle_id = CASE WHEN ? = 'chat' THEN '' ELSE reviewer_handle_id END,
    provider_conversation_id = CASE WHEN ? = 'tui' THEN '' ELSE provider_conversation_id END,
    controller_generation = CASE WHEN ? = 'chat' THEN '' ELSE controller_generation END,
    controller_error = '', updated_at = ? WHERE id = ?;

-- name: RestoreReviewLaunchState :execrows
UPDATE review SET pr_url = ?, interface_mode = ?, reviewer_handle_id = ?, agent_session_id = ?,
    reviewer_activity_state = ?, reviewer_launch_id = ?, provider_conversation_id = ?,
    controller_generation = ?, controller_error = ?, is_archived = ?, updated_at = ? WHERE id = ?;

-- name: ClaimReviewChatController :execrows
UPDATE review SET provider_conversation_id = ?, controller_generation = ?, controller_error = '', updated_at = ?
WHERE id = ? AND interface_mode = 'chat' AND is_archived = FALSE;

-- name: RecordReviewChatControllerError :execrows
UPDATE review SET controller_error = ?, updated_at = ? WHERE id = ? AND interface_mode = 'chat' AND is_archived = FALSE;

-- name: ClearReviewChatController :execrows
UPDATE review SET controller_generation = '', updated_at = ? WHERE id = ? AND interface_mode = 'chat' AND is_archived = FALSE;

-- name: ListRecoverableChatReviews :many
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE interface_mode = 'chat' AND is_archived = FALSE AND provider_conversation_id != '' ORDER BY updated_at, id;

-- name: ClearReviewerHandle :exec
UPDATE review SET reviewer_handle_id = '', updated_at = CURRENT_TIMESTAMP WHERE session_id = ?;

-- name: ClearReviewerHandleByHarness :exec
UPDATE review SET reviewer_handle_id = '', updated_at = CURRENT_TIMESTAMP WHERE session_id = ? AND harness = ?;

-- name: UpdateReviewAgentSessionID :execrows
UPDATE review SET agent_session_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?;

-- name: UpdateReviewActivity :execrows
UPDATE review SET
    agent_session_id = CASE WHEN ? != '' THEN ? ELSE agent_session_id END,
    reviewer_activity_state = CASE WHEN ? != '' THEN ? ELSE reviewer_activity_state END,
    updated_at = CURRENT_TIMESTAMP
WHERE id = ?
  AND ((? != '' AND reviewer_launch_id = ?)
    OR (? = '' AND reviewer_launch_id = ''));

-- name: InsertReviewRun :exec
INSERT INTO review_run (id, review_id, session_id, batch_id, harness, trigger_source, pr_url, target_sha, status, verdict, body, github_review_id, created_at, auto_inject_review, review_evidence_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateReviewRunResult :execrows
UPDATE review_run SET status = ?, verdict = ?, body = ?, github_review_id = ?, auto_inject_review = ?, completed_at = CURRENT_TIMESTAMP WHERE id = ? AND status = 'running' AND github_review_request_fingerprint = '';

-- name: RecordReviewRunAssessment :execrows
INSERT INTO review_run_assessment (run_id, assessment_json)
SELECT ?, ?
WHERE EXISTS (
    SELECT 1 FROM review_run
    WHERE id = ? AND status = 'running' AND verdict = ''
      AND github_review_request_fingerprint = ''
      AND json_valid(review_evidence_json)
      AND json_extract(review_evidence_json, '$.strictPlanDigest') != ''
)
ON CONFLICT (run_id) DO UPDATE SET assessment_json = excluded.assessment_json
WHERE review_run_assessment.assessment_json = excluded.assessment_json;

-- name: GetReviewRunAssessment :one
SELECT assessment_json FROM review_run_assessment WHERE run_id = ?;

-- name: ClaimReviewRunForNativeSubmission :execrows
UPDATE review_run SET github_review_request_fingerprint = ?
WHERE id = ? AND status = 'running'
  AND (github_review_request_fingerprint = '' OR github_review_request_fingerprint = ?);

-- name: ReleaseReviewRunNativeSubmissionClaim :execrows
UPDATE review_run SET github_review_request_fingerprint = ''
WHERE id = ? AND status = 'running' AND github_review_request_fingerprint = ?;

-- name: UpdateReviewRunOutcome :execrows
UPDATE review_run SET status = ?, verdict = ?, body = ?, github_review_id = ?, github_review_state = ?, github_review_author = ?, github_review_commit_sha = ?, github_review_error = ?, github_review_request_fingerprint = ?, auto_inject_review = ?, completed_at = CURRENT_TIMESTAMP WHERE id = ? AND status = 'running' AND (github_review_request_fingerprint = '' OR github_review_request_fingerprint = ?);

-- name: SupersedeStaleRunningReviewRuns :execrows
UPDATE review_run SET status = 'failed', body = ?, completed_at = CURRENT_TIMESTAMP WHERE session_id = ? AND pr_url = ? AND target_sha != ? AND status = 'running' AND verdict = '' AND github_review_request_fingerprint = '';

-- name: CancelRunningReviewRunsBySession :execrows
UPDATE review_run SET status = 'cancelled', body = ?, completed_at = CURRENT_TIMESTAMP WHERE session_id = ? AND status = 'running' AND verdict = '' AND github_review_request_fingerprint = '';

-- name: CancelRunningReviewRunsBySessionAndHarness :execrows
UPDATE review_run SET status = 'cancelled', body = ?, completed_at = CURRENT_TIMESTAMP WHERE session_id = ? AND harness = ? AND status = 'running' AND verdict = '' AND github_review_request_fingerprint = '';

-- name: GetReviewRun :one
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, completed_at, github_review_state, github_review_author, github_review_commit_sha, github_review_error, github_review_request_fingerprint, github_review_event, github_review_comments, github_review_expected_actor, github_review_pr_author, worker_handoff, review_evidence_json
FROM review_run WHERE id = ?;

-- name: GetReviewRunBySessionPRAndSHA :one
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, completed_at, github_review_state, github_review_author, github_review_commit_sha, github_review_error, github_review_request_fingerprint, github_review_event, github_review_comments, github_review_expected_actor, github_review_pr_author, worker_handoff, review_evidence_json
FROM review_run WHERE session_id = ? AND pr_url = ? AND target_sha = ? ORDER BY created_at DESC LIMIT 1;

-- name: GetReviewRunBySessionPRSHAAndHarness :one
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, completed_at, github_review_state, github_review_author, github_review_commit_sha, github_review_error, github_review_request_fingerprint, github_review_event, github_review_comments, github_review_expected_actor, github_review_pr_author, worker_handoff, review_evidence_json
FROM review_run WHERE session_id = ? AND pr_url = ? AND target_sha = ? AND harness = ? ORDER BY created_at DESC LIMIT 1;

-- name: ListReviewRunsBySession :many
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, completed_at, github_review_state, github_review_author, github_review_commit_sha, github_review_error, github_review_request_fingerprint, github_review_event, github_review_comments, github_review_expected_actor, github_review_pr_author, worker_handoff, review_evidence_json
FROM review_run WHERE session_id = ? ORDER BY created_at DESC;

-- name: ListReviewDiagnosticRunsBySessionPR :many
SELECT r.id, r.harness, r.pr_url, r.target_sha, r.verdict, r.review_evidence_json
FROM review_run r
WHERE r.session_id = sqlc.arg(session_id)
  AND lower(r.pr_url) IN (lower(sqlc.arg(pr_url)), lower(sqlc.arg(pr_url_alt_1)), lower(sqlc.arg(pr_url_alt_2)), lower(sqlc.arg(pr_url_alt_3)))
  AND (CAST(sqlc.arg(before_run_id) AS TEXT) = '' OR (r.created_at, r.id) < (
      SELECT cursor.created_at, cursor.id FROM review_run cursor
      WHERE cursor.id = CAST(sqlc.arg(before_run_id) AS TEXT) AND cursor.session_id = sqlc.arg(session_id)
        AND lower(cursor.pr_url) IN (lower(sqlc.arg(pr_url)), lower(sqlc.arg(pr_url_alt_1)), lower(sqlc.arg(pr_url_alt_2)), lower(sqlc.arg(pr_url_alt_3)))
  ))
ORDER BY r.created_at DESC, r.id DESC LIMIT sqlc.arg(page_limit);

-- name: ListRunningReviewRunsBySession :many
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, completed_at, github_review_state, github_review_author, github_review_commit_sha, github_review_error, github_review_request_fingerprint, github_review_event, github_review_comments, github_review_expected_actor, github_review_pr_author, worker_handoff, review_evidence_json
FROM review_run WHERE session_id = ? AND status = 'running' AND verdict = '' ORDER BY created_at DESC;

-- name: ListReviewRunsByBatch :many
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, completed_at, github_review_state, github_review_author, github_review_commit_sha, github_review_error, github_review_request_fingerprint, github_review_event, github_review_comments, github_review_expected_actor, github_review_pr_author, worker_handoff, review_evidence_json
FROM review_run WHERE session_id = ? AND batch_id = ? ORDER BY created_at ASC, id ASC;

-- name: ListCurrentHeadReviewRunsBySession :many
-- AO review passes recorded against each PR's CURRENT head commit. Passes for
-- an earlier head are excluded here so a stale run can never decide the
-- session's Kanban column. The latest same-head pass per (pr, harness) wins,
-- so a superseded retry cannot outvote the rerun that replaced it.
-- failed_auto_runs counts every failed auto pass on that head, the number auto
-- review compares against its retry limit. auto_retry_blocked mirrors the other
-- reasons auto review will not run this head again for this harness: any
-- cancelled pass, or any pass with a verdict, even if a later pass superseded it.
SELECT review_run.id, review_run.harness, review_run.pr_url, review_run.status, review_run.verdict, review_run.body, review_run.created_at,
       COALESCE((
           SELECT failed.body
           FROM review_run failed
           WHERE failed.session_id = review_run.session_id
             AND failed.pr_url = review_run.pr_url
             AND failed.target_sha = review_run.target_sha
             AND failed.harness = review_run.harness
             AND failed.status = 'failed'
             AND failed.trigger_source = 'auto'
             AND failed.body != 'reviewer Chat turn failed: quota_exhausted'
           ORDER BY COALESCE(failed.completed_at, failed.created_at) DESC, failed.created_at DESC, failed.id DESC
           LIMIT 1
       ), '') AS latest_failed_auto_body,
       (
           SELECT COUNT(*)
           FROM review_run failed
           WHERE failed.session_id = review_run.session_id
             AND failed.pr_url = review_run.pr_url
             AND failed.target_sha = review_run.target_sha
             AND failed.status = 'failed'
             AND failed.trigger_source = 'auto'
             AND failed.body != 'reviewer Chat turn failed: quota_exhausted'
       ) AS failed_auto_runs,
       CAST(EXISTS (
           SELECT 1
           FROM review_run settled
           WHERE settled.session_id = review_run.session_id
             AND settled.pr_url = review_run.pr_url
             AND settled.target_sha = review_run.target_sha
             AND settled.harness = review_run.harness
             AND (settled.status = 'cancelled' OR settled.verdict IN ('approved', 'changes_requested'))
       ) AS INTEGER) AS auto_retry_blocked
FROM review_run
JOIN pr ON pr.url = review_run.pr_url
WHERE review_run.session_id = ?
  AND pr.head_sha != ''
  AND review_run.target_sha = pr.head_sha
  AND NOT EXISTS (
      SELECT 1
      FROM review_run newer
      WHERE newer.session_id = review_run.session_id
        AND newer.pr_url = review_run.pr_url
        AND newer.target_sha = review_run.target_sha
        AND newer.harness = review_run.harness
        AND (
            newer.created_at > review_run.created_at
            OR (newer.created_at = review_run.created_at AND newer.id > review_run.id)
        )
  );

-- name: ListCurrentHeadReviewRunsBySessions :many
-- Batch form of ListCurrentHeadReviewRunsBySession for session-list reads.
-- The latest same-head pass per (session, pr, harness) wins, so the board does
-- not read a superseded retry beside the run that replaced it.
WITH wanted_session AS (
    SELECT CAST(j.value AS TEXT) AS session_id
    FROM json_each(?) AS j
)
SELECT review_run.session_id, review_run.id, review_run.harness, review_run.pr_url, review_run.status, review_run.verdict, review_run.body, review_run.created_at,
       COALESCE((
           SELECT failed.body
           FROM review_run failed
           WHERE failed.session_id = review_run.session_id
             AND failed.pr_url = review_run.pr_url
             AND failed.target_sha = review_run.target_sha
             AND failed.harness = review_run.harness
             AND failed.status = 'failed'
             AND failed.trigger_source = 'auto'
             AND failed.body != 'reviewer Chat turn failed: quota_exhausted'
           ORDER BY COALESCE(failed.completed_at, failed.created_at) DESC, failed.created_at DESC, failed.id DESC
           LIMIT 1
       ), '') AS latest_failed_auto_body,
       (
           SELECT COUNT(*)
           FROM review_run failed
           WHERE failed.session_id = review_run.session_id
             AND failed.pr_url = review_run.pr_url
             AND failed.target_sha = review_run.target_sha
             AND failed.status = 'failed'
             AND failed.trigger_source = 'auto'
             AND failed.body != 'reviewer Chat turn failed: quota_exhausted'
       ) AS failed_auto_runs,
       CAST(EXISTS (
           SELECT 1
           FROM review_run settled
           WHERE settled.session_id = review_run.session_id
             AND settled.pr_url = review_run.pr_url
             AND settled.target_sha = review_run.target_sha
             AND settled.harness = review_run.harness
             AND (settled.status = 'cancelled' OR settled.verdict IN ('approved', 'changes_requested'))
       ) AS INTEGER) AS auto_retry_blocked
FROM review_run
JOIN pr ON pr.url = review_run.pr_url
JOIN wanted_session ON wanted_session.session_id = review_run.session_id
WHERE pr.head_sha != ''
  AND review_run.target_sha = pr.head_sha
  AND NOT EXISTS (
      SELECT 1
      FROM review_run newer
      WHERE newer.session_id = review_run.session_id
        AND newer.pr_url = review_run.pr_url
        AND newer.target_sha = review_run.target_sha
        AND newer.harness = review_run.harness
        AND (
            newer.created_at > review_run.created_at
            OR (newer.created_at = review_run.created_at AND newer.id > review_run.id)
        )
  );

-- name: FailUnsubmittedReviewBatchForChatTurn :exec
UPDATE review_run SET
  status = 'failed',
  completed_at = CURRENT_TIMESTAMP,
  body = CASE
    WHEN EXISTS (
      SELECT 1 FROM conversation_turns AS t
      WHERE t.id = sqlc.arg(turn_id) AND t.failure_code = 'quota_exhausted'
    ) THEN 'reviewer Chat turn failed: quota_exhausted'
    WHEN EXISTS (
      SELECT 1 FROM conversation_turns AS t
      WHERE t.id = sqlc.arg(turn_id) AND t.failure_code = 'auth_required'
    ) THEN 'reviewer Chat turn failed: auth_required'
    WHEN EXISTS (
      SELECT 1 FROM conversation_turns AS t
      WHERE t.id = sqlc.arg(turn_id) AND t.failure_code = 'provider_key_missing'
    ) THEN 'reviewer Chat turn failed: provider_key_missing'
    ELSE 'reviewer Chat turn ended without submitting a result'
  END
WHERE status = 'running' AND verdict = '' AND batch_id != ''
  AND EXISTS (
    SELECT 1 FROM conversation_turns AS turn
    JOIN conversation_messages AS message ON message.turn_id = turn.id AND message.conversation_id = turn.conversation_id
    JOIN review ON review.id = turn.handled_by_review_id
    WHERE turn.id = sqlc.arg(turn_id)
      AND turn.state IN ('completed', 'recovered', 'failed', 'interrupted', 'cancelled')
      AND turn.handled_by_review_id = review_run.review_id
      AND turn.controller_generation != '' AND turn.controller_generation = review.controller_generation
      AND review.interface_mode = 'chat'
      AND message.role = 'user' AND message.origin = 'daemon'
      AND message.client_message_id = 'review-batch:' || review_run.batch_id
  );

-- name: ArchiveReviewsBySession :exec
UPDATE review SET is_archived = TRUE, reviewer_handle_id = '', reviewer_launch_id = '',
    controller_generation = '', reviewer_activity_state = 'exited', updated_at = ? WHERE session_id = ?;


-- name: CommitNativeReviewVerdict :execrows
UPDATE review_run
SET status = 'complete', verdict = sqlc.arg(verdict), body = sqlc.arg(body), completed_at = CURRENT_TIMESTAMP,
    github_review_state = 'PENDING', github_review_request_fingerprint = sqlc.arg(fingerprint),
    github_review_event = sqlc.arg(github_review_event), github_review_comments = sqlc.arg(github_review_comments), github_review_expected_actor = sqlc.arg(github_review_expected_actor),
    github_review_pr_author = sqlc.arg(github_review_pr_author), auto_inject_review = sqlc.arg(auto_inject_review), worker_handoff = sqlc.arg(worker_handoff)
WHERE id = sqlc.arg(id) AND status = 'running'
  AND (github_review_request_fingerprint = '' OR github_review_request_fingerprint = sqlc.arg(fingerprint))
  AND EXISTS (
      SELECT 1 FROM pr WHERE pr.url = review_run.pr_url AND pr.session_id = review_run.session_id
        AND pr.head_sha = review_run.target_sha COLLATE NOCASE AND pr.pr_state IN ('open', 'draft')
  );

-- name: UpdateNativeReviewPublication :execrows
UPDATE review_run
SET github_review_id = ?, github_review_state = ?, github_review_author = ?,
    github_review_commit_sha = ?, github_review_error = ?
WHERE id = ? AND github_review_event != '' AND github_review_state IN ('PENDING', 'DEGRADED');

-- name: UpdateNativeReviewHandoff :execrows
UPDATE review_run
SET worker_handoff = sqlc.arg(next_state),
    delivered_at = CASE WHEN sqlc.arg(next_state) = 'delivered' THEN CURRENT_TIMESTAMP ELSE delivered_at END
WHERE id = sqlc.arg(id) AND worker_handoff = sqlc.arg(previous_state) AND status = 'complete'
AND (NOT CAST(sqlc.arg(require_current_head) AS BOOLEAN) OR EXISTS (
      SELECT 1 FROM pr WHERE pr.url = review_run.pr_url AND pr.session_id = review_run.session_id
        AND pr.head_sha = review_run.target_sha COLLATE NOCASE AND pr.pr_state IN ('open', 'draft')
));

-- name: ListPendingNativeReviewPublications :many
SELECT * FROM review_run
WHERE github_review_event != '' AND github_review_state IN ('PENDING', 'DEGRADED')
ORDER BY completed_at, id;

-- name: ListPendingNativeReviewHandoffs :many
SELECT * FROM review_run
WHERE worker_handoff IN ('pending', 'worker_paused', 'worker_quota',
                         'worker_unavailable', 'delivery_deferred', 'target_unverified', 'auto_inject_paused')
   OR (worker_handoff = '' AND verdict = 'changes_requested' AND auto_inject_review
       AND github_review_state = 'DEGRADED' AND github_review_id = ''
       AND github_review_request_fingerprint != ''
       AND github_review_error LIKE 'github review: provider response did not match the requested review: stored PR author % no longer matches provider author %')
ORDER BY completed_at, id;

-- name: ListNativeReviewRunsForPR :many
SELECT * FROM review_run WHERE pr_url = ? AND github_review_event != '';

-- name: GetReviewEvidenceCaptureState :one
SELECT session_id, pr_url, target_sha, base_sha, classification, reason_code, reason, attempt_count, blocked, next_retry_at, last_failed_at, updated_at
FROM review_evidence_capture_state
WHERE session_id = ? AND pr_url = ?;

-- name: UpsertReviewEvidenceCaptureState :exec
INSERT INTO review_evidence_capture_state (
    session_id, pr_url, target_sha, base_sha, classification, reason_code, reason, attempt_count, blocked, next_retry_at, last_failed_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (session_id, pr_url) DO UPDATE SET
    target_sha = excluded.target_sha,
    base_sha = excluded.base_sha,
    classification = excluded.classification,
    reason_code = excluded.reason_code,
    reason = excluded.reason,
    attempt_count = excluded.attempt_count,
    blocked = excluded.blocked,
    next_retry_at = excluded.next_retry_at,
    last_failed_at = excluded.last_failed_at,
    updated_at = excluded.updated_at;

-- name: ClearReviewEvidenceCaptureState :exec
DELETE FROM review_evidence_capture_state
WHERE session_id = ? AND pr_url = ?;

-- name: ListReviewEvidenceCaptureStatesBySession :many
SELECT session_id, pr_url, target_sha, base_sha, classification, reason_code, reason, attempt_count, blocked, next_retry_at, last_failed_at, updated_at
FROM review_evidence_capture_state
WHERE session_id = ?
ORDER BY updated_at DESC, pr_url ASC;

-- name: ListCurrentHeadEvidenceCaptureStatesBySession :many
SELECT s.session_id, s.pr_url, s.target_sha, s.base_sha, s.classification, s.reason_code, s.reason, s.attempt_count, s.blocked, s.next_retry_at, s.last_failed_at, s.updated_at
FROM review_evidence_capture_state s
JOIN pr ON pr.url = s.pr_url
WHERE s.session_id = ?
  AND pr.head_sha != ''
  AND s.target_sha = pr.head_sha
  AND s.base_sha = pr.base_sha;

-- name: ListCurrentHeadEvidenceCaptureStatesBySessions :many
WITH wanted_session AS (
    SELECT CAST(j.value AS TEXT) AS session_id
    FROM json_each(?) AS j
)
SELECT s.session_id, s.pr_url, s.target_sha, s.base_sha, s.classification, s.reason_code, s.reason, s.attempt_count, s.blocked, s.next_retry_at, s.last_failed_at, s.updated_at
FROM review_evidence_capture_state s
JOIN pr ON pr.url = s.pr_url
JOIN wanted_session ON wanted_session.session_id = s.session_id
WHERE pr.head_sha != ''
  AND s.target_sha = pr.head_sha
  AND s.base_sha = pr.base_sha;
