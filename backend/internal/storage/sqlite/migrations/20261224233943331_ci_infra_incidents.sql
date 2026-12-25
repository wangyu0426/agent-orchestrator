-- +goose Up

-- CI infrastructure incidents: the persisted retry ledger and triage verdict
-- for one failed check on one PR head. The primary key carries the head, so a
-- new head starts with a fresh retry budget. Rows are additive: nothing reads
-- them except CI triage and the PR summary, and a check that passes again is
-- simply no longer listed.

CREATE TABLE ci_infra_incidents (
    pr_url        TEXT NOT NULL CHECK (pr_url <> ''),
    head_sha      TEXT NOT NULL,
    check_name    TEXT NOT NULL CHECK (check_name <> ''),
    state         TEXT NOT NULL CHECK (state IN ('retrying', 'blocked', 'actionable', 'superseded')),
    class         TEXT NOT NULL DEFAULT '',
    reason        TEXT NOT NULL DEFAULT '',
    job_id        TEXT NOT NULL DEFAULT '',
    rerun_job_id  TEXT NOT NULL DEFAULT '',
    attempts      INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_attempt_at TIMESTAMP,
    next_retry_at   TIMESTAMP,
    run_url       TEXT NOT NULL DEFAULT '',
    updated_at    TIMESTAMP NOT NULL,
    PRIMARY KEY (pr_url, head_sha, check_name)
);

-- +goose Down

DROP TABLE ci_infra_incidents;
