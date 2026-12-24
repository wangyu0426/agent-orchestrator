-- +goose Up

-- Boot epoch and incarnation: a durable writer fence. Every guarded commit
-- re-checks the epoch and incarnation its caller was admitted under, so a
-- paused or superseded daemon cannot commit. Recovery scopes record which
-- parts of the install are not yet proven, so they hold sends, spawns and
-- reaps. Nothing here replaces the data-dir lock, and no existing write path
-- consults these tables until a caller opts in.

CREATE TABLE boot_epoch_state (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    epoch         INTEGER NOT NULL CHECK (epoch >= 1),
    incarnation   TEXT NOT NULL CHECK (incarnation <> ''),
    -- Fence protocol revision. A writer that does not know it must not run.
    fence_version INTEGER NOT NULL CHECK (fence_version >= 1),
    booted_at     TIMESTAMP NOT NULL
);

CREATE TABLE boot_recovery_scopes (
    scope      TEXT PRIMARY KEY CHECK (scope <> ''),
    state      TEXT NOT NULL CHECK (state IN ('unresolved', 'resolved')),
    epoch      INTEGER NOT NULL CHECK (epoch >= 1),
    reason     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMP NOT NULL
);

-- +goose Down

-- Once a boot has initialized the fence, a writer without it would commit past
-- every guard. Refuse, keeping the version recorded as applied, exactly like
-- the task ledger. Earlier builds that ignore the tables run on this schema.
CREATE TABLE boot_epoch_down_guard (
    fence_rows INTEGER NOT NULL,
    CONSTRAINT boot_epoch_must_be_uninitialized CHECK (fence_rows = 0)
);
INSERT INTO boot_epoch_down_guard (fence_rows)
SELECT (SELECT COUNT(*) FROM boot_epoch_state) + (SELECT COUNT(*) FROM boot_recovery_scopes);
DROP TABLE boot_epoch_down_guard;

DROP TABLE boot_recovery_scopes;
DROP TABLE boot_epoch_state;
