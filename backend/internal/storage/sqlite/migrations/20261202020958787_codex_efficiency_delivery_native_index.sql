-- +goose Up
CREATE INDEX idx_codex_efficiency_native_turn ON codex_efficiency_events(native_id, turn_id);

-- +goose Down
DROP INDEX idx_codex_efficiency_native_turn;
