-- +goose Up

ALTER TABLE tracker_scheduled_intakes ADD COLUMN assignment_assignee TEXT NOT NULL DEFAULT '';
ALTER TABLE tracker_scheduled_intakes ADD COLUMN assignment_confirmed INTEGER NOT NULL DEFAULT 0 CHECK (assignment_confirmed IN (0, 1));

-- +goose Down

ALTER TABLE tracker_scheduled_intakes DROP COLUMN assignment_confirmed;
ALTER TABLE tracker_scheduled_intakes DROP COLUMN assignment_assignee;
