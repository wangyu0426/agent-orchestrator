-- +goose Up
ALTER TABLE review_run ADD COLUMN github_review_event TEXT NOT NULL DEFAULT '';
ALTER TABLE review_run ADD COLUMN github_review_comments TEXT NOT NULL DEFAULT '';
ALTER TABLE review_run ADD COLUMN github_review_expected_actor TEXT NOT NULL DEFAULT '';
ALTER TABLE review_run ADD COLUMN github_review_pr_author TEXT NOT NULL DEFAULT '';
ALTER TABLE review_run ADD COLUMN worker_handoff TEXT NOT NULL DEFAULT '';

-- +goose StatementBegin
CREATE TRIGGER native_review_progress_cdc
AFTER UPDATE ON review_run
WHEN (OLD.github_review_state <> NEW.github_review_state OR OLD.worker_handoff <> NEW.worker_handoff)
    AND OLD.status = NEW.status AND OLD.github_review_id = NEW.github_review_id
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload)
    SELECT project_id, NEW.session_id, 'review_run_updated',
        json_object('id', NEW.id, 'reviewId', NEW.review_id, 'sessionId', NEW.session_id,
                    'pr', NEW.pr_url, 'targetSha', NEW.target_sha, 'status', NEW.status, 'verdict', NEW.verdict,
                    'githubReviewState', NEW.github_review_state, 'workerHandoff', NEW.worker_handoff)
    FROM sessions WHERE id = NEW.session_id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER native_review_progress_cdc;
ALTER TABLE review_run DROP COLUMN worker_handoff;
ALTER TABLE review_run DROP COLUMN github_review_pr_author;
ALTER TABLE review_run DROP COLUMN github_review_expected_actor;
ALTER TABLE review_run DROP COLUMN github_review_comments;
ALTER TABLE review_run DROP COLUMN github_review_event;
