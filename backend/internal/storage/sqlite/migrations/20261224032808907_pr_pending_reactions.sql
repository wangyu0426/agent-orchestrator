-- +goose Up

-- Pending PR reactions: one row per PR recording that lifecycle still owes the
-- PR a reaction at a given revision. The row is written in the same transaction
-- as the canonical PR/check/comment observation, so a crash between persistence
-- and the lifecycle callback cannot lose the reaction. Lifecycle consumes by
-- revision under the PR's existing claim. The table is additive and unread
-- until a caller opts in. No existing PR fact is rewritten.
--
-- pr_reaction_scan_state gates pending scans: it is empty until historical
-- facts have been reconciled against durable nudge signatures.

CREATE TABLE pr_pending_reactions (
    pr_url      TEXT PRIMARY KEY CHECK (pr_url <> ''),
    session_id  TEXT NOT NULL CHECK (session_id <> ''),
    revision    INTEGER NOT NULL CHECK (revision >= 1),
    state       TEXT NOT NULL CHECK (state IN ('pending', 'held', 'consumed')),
    signature   TEXT NOT NULL CHECK (signature <> ''),
    head_sha    TEXT NOT NULL DEFAULT '',
    observed_at TIMESTAMP NOT NULL,
    partial     INTEGER NOT NULL DEFAULT 0 CHECK (partial IN (0, 1)),
    blockers    TEXT NOT NULL DEFAULT '[]',
    hold_reason TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMP NOT NULL,
    consumed_at TIMESTAMP,
    CHECK ((state = 'held') = (hold_reason <> '')),
    CHECK ((state = 'consumed') = (consumed_at IS NOT NULL))
);

CREATE INDEX idx_pr_pending_reactions_state ON pr_pending_reactions(state, updated_at);

CREATE TABLE pr_reaction_scan_state (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    reconciled_at TIMESTAMP NOT NULL
);

-- +goose Down

-- A pending or held row can only be honored by a reader that knows this table.
-- Refuse while any exists, keeping the version recorded as applied. Once every
-- row has been consumed, rollback drops only the additive tables.
CREATE TABLE pr_pending_reactions_down_guard (
    unsettled INTEGER NOT NULL,
    CONSTRAINT pr_pending_reactions_must_be_settled CHECK (unsettled = 0)
);
INSERT INTO pr_pending_reactions_down_guard (unsettled)
SELECT COUNT(*) FROM pr_pending_reactions WHERE state <> 'consumed';
DROP TABLE pr_pending_reactions_down_guard;

DROP TABLE pr_reaction_scan_state;
DROP INDEX IF EXISTS idx_pr_pending_reactions_state;
DROP TABLE pr_pending_reactions;
