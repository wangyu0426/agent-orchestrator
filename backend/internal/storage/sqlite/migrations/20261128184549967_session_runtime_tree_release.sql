-- +goose Up
ALTER TABLE sessions ADD COLUMN runtime_tree_released_launch_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN runtime_tree_released_launch_id;
