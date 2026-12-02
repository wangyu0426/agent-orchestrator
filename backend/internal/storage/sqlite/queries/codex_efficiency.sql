-- name: GetCodexEfficiencyWatermark :one
SELECT state_json FROM codex_efficiency_watermarks WHERE native_id = ?;

-- name: PutCodexEfficiencyWatermark :exec
INSERT INTO codex_efficiency_watermarks (native_id, state_json) VALUES (?, ?)
ON CONFLICT (native_id) DO UPDATE SET state_json = excluded.state_json;

-- name: GetCodexEfficiencyCursor :one
SELECT state_json FROM codex_efficiency_cursors WHERE file_key = ?;

-- name: PutCodexEfficiencyCursor :exec
INSERT INTO codex_efficiency_cursors (file_key, state_json) VALUES (?, ?)
ON CONFLICT (file_key) DO UPDATE SET state_json = excluded.state_json;

-- name: InsertCodexEfficiencyEvent :exec
INSERT INTO codex_efficiency_events (
    event_key, native_id, turn_id, model, effort, observed_at, kind,
    input_tokens, cached_tokens, output_tokens, reasoning_tokens, duration_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (event_key) DO NOTHING;

-- name: InsertCodexQuotaSnapshot :exec
INSERT INTO codex_efficiency_quota (
    snapshot_key, observed_at, limit_id, window_slot, window_minutes, resets_at, used_percent
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (snapshot_key) DO NOTHING;

-- name: ListCodexQuotaSnapshots :many
SELECT * FROM codex_efficiency_quota
WHERE observed_at >= sqlc.arg(since) AND observed_at < sqlc.arg(until)
ORDER BY observed_at, snapshot_key;

-- name: ListCodexEfficiencySamples :many
SELECT
    native_id, turn_id, model, effort,
    CAST(MIN(observed_at) AS TEXT) AS first_at,
    CAST(MAX(observed_at) AS TEXT) AS last_at,
    COUNT(CASE WHEN kind = 'usage' THEN 1 END) AS usage_events,
    COUNT(CASE WHEN kind = 'gap' THEN 1 END) AS gaps,
    COUNT(CASE WHEN kind = 'started' THEN 1 END) AS started,
    COUNT(CASE WHEN kind = 'configured' THEN 1 END) AS configured,
    COUNT(CASE WHEN kind = 'completed' THEN 1 END) AS completed,
    COUNT(CASE WHEN kind = 'interrupted' THEN 1 END) AS interrupted,
    CAST(COALESCE(SUM(input_tokens), -1) AS INTEGER) AS input_tokens,
    CAST(COALESCE(SUM(cached_tokens), -1) AS INTEGER) AS cached_tokens,
    CAST(COALESCE(SUM(output_tokens), -1) AS INTEGER) AS output_tokens,
    CAST(COALESCE(SUM(reasoning_tokens), -1) AS INTEGER) AS reasoning_tokens,
    CAST(COALESCE(SUM(duration_ms), -1) AS INTEGER) AS duration_ms,
    COUNT(CASE WHEN kind = 'usage' AND cached_tokens IS NULL THEN 1 END) AS missing_cached,
    COUNT(CASE WHEN kind = 'usage' AND reasoning_tokens IS NULL THEN 1 END) AS missing_reasoning
FROM codex_efficiency_events
WHERE observed_at >= sqlc.arg(since) AND observed_at < sqlc.arg(until)
GROUP BY native_id, turn_id, model, effort
ORDER BY first_at, native_id, turn_id, model, effort;

-- name: ListCodexEfficiencyOwners :many
WITH bindings(native_id, session_id, role, review_id) AS (
    SELECT native_root_id, session_id, 'worker', '' FROM usage_bindings WHERE harness = 'codex'
    UNION
    SELECT source.native_session_id, binding.session_id, 'worker', ''
    FROM usage_sources source JOIN usage_bindings binding ON binding.id = source.binding_id
    WHERE source.kind = 'codex_rollout' AND binding.harness = 'codex'
    UNION
    SELECT agent_session_id, id, 'worker', '' FROM sessions WHERE harness = 'codex'
    UNION
    SELECT provider_conversation_id, id, 'worker', '' FROM sessions WHERE harness = 'codex'
    UNION
    SELECT branch.provider_conversation_id, session.id, 'worker', ''
    FROM conversation_branches branch JOIN sessions session ON session.id = branch.session_id
    JOIN conversations conversation ON conversation.id = branch.conversation_id
    WHERE session.harness = 'codex' AND branch.review_id IS NULL AND conversation.scope <> 'review'
    UNION
    SELECT agent_session_id, session_id, 'reviewer', id FROM review WHERE harness = 'codex'
    UNION
    SELECT provider_conversation_id, session_id, 'reviewer', id FROM review WHERE harness = 'codex'
    UNION
    SELECT branch.provider_conversation_id, review.session_id, 'reviewer', review.id
    FROM conversation_branches branch JOIN review ON review.id = branch.review_id
    WHERE review.harness = 'codex'
)
SELECT CAST(b.native_id AS TEXT) AS native_id, s.id AS session_id, s.project_id, s.issue_id,
       CAST(CASE WHEN b.role = 'worker' THEN s.kind ELSE b.role END AS TEXT) AS role,
       CAST(b.review_id AS TEXT) AS review_id
FROM bindings b JOIN sessions s ON s.id = b.session_id
WHERE b.native_id <> '';

-- name: ListCodexEfficiencyReviewTurnLinks :many
-- The daemon tags a dispatched review prompt with its exact batch ID. The turn
-- must also be on a branch whose native ID matches the rollout's session_meta.
SELECT DISTINCT branch.provider_conversation_id AS native_id, turn.provider_turn_id,
       run.id AS review_run_id
FROM conversation_turns turn
JOIN conversation_branches branch ON branch.id = turn.branch_id
JOIN conversation_messages message ON message.turn_id = turn.id AND message.conversation_id = turn.conversation_id
JOIN review_run run ON run.review_id = turn.handled_by_review_id
    AND message.client_message_id = 'review-batch:' || run.batch_id
WHERE run.harness = 'codex' AND run.batch_id <> ''
    AND turn.provider_turn_id <> '' AND branch.provider_conversation_id <> ''
    AND branch.review_id = run.review_id
    AND message.role = 'user' AND message.origin = 'daemon';

-- name: ListCodexEfficiencyTaskSessions :many
-- Include every worker for the issue, even if it produced no Codex observations.
SELECT s.id,
       CAST(s.harness NOT IN ('', 'codex')
            OR EXISTS (SELECT 1 FROM usage_bindings b WHERE b.session_id = s.id AND b.harness <> 'codex')
            OR EXISTS (SELECT 1 FROM session_terminal_turns t WHERE t.session_id = s.id AND t.harness <> 'codex')
            AS INTEGER) AS unsupported,
       CAST(EXISTS (SELECT 1 FROM pr WHERE pr.session_id = s.id AND pr.pr_state = 'merged') AS INTEGER) AS delivered,
       CAST(
           EXISTS (
               SELECT 1 FROM session_terminal_turns t
               WHERE t.session_id = s.id AND t.harness = 'codex'
                 AND (t.provider_turn_id = '' OR NOT EXISTS (
                      SELECT 1 FROM codex_efficiency_events e
                      WHERE e.native_id = lower(t.native_session_id) AND e.turn_id = t.provider_turn_id AND e.kind = 'started'
                 ))
           )
           OR EXISTS (
               SELECT 1 FROM conversation_turns t
               JOIN conversation_branches b ON b.id = t.branch_id
               WHERE t.handled_by_session_id = s.id AND t.handled_by_review_id IS NULL
                 AND (t.started_at IS NOT NULL OR t.provider_turn_id <> '')
                 AND (t.provider_turn_id = '' OR NOT EXISTS (
                      SELECT 1 FROM codex_efficiency_events e
                      WHERE e.native_id = lower(b.provider_conversation_id) AND e.turn_id = t.provider_turn_id AND e.kind = 'started'
                 ))
           ) AS INTEGER) AS missing_turn
FROM sessions s
WHERE s.project_id = sqlc.arg(project_id) AND s.issue_id = sqlc.arg(issue_id) AND s.kind = 'worker';

-- name: ListCodexEfficiencyLifecycleTurns :many
WITH evidence AS (
    SELECT native_id, turn_id, model, effort, kind,
           kind IN ('configured', 'usage') AND model NOT IN ('', 'unknown') AND effort NOT IN ('', 'unknown') AS known_config,
           input_tokens, cached_tokens, output_tokens, reasoning_tokens
    FROM codex_efficiency_events
    WHERE native_id IN (sqlc.slice('native_ids'))
)
SELECT native_id, turn_id,
       CAST(COALESCE(MIN(CASE WHEN known_config THEN model END), '') AS TEXT) AS model,
       CAST(COALESCE(MIN(CASE WHEN known_config THEN effort END), '') AS TEXT) AS effort,
       COUNT(DISTINCT CASE WHEN known_config THEN json_array(model, effort) END) AS configurations,
       COUNT(CASE WHEN kind IN ('configured', 'usage') AND NOT known_config THEN 1 END) AS unknown_configs,
       COUNT(CASE WHEN kind = 'usage' THEN 1 END) AS usage_events,
       COUNT(CASE WHEN kind = 'started' THEN 1 END) AS starts,
       COUNT(CASE WHEN kind IN ('completed', 'interrupted') THEN 1 END) AS ends,
       COUNT(CASE WHEN kind = 'gap' OR (kind = 'usage' AND
            (input_tokens IS NULL OR cached_tokens IS NULL OR output_tokens IS NULL OR reasoning_tokens IS NULL)) THEN 1 END) AS gaps
FROM evidence
GROUP BY native_id, turn_id;
