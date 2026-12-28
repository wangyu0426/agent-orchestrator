-- +goose Up

-- Session-list reads look up review runs by session, then compare runs of the
-- same PR head and harness. The existing indexes are partial and cannot serve
-- that, so every list read scanned review_run once per candidate run: seconds
-- of CPU at a few thousand runs, past client timeouts on a busy host.
CREATE INDEX idx_review_run_session_head
    ON review_run (session_id, pr_url, target_sha, harness, created_at);

-- +goose Down

DROP INDEX IF EXISTS idx_review_run_session_head;
