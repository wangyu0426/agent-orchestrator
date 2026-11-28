-- +goose Up
ALTER TABLE sessions ADD COLUMN controller_released_generation TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN controller_released_generation;
