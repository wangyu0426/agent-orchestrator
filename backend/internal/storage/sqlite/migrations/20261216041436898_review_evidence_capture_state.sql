-- +goose Up
-- Persists failed immutable review-evidence capture attempts per (session, PR)
-- so deterministic blockers surface immediately without hot-looping or
-- consuming review rounds, while transient failures follow bounded backoff.
CREATE TABLE review_evidence_capture_state (
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    pr_url         TEXT NOT NULL,
    target_sha     TEXT NOT NULL,
    base_sha       TEXT NOT NULL DEFAULT '',
    classification TEXT NOT NULL CHECK (classification IN ('deterministic', 'transient')),
    reason_code    TEXT NOT NULL DEFAULT '',
    reason         TEXT NOT NULL,
    attempt_count  INTEGER NOT NULL DEFAULT 1 CHECK (attempt_count >= 1),
    blocked        INTEGER NOT NULL DEFAULT 0 CHECK (blocked IN (0, 1)),
    next_retry_at  TIMESTAMP,
    last_failed_at TIMESTAMP NOT NULL,
    updated_at     TIMESTAMP NOT NULL,
    PRIMARY KEY (session_id, pr_url)
);

-- +goose StatementBegin
CREATE TRIGGER review_evidence_capture_state_cdc_insert
AFTER INSERT ON review_evidence_capture_state
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES (
        (SELECT project_id FROM sessions WHERE id = NEW.session_id),
        NEW.session_id,
        'review_run_updated',
        json_object(
            'sessionId', NEW.session_id,
            'pr', NEW.pr_url,
            'targetSha', NEW.target_sha,
            'classification', NEW.classification,
            'blocked', json(CASE WHEN NEW.blocked THEN 'true' ELSE 'false' END)
        ),
        NEW.updated_at
    );
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER review_evidence_capture_state_cdc_update
AFTER UPDATE ON review_evidence_capture_state
WHEN OLD.target_sha <> NEW.target_sha
    OR OLD.base_sha <> NEW.base_sha
    OR OLD.classification <> NEW.classification
    OR OLD.reason_code <> NEW.reason_code
    OR OLD.reason <> NEW.reason
    OR OLD.attempt_count <> NEW.attempt_count
    OR OLD.blocked <> NEW.blocked
    OR OLD.next_retry_at IS NOT NEW.next_retry_at
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES (
        (SELECT project_id FROM sessions WHERE id = NEW.session_id),
        NEW.session_id,
        'review_run_updated',
        json_object(
            'sessionId', NEW.session_id,
            'pr', NEW.pr_url,
            'targetSha', NEW.target_sha,
            'classification', NEW.classification,
            'blocked', json(CASE WHEN NEW.blocked THEN 'true' ELSE 'false' END)
        ),
        NEW.updated_at
    );
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER review_evidence_capture_state_cdc_delete
AFTER DELETE ON review_evidence_capture_state
WHEN EXISTS (SELECT 1 FROM sessions WHERE id = OLD.session_id)
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES (
        (SELECT project_id FROM sessions WHERE id = OLD.session_id),
        OLD.session_id,
        'review_run_updated',
        json_object(
            'sessionId', OLD.session_id,
            'pr', OLD.pr_url,
            'targetSha', OLD.target_sha,
            'evidenceCaptureCleared', json('true')
        ),
        datetime('now')
    );
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER IF EXISTS review_evidence_capture_state_cdc_delete;
DROP TRIGGER IF EXISTS review_evidence_capture_state_cdc_update;
DROP TRIGGER IF EXISTS review_evidence_capture_state_cdc_insert;
DROP TABLE IF EXISTS review_evidence_capture_state;
