-- +goose Up
ALTER TABLE review_run ADD COLUMN review_evidence_json TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE review_run DROP COLUMN review_evidence_json;
