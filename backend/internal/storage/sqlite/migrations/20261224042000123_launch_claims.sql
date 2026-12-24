-- +goose Up

-- Launch claims: exactly one durable admission record per launch, committed in
-- the same transaction as the launch command intent, bound to the existing
-- session seed and task attempt. The claim records which workerquota policy
-- version and which quota evidence the admission rested on. It is not a
-- capacity allocator: resident-capacity allocation is out of scope, so with no
-- capacity policy configured capacity_mode is 'unbounded' and no slot is
-- occupied. Nothing here changes routing or reserve policy, and no existing
-- launch path consults these tables until a caller opts in.

CREATE TABLE launch_claims (
    id                   TEXT PRIMARY KEY CHECK (id <> ''),
    -- The caller's idempotency key. A retry of the same request converges here.
    request_key          TEXT NOT NULL UNIQUE CHECK (request_key <> ''),
    variant              TEXT NOT NULL CHECK (variant IN ('worker', 'reviewer')),
    -- Plain text, not a foreign key: the claim is the record that outlives a
    -- deleted session seed and lets inventory reconstruction find the orphan.
    session_id           TEXT NOT NULL CHECK (session_id <> ''),
    attempt_id           TEXT NOT NULL REFERENCES task_ledger_attempts (id),
    intent_id            TEXT NOT NULL UNIQUE REFERENCES command_intents (id),
    policy_version       TEXT NOT NULL CHECK (policy_version <> ''),
    quota_decision       TEXT NOT NULL CHECK (quota_decision <> ''),
    -- JSON of the per-window evidence the decision rested on. '' only when the
    -- route has no quota policy.
    quota_evidence       TEXT NOT NULL DEFAULT '',
    evidence_observed_at TIMESTAMP,
    evidence_valid_until TIMESTAMP,
    capacity_mode        TEXT NOT NULL DEFAULT 'unbounded' CHECK (capacity_mode IN ('unbounded')),
    -- claimed: committed, launch outcome unknown. confirmed: launch effect
    -- received. released: launch failed or was cancelled, with a reason.
    state                TEXT NOT NULL DEFAULT 'claimed' CHECK (state IN ('claimed', 'confirmed', 'released')),
    receipt              TEXT NOT NULL DEFAULT '',
    release_reason       TEXT NOT NULL DEFAULT '',
    -- Evidence that no launch occurred: the receiver's negative receipt, or
    -- 'never-sent' when the intent was never handed to a deliverer.
    no_launch_receipt    TEXT NOT NULL DEFAULT '',
    created_at           TIMESTAMP NOT NULL,
    settled_at           TIMESTAMP,
    CHECK (
        (state = 'claimed' AND settled_at IS NULL)
        OR (state = 'confirmed' AND receipt <> '' AND settled_at IS NOT NULL)
        OR (state = 'released' AND release_reason <> '' AND no_launch_receipt <> '' AND settled_at IS NOT NULL)
    )
);

-- At most one live (not released) claim per session seed.
CREATE UNIQUE INDEX idx_launch_claims_live_session
    ON launch_claims (session_id)
    WHERE state <> 'released';

CREATE INDEX idx_launch_claims_uncertain ON launch_claims (created_at) WHERE state = 'claimed';

-- Receiver-side negative receipts: the receiver's durable statement that a
-- delivered launch intent did not launch. It is recorded on its own path, by
-- the receiver's adapter, and covers exactly the delivery attempts made so far;
-- a later attempt voids it. Releasing an ambiguous claim reads this table and
-- takes no evidence from the releasing caller.
CREATE TABLE launch_no_launch_receipts (
    intent_id       TEXT PRIMARY KEY REFERENCES command_intents (id),
    receiver        TEXT NOT NULL CHECK (receiver <> ''),
    receipt         TEXT NOT NULL CHECK (receipt <> ''),
    covers_attempts INTEGER NOT NULL CHECK (covers_attempts >= 1),
    recorded_at     TIMESTAMP NOT NULL
);

-- The new-admission switch. It ships closed. Closing it stops new claims only;
-- existing claims, including uncertain ones, are never touched by it.
CREATE TABLE launch_admission_gate (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    open       INTEGER NOT NULL DEFAULT 0 CHECK (open IN (0, 1)),
    updated_at TIMESTAMP NOT NULL
);
INSERT INTO launch_admission_gate (id, open, updated_at) VALUES (1, 0, CURRENT_TIMESTAMP);

-- +goose Down

-- An uncertain claim can only be honored by a reader that knows this table.
-- Refuse while any exists, keeping the version recorded as applied. Once every
-- claim has settled, rollback drops only the additive tables.
CREATE TABLE launch_claims_down_guard (
    uncertain INTEGER NOT NULL,
    CONSTRAINT launch_claims_must_be_settled CHECK (uncertain = 0)
);
INSERT INTO launch_claims_down_guard (uncertain)
SELECT COUNT(*) FROM launch_claims WHERE state = 'claimed';
DROP TABLE launch_claims_down_guard;

DROP TABLE launch_no_launch_receipts;
DROP TABLE launch_admission_gate;
DROP INDEX IF EXISTS idx_launch_claims_uncertain;
DROP INDEX IF EXISTS idx_launch_claims_live_session;
DROP TABLE launch_claims;
