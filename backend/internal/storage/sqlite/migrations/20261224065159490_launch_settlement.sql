-- +goose Up

-- Launch settlement journal: append-only boundary records for one launch claim
-- (git prepared, setup, host started, prompt, grant proof, session commit,
-- reservation, run outcome). A restart reads it to settle or adopt a partially
-- completed spawn instead of repeating a step. Nothing here launches, cleans up
-- or repairs a checkout; no existing launch path writes these tables until a
-- caller opts in.

CREATE TABLE launch_journal (
    claim_id    TEXT NOT NULL REFERENCES launch_claims (id),
    step        TEXT NOT NULL CHECK (step IN (
        'git_prepared', 'setup_done', 'host_started', 'prompt_delivered',
        'grant_proven', 'session_committed', 'reservation_occupied', 'run_outcome')),
    seq         INTEGER NOT NULL CHECK (seq >= 1),
    facts       TEXT NOT NULL CHECK (facts <> ''),
    facts_digest TEXT NOT NULL CHECK (facts_digest <> ''),
    recorded_at TIMESTAMP NOT NULL,
    PRIMARY KEY (claim_id, step),
    UNIQUE (claim_id, seq)
);

CREATE TRIGGER launch_journal_no_update BEFORE UPDATE ON launch_journal
BEGIN SELECT RAISE(ABORT, 'launch journal is append-only'); END;
CREATE TRIGGER launch_journal_no_delete BEFORE DELETE ON launch_journal
BEGIN SELECT RAISE(ABORT, 'launch journal is append-only'); END;

-- One settlement per claim. 'settling' names the single owner (the original
-- launcher or one explicit restore) allowed to finish it. 'frozen' holds a
-- claim whose partial state cannot be proven, for manual repair; workspaces are
-- preserved. 'settled' is final.
CREATE TABLE launch_settlements (
    claim_id    TEXT PRIMARY KEY REFERENCES launch_claims (id),
    state       TEXT NOT NULL CHECK (state IN ('settling', 'frozen', 'settled')),
    owner       TEXT NOT NULL DEFAULT '',
    reason      TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMP NOT NULL,
    CHECK ((state = 'settling' AND owner <> '') OR (state = 'settled' AND owner <> '')
        OR (state = 'frozen' AND reason <> ''))
);

-- +goose Down

-- A frozen or in-progress settlement can only be honored by a reader that knows
-- these tables. Refuse while any exists; the journal is evidence either way.
CREATE TABLE launch_settlement_down_guard (
    open_settlements INTEGER NOT NULL,
    CONSTRAINT launch_settlements_must_be_final CHECK (open_settlements = 0)
);
INSERT INTO launch_settlement_down_guard (open_settlements)
SELECT COUNT(*) FROM launch_settlements WHERE state <> 'settled';
DROP TABLE launch_settlement_down_guard;

DROP TABLE launch_settlements;
DROP TRIGGER launch_journal_no_delete;
DROP TRIGGER launch_journal_no_update;
DROP TABLE launch_journal;
