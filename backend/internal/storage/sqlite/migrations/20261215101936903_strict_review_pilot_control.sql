-- +goose Up

-- Durable owner stop/rollback control for new strict full-review pilot enrollment.
-- Pausing enrollment stops new PR enrollment while preserving active owner policies,
-- in-flight strict run pins, finding ledgers, holds, allowances, and receipts.
CREATE TABLE strict_review_pilot_control (
    id                INTEGER PRIMARY KEY CHECK (id = 1),
    enrollment_paused INTEGER NOT NULL DEFAULT 0 CHECK (enrollment_paused IN (0, 1)),
    reason            TEXT NOT NULL DEFAULT '',
    actor             TEXT NOT NULL DEFAULT '',
    updated_at        TIMESTAMP NOT NULL
);

CREATE TABLE strict_review_pilot_event (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    action     TEXT NOT NULL CHECK (action IN ('stopped', 'resumed')),
    reason     TEXT NOT NULL,
    actor      TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL
);

-- +goose StatementBegin
CREATE TRIGGER strict_review_pilot_event_no_update
BEFORE UPDATE ON strict_review_pilot_event
BEGIN
    SELECT RAISE(ABORT, 'strict review pilot events are append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER strict_review_pilot_event_no_delete
BEFORE DELETE ON strict_review_pilot_event
BEGIN
    SELECT RAISE(ABORT, 'strict review pilot events are append-only');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER strict_review_pilot_event_no_delete;
DROP TRIGGER strict_review_pilot_event_no_update;
DROP TABLE strict_review_pilot_event;
DROP TABLE strict_review_pilot_control;
