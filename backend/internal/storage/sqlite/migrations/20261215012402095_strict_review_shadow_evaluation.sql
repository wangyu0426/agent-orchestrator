-- +goose Up

-- Shadow evaluation missingness is tied to the completed automatic run, but
-- remains diagnostic only: it carries no verdict, allowance, or effect state.
CREATE TABLE review_run_shadow_evaluation (
    run_id           TEXT PRIMARY KEY REFERENCES review_run(id) ON DELETE CASCADE,
    version          INTEGER NOT NULL CHECK (version = 1),
    kind             TEXT NOT NULL CHECK (kind = 'missing'),
    missing_reason   TEXT NOT NULL CHECK (length(missing_reason) > 0),
    recorded_at      TIMESTAMP NOT NULL
);

-- +goose Down
