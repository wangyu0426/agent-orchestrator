-- +goose Up
-- Persists redacted PR publication-blocked state and verified operator handoff
-- facts as JSON so failed publication survives daemon restart/adoption and
-- clears only on verified recovery/claim or explicit operator resolution.
ALTER TABLE sessions ADD COLUMN publication_blocked TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN publication_blocked;
