-- +goose Up
CREATE TABLE codex_efficiency_cursors (
    file_key TEXT PRIMARY KEY,
    state_json TEXT NOT NULL
);

CREATE TABLE codex_efficiency_watermarks (
    native_id TEXT PRIMARY KEY,
    state_json TEXT NOT NULL
);

CREATE TABLE codex_efficiency_events (
    event_key TEXT PRIMARY KEY,
    native_id TEXT NOT NULL,
    turn_id TEXT NOT NULL,
    model TEXT NOT NULL,
    effort TEXT NOT NULL,
    observed_at TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('usage', 'configured', 'started', 'completed', 'interrupted', 'gap')),
    input_tokens INTEGER,
    cached_tokens INTEGER,
    output_tokens INTEGER,
    reasoning_tokens INTEGER,
    duration_ms INTEGER
);
CREATE INDEX idx_codex_efficiency_time ON codex_efficiency_events(observed_at);

CREATE TABLE codex_efficiency_quota (
    snapshot_key TEXT PRIMARY KEY,
    observed_at TEXT NOT NULL,
    limit_id TEXT NOT NULL,
    window_slot TEXT NOT NULL,
    window_minutes INTEGER,
    resets_at INTEGER,
    used_percent REAL NOT NULL
);
CREATE INDEX idx_codex_efficiency_quota_time ON codex_efficiency_quota(observed_at);

-- +goose Down
DROP TABLE codex_efficiency_quota;
DROP TABLE codex_efficiency_events;
DROP TABLE codex_efficiency_watermarks;
DROP TABLE codex_efficiency_cursors;
