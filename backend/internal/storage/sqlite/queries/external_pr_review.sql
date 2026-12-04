-- name: InsertExternalPRAdmission :exec
INSERT INTO external_pr_admissions (
    id, project_id, provider, host, repo, pr_number, pr_url,
    expected_base_sha, expected_head_sha, linked_issue, allowed_actor,
    admitted_by, admitted_at, provider_pr_id, pr_state, is_draft, is_merged,
    is_closed, live_head_sha, live_base_sha, live_author, live_author_type,
    live_author_id, pr_title, source_branch, target_branch,
    review_checkout_path, observed_at, updated_at
)
VALUES (
    ?, ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?
);

-- name: GetExternalPRAdmission :one
SELECT * FROM external_pr_admissions WHERE id = ?;

-- name: GetExternalPRAdmissionByPRAndHead :one
SELECT * FROM external_pr_admissions
WHERE pr_url = ? COLLATE NOCASE AND expected_head_sha = ? COLLATE NOCASE;

-- name: ListExternalPRAdmissions :many
SELECT * FROM external_pr_admissions
ORDER BY admitted_at DESC, id DESC;

-- name: ListExternalPRAdmissionsByProject :many
SELECT * FROM external_pr_admissions
WHERE project_id = ?
ORDER BY admitted_at DESC, id DESC;

-- name: UpdateExternalPRAdmissionObservation :execrows
UPDATE external_pr_admissions
SET provider_pr_id = CASE WHEN sqlc.arg(provider_pr_id) != '' THEN sqlc.arg(provider_pr_id) ELSE provider_pr_id END,
    pr_state = sqlc.arg(pr_state),
    is_draft = sqlc.arg(is_draft),
    is_merged = sqlc.arg(is_merged),
    is_closed = sqlc.arg(is_closed),
    live_head_sha = sqlc.arg(live_head_sha),
    live_base_sha = sqlc.arg(live_base_sha),
    live_author = sqlc.arg(live_author),
    live_author_type = sqlc.arg(live_author_type),
    live_author_id = sqlc.arg(live_author_id),
    pr_title = sqlc.arg(pr_title),
    source_branch = sqlc.arg(source_branch),
    target_branch = sqlc.arg(target_branch),
    observed_at = sqlc.arg(observed_at),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id);

-- name: UpdateExternalPRAdmissionCheckoutPath :execrows
UPDATE external_pr_admissions
SET review_checkout_path = ?, updated_at = ?
WHERE id = ?;

-- name: InsertExternalPRReviewRun :exec
INSERT INTO external_pr_review_runs (
    id, admission_id, project_id, pr_url, target_head_sha, target_base_sha,
    harness, model, effort, interface_mode, trigger_source, review_intent,
    rereview_reason, requested_by, status, verdict, body, findings_json,
    reviewer_handle_id, deferral_reason, deferral_retry_at,
    github_review_id, github_review_state, github_review_author,
    github_review_commit_sha, github_review_error,
    github_review_request_fingerprint, github_review_event,
    github_review_expected_actor, github_review_pr_author,
    handoff_status, created_at, completed_at, updated_at
)
VALUES (
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?,
    ?, ?,
    ?, ?,
    ?, ?,
    ?, ?, ?, ?
);

-- name: GetExternalPRReviewRun :one
SELECT * FROM external_pr_review_runs WHERE id = ?;

-- name: GetExternalPRReviewRunByPRHeadIntent :one
SELECT * FROM external_pr_review_runs
WHERE pr_url = ? COLLATE NOCASE AND target_head_sha = ? COLLATE NOCASE AND review_intent = ?
  AND status IN ('running', 'complete', 'deferred')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListExternalPRReviewRunsByAdmission :many
SELECT * FROM external_pr_review_runs
WHERE admission_id = ?
ORDER BY created_at DESC, id DESC;

-- name: ListExternalPRReviewRunsByPRAndHead :many
SELECT * FROM external_pr_review_runs
WHERE pr_url = ? COLLATE NOCASE AND target_head_sha = ? COLLATE NOCASE
ORDER BY created_at DESC, id DESC;

-- name: ListRunningExternalPRReviewRuns :many
SELECT * FROM external_pr_review_runs
WHERE status = 'running'
ORDER BY created_at ASC, id ASC;

-- name: UpdateExternalPRReviewRunHandle :execrows
UPDATE external_pr_review_runs
SET reviewer_handle_id = ?, updated_at = ?
WHERE id = ? AND status = 'running';

-- name: FailExternalPRReviewRun :execrows
UPDATE external_pr_review_runs
SET status = 'failed',
    body = ?,
    github_review_state = CASE WHEN sqlc.arg(github_review_state) != '' THEN sqlc.arg(github_review_state) ELSE github_review_state END,
    github_review_error = CASE WHEN sqlc.arg(github_review_error) != '' THEN sqlc.arg(github_review_error) ELSE github_review_error END,
    handoff_status = CASE WHEN sqlc.arg(handoff_status) != '' THEN sqlc.arg(handoff_status) ELSE handoff_status END,
    completed_at = sqlc.arg(completed_at),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status IN ('running', 'deferred');

-- name: FailRunningExternalPRReviewRun :execrows
UPDATE external_pr_review_runs
SET status = 'failed',
    body = ?,
    completed_at = ?,
    updated_at = ?
WHERE id = ? AND status = 'running';

-- name: UpdateExternalPRReviewRunDeferred :execrows
UPDATE external_pr_review_runs
SET harness = ?, model = ?, effort = ?, deferral_reason = ?, deferral_retry_at = ?, updated_at = ?
WHERE id = ? AND status = 'deferred';

-- name: PromoteDeferredExternalPRReviewRun :execrows
UPDATE external_pr_review_runs
SET status = 'running',
    harness = ?,
    model = ?,
    effort = ?,
    interface_mode = ?,
    deferral_reason = '',
    deferral_retry_at = NULL,
    updated_at = ?
WHERE id = ? AND status = 'deferred';

-- name: CommitExternalPRReviewVerdict :execrows
UPDATE external_pr_review_runs
SET status = 'complete',
    verdict = sqlc.arg(verdict),
    body = sqlc.arg(body),
    findings_json = sqlc.arg(findings_json),
    github_review_state = sqlc.arg(github_review_state),
    github_review_request_fingerprint = sqlc.arg(fingerprint),
    github_review_event = sqlc.arg(github_review_event),
    github_review_expected_actor = sqlc.arg(github_review_expected_actor),
    github_review_pr_author = sqlc.arg(github_review_pr_author),
    handoff_status = sqlc.arg(handoff_status),
    completed_at = sqlc.arg(completed_at),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
  AND status = 'running'
  AND (github_review_request_fingerprint = '' OR github_review_request_fingerprint = sqlc.arg(fingerprint));

-- name: UpdateExternalPRReviewPublication :execrows
UPDATE external_pr_review_runs
SET github_review_id = ?,
    github_review_state = ?,
    github_review_author = ?,
    github_review_commit_sha = ?,
    github_review_error = ?,
    updated_at = ?
WHERE id = ?
  AND github_review_event != ''
  AND github_review_state IN ('PENDING', 'DEGRADED');

-- name: UpdateExternalPRReviewHandoff :execrows
UPDATE external_pr_review_runs
SET handoff_status = ?, updated_at = ?
WHERE id = ? AND status = 'complete';

-- name: ListPendingExternalPRReviewPublications :many
SELECT * FROM external_pr_review_runs
WHERE github_review_event != '' AND github_review_state IN ('PENDING', 'DEGRADED')
ORDER BY completed_at ASC, id ASC;
