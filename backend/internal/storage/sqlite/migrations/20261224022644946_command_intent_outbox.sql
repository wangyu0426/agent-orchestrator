-- +goose Up

-- Command intent outbox: a small durable pending row for an authorized effect
-- whose owning domain has no outbox of its own (launch, assignment). The row is
-- appended in the owner's transaction, unique on origin, effect kind, target
-- and revision. It adds an ordered ID, a payload digest, a claim fenced by the
-- boot epoch, a durable receipt and a per-origin applied watermark. It is not a
-- queue service: existing domain outboxes (reports, agent switch) keep their
-- own tables, and no existing write path consults these tables until a caller
-- opts in. Existing pending rows elsewhere are never imported, so none resend.

CREATE TABLE command_intents (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    id              TEXT NOT NULL UNIQUE CHECK (id <> ''),
    origin          TEXT NOT NULL CHECK (origin <> ''),
    origin_seq      INTEGER NOT NULL CHECK (origin_seq >= 1),
    effect_kind     TEXT NOT NULL CHECK (effect_kind <> ''),
    target          TEXT NOT NULL CHECK (target <> ''),
    revision        TEXT NOT NULL DEFAULT '',
    payload_ref     TEXT NOT NULL DEFAULT '',
    payload_digest  TEXT NOT NULL CHECK (length(payload_digest) = 64),
    state           TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'claimed', 'acknowledged')),
    claim_token     TEXT NOT NULL DEFAULT '',
    claim_epoch     INTEGER NOT NULL DEFAULT 0 CHECK (claim_epoch >= 0),
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    receipt         TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMP NOT NULL,
    claimed_at      TIMESTAMP,
    acknowledged_at TIMESTAMP,
    UNIQUE (origin, origin_seq),
    UNIQUE (origin, effect_kind, target, revision),
    CHECK (
        (state = 'pending' AND claim_token = '' AND acknowledged_at IS NULL)
        OR (state = 'claimed' AND claim_token <> '' AND claim_epoch >= 1 AND acknowledged_at IS NULL)
        OR (state = 'acknowledged' AND claim_token <> '' AND receipt <> '' AND acknowledged_at IS NOT NULL)
    )
);

CREATE INDEX idx_command_intents_unsettled ON command_intents(state, seq);

CREATE TABLE command_intent_watermarks (
    origin      TEXT PRIMARY KEY CHECK (origin <> ''),
    applied_seq INTEGER NOT NULL CHECK (applied_seq >= 0)
);

-- +goose Down

-- Unsettled intents can only be honored by a reader that knows these tables.
-- Refuse while any exists, keeping the version recorded as applied, exactly
-- like the boot epoch. Once every row has settled, rollback is a no-op for
-- behavior and drops only the additive tables.
CREATE TABLE command_intent_down_guard (
    unsettled INTEGER NOT NULL,
    CONSTRAINT command_intents_must_be_settled CHECK (unsettled = 0)
);
INSERT INTO command_intent_down_guard (unsettled)
SELECT COUNT(*) FROM command_intents WHERE state <> 'acknowledged';
DROP TABLE command_intent_down_guard;

DROP TABLE command_intent_watermarks;
DROP INDEX IF EXISTS idx_command_intents_unsettled;
DROP TABLE command_intents;
