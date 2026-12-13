-- +goose Up
ALTER TABLE pr ADD COLUMN head_repo TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE pr DROP COLUMN head_repo;
