-- +goose Up

-- Drain barriers: durable, scoped admission barriers. A barrier is committed
-- before quiescence is checked, covers one scope ('*' or 'project:<id>'), has a
-- monotonic epoch, and is cleared only against its own plan and the owner
-- request recorded with it. Nothing here stops, switches or kills anything.
--
-- drain_bridge is the activation record. With no row the bridge is not active
-- and no admission path consults a barrier, so existing behavior is unchanged.
-- Activation is an explicit act at a known-safe point; it never happens by
-- migration.

CREATE TABLE drain_bridge (
    id           INTEGER PRIMARY KEY CHECK (id = 1),
    last_epoch   INTEGER NOT NULL DEFAULT 0 CHECK (last_epoch >= 0),
    activated_at TIMESTAMP NOT NULL
);

CREATE TABLE drain_barriers (
    plan_id         TEXT PRIMARY KEY CHECK (plan_id <> ''),
    scope           TEXT NOT NULL CHECK (scope <> ''),
    epoch           INTEGER NOT NULL UNIQUE CHECK (epoch >= 1),
    -- draining: committed, waiting for quiescence. quiescent: verified.
    -- cleared / cancelled: released against the owner request.
    state           TEXT NOT NULL CHECK (state IN ('draining', 'quiescent', 'cleared', 'cancelled')),
    -- Digest of the owner request that authorized this plan. Release must
    -- present the same digest.
    owner_digest    TEXT NOT NULL CHECK (owner_digest <> ''),
    reason          TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMP NOT NULL,
    updated_at      TIMESTAMP NOT NULL
);
CREATE INDEX idx_drain_barriers_active ON drain_barriers (scope) WHERE state IN ('draining', 'quiescent');

-- Each admission source acknowledges a barrier once it has stopped admitting
-- under it. Idle alone is not quiescence: every source must have acknowledged.
CREATE TABLE drain_acks (
    plan_id  TEXT NOT NULL REFERENCES drain_barriers (plan_id),
    source   TEXT NOT NULL CHECK (source <> ''),
    acked_at TIMESTAMP NOT NULL,
    PRIMARY KEY (plan_id, source)
);

-- +goose Down

-- An active barrier can only be honored by a reader that knows these tables.
-- Refuse while one exists or the bridge is active; clear or cancel first.
CREATE TABLE drain_down_guard (
    active INTEGER NOT NULL,
    CONSTRAINT drain_barriers_must_be_released CHECK (active = 0)
);
INSERT INTO drain_down_guard (active)
SELECT (SELECT COUNT(*) FROM drain_barriers WHERE state IN ('draining', 'quiescent'));
DROP TABLE drain_down_guard;

DROP TABLE drain_acks;
DROP INDEX IF EXISTS idx_drain_barriers_active;
DROP TABLE drain_barriers;
DROP TABLE drain_bridge;
