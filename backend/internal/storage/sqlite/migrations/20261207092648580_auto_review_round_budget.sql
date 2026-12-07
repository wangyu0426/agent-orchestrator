-- +goose Up
-- Per-PR state survives worker/reviewer session replacement and daemon restarts.
-- Round rows are independent of review_run foreign keys so session cleanup cannot
-- erase accepted verdict history.
CREATE TABLE pr_review_round_budget (
    pr_url                 TEXT PRIMARY KEY,
    rounds_used            INTEGER NOT NULL DEFAULT 0 CHECK (rounds_used >= 0),
    limit_override         INTEGER CHECK (limit_override IS NULL OR limit_override > 0),
    effective_limit        INTEGER NOT NULL DEFAULT 3 CHECK (effective_limit > 0),
    limit_source           TEXT NOT NULL DEFAULT 'default',
    exhausted              INTEGER NOT NULL DEFAULT 0 CHECK (exhausted IN (0, 1)),
    exhaustion_reason      TEXT NOT NULL DEFAULT '',
    latest_run_id          TEXT NOT NULL DEFAULT '',
    latest_head_sha        TEXT NOT NULL DEFAULT '',
    latest_verdict         TEXT NOT NULL DEFAULT '' CHECK (latest_verdict IN ('', 'approved', 'changes_requested')),
    active_run_id          TEXT NOT NULL DEFAULT '',
    active_head_sha        TEXT NOT NULL DEFAULT '',
    active_round_number    INTEGER NOT NULL DEFAULT 0 CHECK (active_round_number >= 0),
    updated_at             TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE pr_review_round (
    pr_url          TEXT NOT NULL,
    round_number    INTEGER NOT NULL CHECK (round_number > 0),
    review_run_id   TEXT NOT NULL UNIQUE,
    target_sha      TEXT NOT NULL,
    verdict         TEXT NOT NULL CHECK (verdict IN ('approved', 'changes_requested')),
    created_at      TIMESTAMP NOT NULL,
    PRIMARY KEY (pr_url, round_number)
);

CREATE TABLE pr_review_round_authorization (
    id                TEXT PRIMARY KEY,
    pr_url            TEXT NOT NULL,
    previous_limit    INTEGER CHECK (previous_limit IS NULL OR previous_limit > 0),
    requested_limit   INTEGER CHECK (requested_limit IS NULL OR requested_limit > 0),
    rounds_used       INTEGER NOT NULL CHECK (rounds_used >= 0),
    reason            TEXT NOT NULL,
    actor             TEXT NOT NULL DEFAULT 'local-owner',
    created_at        TIMESTAMP NOT NULL
);

CREATE INDEX idx_pr_review_round_created ON pr_review_round (pr_url, created_at, round_number);

-- Preserve the automatic verdicts whose trigger source was already recorded.
-- Older rows defaulted to `manual`; their source cannot be reconstructed, so
-- they are deliberately not guessed to be automatic.
WITH ranked AS (
    SELECT pr_url, id, target_sha, verdict,
           COALESCE(completed_at, created_at) AS verdict_at,
           ROW_NUMBER() OVER (
               PARTITION BY pr_url
               ORDER BY COALESCE(completed_at, created_at), created_at, id
           ) AS round_number
    FROM review_run
    WHERE trigger_source = 'auto'
      AND status IN ('complete', 'delivered')
      AND verdict IN ('approved', 'changes_requested')
      AND pr_url != ''
)
INSERT INTO pr_review_round (pr_url, round_number, review_run_id, target_sha, verdict, created_at)
SELECT pr_url, round_number, id, target_sha, verdict, verdict_at FROM ranked;

INSERT INTO pr_review_round_budget (
    pr_url, rounds_used, effective_limit, limit_source, exhausted,
    exhaustion_reason, latest_run_id, latest_head_sha, latest_verdict, updated_at
)
SELECT r.pr_url, COUNT(*), 3, 'default',
       CASE WHEN COUNT(*) >= 3 THEN 1 ELSE 0 END,
       CASE WHEN COUNT(*) >= 3 THEN 'automatic_review_round_limit_reached' ELSE '' END,
       (SELECT latest.review_run_id FROM pr_review_round latest
        WHERE latest.pr_url = r.pr_url ORDER BY latest.round_number DESC LIMIT 1),
       (SELECT latest.target_sha FROM pr_review_round latest
        WHERE latest.pr_url = r.pr_url ORDER BY latest.round_number DESC LIMIT 1),
       (SELECT latest.verdict FROM pr_review_round latest
        WHERE latest.pr_url = r.pr_url ORDER BY latest.round_number DESC LIMIT 1),
       CURRENT_TIMESTAMP
FROM pr_review_round r
GROUP BY r.pr_url;

-- +goose Down
DROP TABLE pr_review_round_authorization;
DROP INDEX idx_pr_review_round_created;
DROP TABLE pr_review_round;
DROP TABLE pr_review_round_budget;
