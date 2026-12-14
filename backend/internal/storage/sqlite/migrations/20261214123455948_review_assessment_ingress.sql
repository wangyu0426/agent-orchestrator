-- +goose Up

CREATE TABLE review_run_assessment (
    run_id TEXT PRIMARY KEY REFERENCES review_run(id) ON DELETE CASCADE,
    assessment_json TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- +goose Down

DROP TABLE review_run_assessment;
