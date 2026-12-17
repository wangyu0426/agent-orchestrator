package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// UpsertReview inserts the per-worker, per-harness review row, or reuses the
// existing one by refreshing its handle/native-session state.
func (s *Store) UpsertReview(ctx context.Context, r domain.Review) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if r.InterfaceMode == "" {
		existing, err := s.qw.GetReviewBySessionAndHarness(ctx, gen.GetReviewBySessionAndHarnessParams{SessionID: r.SessionID, Harness: r.Harness})
		switch {
		case err == nil:
			r.InterfaceMode = domain.ReviewerInterfaceMode(existing.InterfaceMode)
		case errors.Is(err, sql.ErrNoRows):
			r.InterfaceMode = domain.ReviewerInterfaceTUI
		default:
			return fmt.Errorf("get review interface mode: %w", err)
		}
	}
	return s.qw.UpsertReview(ctx, gen.UpsertReviewParams{
		ID:                     r.ID,
		SessionID:              r.SessionID,
		ProjectID:              r.ProjectID,
		Harness:                r.Harness,
		PRURL:                  r.PRURL,
		ReviewerHandleID:       r.ReviewerHandleID,
		AgentSessionID:         r.AgentSessionID,
		ReviewerActivityState:  string(r.ReviewerActivityState),
		ReviewerLaunchID:       r.ReviewerLaunchID,
		InterfaceMode:          string(r.InterfaceMode),
		ProviderConversationID: r.ProviderConversationID,
		ControllerGeneration:   r.ControllerGeneration,
		ControllerError:        r.ControllerError,
		IsArchived:             r.IsArchived,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	})
}

// SetReviewInterfaceMode persists the surface before its controller starts.
func (s *Store) SetReviewInterfaceMode(ctx context.Context, id string, mode domain.ReviewerInterfaceMode, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.SetReviewInterfaceMode(ctx, gen.SetReviewInterfaceModeParams{
		InterfaceMode: string(mode),
		Column2:       string(mode),
		Column3:       string(mode),
		Column4:       string(mode),
		UpdatedAt:     now,
		ID:            id,
	})
	return n > 0, err
}

// RestoreReviewLaunchState puts the previous reviewer back after a replacement
// launch fails, including the identifiers cleared while changing surfaces.
func (s *Store) RestoreReviewLaunchState(ctx context.Context, review domain.Review, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.RestoreReviewLaunchState(ctx, gen.RestoreReviewLaunchStateParams{
		PRURL: review.PRURL, InterfaceMode: string(review.InterfaceMode), ReviewerHandleID: review.ReviewerHandleID,
		AgentSessionID: review.AgentSessionID, ReviewerActivityState: string(review.ReviewerActivityState),
		ReviewerLaunchID: review.ReviewerLaunchID, ProviderConversationID: review.ProviderConversationID,
		ControllerGeneration: review.ControllerGeneration, ControllerError: review.ControllerError, IsArchived: review.IsArchived,
		UpdatedAt: now, ID: review.ID,
	})
	return n > 0, err
}

// GetReviewBySession returns the latest review row for a worker session,
// ok=false if none.
func (s *Store) GetReviewBySession(ctx context.Context, id domain.SessionID) (domain.Review, bool, error) {
	row, err := s.qr.GetReviewBySession(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Review{}, false, nil
	}
	if err != nil {
		return domain.Review{}, false, fmt.Errorf("get review by session %s: %w", id, err)
	}
	return reviewFromGetReviewBySessionRow(row), true, nil
}

// GetReviewBySessionAndHarness returns the review row for one reviewer harness
// on a worker session, ok=false if none.
func (s *Store) GetReviewBySessionAndHarness(ctx context.Context, id domain.SessionID, harness domain.ReviewerHarness) (domain.Review, bool, error) {
	row, err := s.qr.GetReviewBySessionAndHarness(ctx, gen.GetReviewBySessionAndHarnessParams{SessionID: id, Harness: harness})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Review{}, false, nil
	}
	if err != nil {
		return domain.Review{}, false, fmt.Errorf("get review by session %s harness %s: %w", id, harness, err)
	}
	return reviewFromGetReviewBySessionAndHarnessRow(row), true, nil
}

// GetReviewByID returns one reviewer session row by its stable review id.
func (s *Store) GetReviewByID(ctx context.Context, id string) (domain.Review, bool, error) {
	row, err := s.qr.GetReviewByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Review{}, false, nil
	}
	if err != nil {
		return domain.Review{}, false, fmt.Errorf("get review %s: %w", id, err)
	}
	return reviewFromReview(row), true, nil
}

// ListReviewsBySession returns every harness-specific review row for a worker
// session, newest first.
func (s *Store) ListReviewsBySession(ctx context.Context, id domain.SessionID) ([]domain.Review, error) {
	rows, err := s.qr.ListReviewsBySession(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list reviews for session %s: %w", id, err)
	}
	out := make([]domain.Review, 0, len(rows))
	for _, row := range rows {
		out = append(out, reviewFromListReviewsBySessionRow(row))
	}
	return out, nil
}

// ListLiveReviewerHandles returns every review row currently holding a live
// TUI reviewer pane, across every project and session (including one whose
// worker has since terminated) — the only lookup for a reviewer process that
// has no session row of its own.
func (s *Store) ListLiveReviewerHandles(ctx context.Context) ([]domain.ReviewerHandle, error) {
	rows, err := s.qr.ListLiveReviewerHandles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list live reviewer handles: %w", err)
	}
	out := make([]domain.ReviewerHandle, 0, len(rows))
	for _, row := range rows {
		out = append(out, domain.ReviewerHandle{
			ReviewID: row.ID, SessionID: row.SessionID, Harness: row.Harness, HandleID: row.ReviewerHandleID,
		})
	}
	return out, nil
}

// ClaimReviewChatController records ownership of a reviewer chat controller.
func (s *Store) ClaimReviewChatController(ctx context.Context, id, providerID, generation string, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.ClaimReviewChatController(ctx, gen.ClaimReviewChatControllerParams{ProviderConversationID: providerID, ControllerGeneration: generation, UpdatedAt: now, ID: id})
	return n > 0, err
}

// RecordReviewChatControllerError records the most recent controller failure.
func (s *Store) RecordReviewChatControllerError(ctx context.Context, id, message string, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.RecordReviewChatControllerError(ctx, gen.RecordReviewChatControllerErrorParams{ControllerError: message, UpdatedAt: now, ID: id})
	return n > 0, err
}

// ListRecoverableChatReviews returns durable reviewer chats eligible for recovery.
func (s *Store) ListRecoverableChatReviews(ctx context.Context) ([]domain.Review, error) {
	rows, err := s.qr.ListRecoverableChatReviews(ctx)
	if err != nil {
		return nil, fmt.Errorf("list recoverable reviewer chats: %w", err)
	}
	out := make([]domain.Review, 0, len(rows))
	for _, row := range rows {
		out = append(out, reviewFromListRecoverableChatReviewsRow(row))
	}
	return out, nil
}

// ClearReviewerHandle removes all persisted terminal handles for a worker
// after a hard reviewer pane teardown.
func (s *Store) ClearReviewerHandle(ctx context.Context, id domain.SessionID) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.qw.ClearReviewerHandle(ctx, id)
}

// ClearReviewerHandleByHarness removes only the runtime handle for one
// reviewer harness, preserving its native agent session id for later restore.
func (s *Store) ClearReviewerHandleByHarness(ctx context.Context, id domain.SessionID, harness domain.ReviewerHarness) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.qw.ClearReviewerHandleByHarness(ctx, gen.ClearReviewerHandleByHarnessParams{SessionID: id, Harness: harness})
}

// UpdateReviewAgentSessionID records engine-owned reviewer native session
// metadata without applying the reviewer-hook launch generation fence.
func (s *Store) UpdateReviewAgentSessionID(ctx context.Context, id, agentSessionID string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateReviewAgentSessionID(ctx, gen.UpdateReviewAgentSessionIDParams{
		AgentSessionID: agentSessionID,
		ID:             id,
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpdateReviewActivity records the native reviewer conversation id and/or
// reviewer activity reported by the reviewer harness hooks.
func (s *Store) UpdateReviewActivity(ctx context.Context, id string, state domain.ActivityState, agentSessionID, launchID string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateReviewActivity(ctx, gen.UpdateReviewActivityParams{
		Column1:               agentSessionID,
		AgentSessionID:        agentSessionID,
		Column3:               state,
		ReviewerActivityState: string(state),
		Column6:               launchID,
		ReviewerLaunchID:      launchID,
		Column8:               launchID,
		ID:                    id,
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// InsertReviewRun records a new review pass. A unique-constraint hit on the
// (session_id, pr_url, target_sha) index (migration 0020) is surfaced as the sentinel
// domain.ErrDuplicateReviewRun so the engine can fall back to the existing run.
func (s *Store) InsertReviewRun(ctx context.Context, r domain.ReviewRun) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if r.TriggerSource == "" {
		r.TriggerSource = domain.ReviewTriggerManual
	}
	evidenceJSON, err := reviewEvidenceJSON(r)
	if err != nil {
		return err
	}
	err = s.qw.InsertReviewRun(ctx, gen.InsertReviewRunParams{
		ID:                 r.ID,
		ReviewID:           r.ReviewID,
		SessionID:          r.SessionID,
		BatchID:            r.BatchID,
		Harness:            r.Harness,
		TriggerSource:      r.TriggerSource,
		PRURL:              r.PRURL,
		TargetSha:          r.TargetSHA,
		Status:             r.Status,
		Verdict:            r.Verdict,
		Body:               r.Body,
		GithubReviewID:     r.GithubReviewID,
		CreatedAt:          r.CreatedAt,
		AutoInjectReview:   r.AutoInjectReview,
		ReviewEvidenceJson: evidenceJSON,
	})
	if isSQLiteUnique(err) {
		return fmt.Errorf("insert review run for session %s pr %s sha %s: %w", r.SessionID, r.PRURL, r.TargetSHA, domain.ErrDuplicateReviewRun)
	}
	return err
}

// RecordReviewRunAssessment stores one structurally validated strict reviewer
// packet while the run remains pending. Repeating identical JSON is
// idempotent; a different packet or a terminal/native-claimed run is rejected.
func (s *Store) RecordReviewRunAssessment(ctx context.Context, id string, assessmentJSON []byte) (bool, error) {
	if id == "" || !json.Valid(assessmentJSON) {
		return false, errors.New("review assessment requires a run id and valid JSON")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.RecordReviewRunAssessment(ctx, gen.RecordReviewRunAssessmentParams{
		RunID:          id,
		AssessmentJson: string(assessmentJSON),
		ID:             id,
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// GetReviewRunAssessment returns the stored reviewer packet without treating
// it as a verdict or qualified evidence. Callers must revalidate it against
// current server authority before downstream use.
func (s *Store) GetReviewRunAssessment(ctx context.Context, id string) ([]byte, bool, error) {
	if id == "" {
		return nil, false, errors.New("review run id is required")
	}
	raw, err := s.qr.GetReviewRunAssessment(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if raw == "" {
		return nil, false, nil
	}
	return []byte(raw), true, nil
}

// UpdateReviewRunResult sets the status/verdict/body and the GitHub review id of
// a running review pass.
func (s *Store) UpdateReviewRunResult(ctx context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, githubReviewID string, autoInjectReview bool) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	updated := false
	err := s.reviewBudgetTx(ctx, "update review result", func(tx *sql.Tx, q *gen.Queries) error {
		var run domain.ReviewRun
		row, err := q.GetReviewRun(ctx, id)
		if err == nil {
			run = reviewRunFromRow(row)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if run.StrictPlanDigest != "" && verdict != "" {
			return fmt.Errorf("strict assessment required")
		}
		n, err := q.UpdateReviewRunResult(ctx, gen.UpdateReviewRunResultParams{
			Status: status, Verdict: verdict, Body: body, GithubReviewID: githubReviewID,
			AutoInjectReview: autoInjectReview, ID: id,
		})
		if err != nil || n == 0 {
			return err
		}
		updated = true
		run.Status, run.Verdict = status, verdict
		if err := persistReviewPlanOutcomeTx(ctx, tx, run, unqualifiedPlanOutcome(status)); err != nil {
			return err
		}
		return recordAutomaticReviewVerdictTx(ctx, tx, run, status, verdict)
	})
	return updated, err
}

// ClaimReviewRunForNativeSubmission persists the exact request before its
// provider mutation. Terminal transitions skip claimed runs, and retries may
// reclaim only the same request fingerprint.
func (s *Store) ClaimReviewRunForNativeSubmission(ctx context.Context, id, fingerprint string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.ClaimReviewRunForNativeSubmission(ctx, gen.ClaimReviewRunForNativeSubmissionParams{
		GithubReviewRequestFingerprint:   fingerprint,
		ID:                               id,
		GithubReviewRequestFingerprint_2: fingerprint,
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ReleaseReviewRunNativeSubmissionClaim clears a claim only after the
// submitter confirms it rejected the request before making a provider POST.
func (s *Store) ReleaseReviewRunNativeSubmissionClaim(ctx context.Context, id, fingerprint string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.ReleaseReviewRunNativeSubmissionClaim(ctx, gen.ReleaseReviewRunNativeSubmissionClaimParams{
		ID:                             id,
		GithubReviewRequestFingerprint: fingerprint,
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpdateReviewRunOutcome atomically records AO's verdict separately from the
// verified (or explicitly degraded) GitHub review observation.
func (s *Store) UpdateReviewRunOutcome(ctx context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, githubReviewID, githubReviewState, githubReviewAuthor, githubReviewCommitSHA, githubReviewError, githubReviewRequestFingerprint string, autoInjectReview bool) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	updated := false
	err := s.reviewBudgetTx(ctx, "update review outcome", func(tx *sql.Tx, q *gen.Queries) error {
		var run domain.ReviewRun
		row, err := q.GetReviewRun(ctx, id)
		if err == nil {
			run = reviewRunFromRow(row)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if run.StrictPlanDigest != "" && verdict != "" {
			return fmt.Errorf("strict assessment required")
		}
		n, err := q.UpdateReviewRunOutcome(ctx, gen.UpdateReviewRunOutcomeParams{
			Status: status, Verdict: verdict, Body: body, GithubReviewID: githubReviewID,
			GithubReviewState: githubReviewState, GithubReviewAuthor: githubReviewAuthor,
			GithubReviewCommitSha: githubReviewCommitSHA, GithubReviewError: githubReviewError,
			GithubReviewRequestFingerprint: githubReviewRequestFingerprint,
			AutoInjectReview:               autoInjectReview, ID: id,
			GithubReviewRequestFingerprint_2: githubReviewRequestFingerprint,
		})
		if err != nil || n == 0 {
			return err
		}
		updated = true
		run.Status, run.Verdict = status, verdict
		if err := persistReviewPlanOutcomeTx(ctx, tx, run, unqualifiedPlanOutcome(status)); err != nil {
			return err
		}
		return recordAutomaticReviewVerdictTx(ctx, tx, run, status, verdict)
	})
	return updated, err
}

// SupersedeStaleRunningReviewRuns marks older running unverdicted passes for a
// worker failed before starting a review for a newer commit.
func (s *Store) SupersedeStaleRunningReviewRuns(ctx context.Context, sessionID domain.SessionID, prURL, targetSHA, body string) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var count int64
	err := s.reviewBudgetTx(ctx, "supersede stale review runs", func(tx *sql.Tx, q *gen.Queries) error {
		ids, err := reviewRunIDsTx(ctx, tx, `SELECT id FROM review_run WHERE session_id = ? AND pr_url = ? AND target_sha != ? AND status = 'running' AND verdict = '' AND github_review_request_fingerprint = ''`, sessionID, prURL, targetSHA)
		if err != nil {
			return fmt.Errorf("find superseded review runs: %w", err)
		}
		count, err = q.SupersedeStaleRunningReviewRuns(ctx, gen.SupersedeStaleRunningReviewRunsParams{
			Body: body, SessionID: sessionID, PRURL: prURL, TargetSha: targetSHA,
		})
		if err != nil || count == 0 {
			return err
		}
		if err := persistReviewPlanOutcomesForRunsTx(ctx, tx, q, ids, domain.ReviewRunFailed); err != nil {
			return err
		}
		return clearInactiveAutomaticReviewReservationsTx(ctx, tx)
	})
	return count, err
}

// CancelRunningReviewRunsBySession marks all currently running review passes
// for a worker cancelled.
func (s *Store) CancelRunningReviewRunsBySession(ctx context.Context, sessionID domain.SessionID, body string) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var count int64
	err := s.reviewBudgetTx(ctx, "cancel running review runs", func(tx *sql.Tx, q *gen.Queries) error {
		ids, err := reviewRunIDsTx(ctx, tx, `SELECT id FROM review_run WHERE session_id = ? AND status = 'running' AND verdict = '' AND github_review_request_fingerprint = ''`, sessionID)
		if err != nil {
			return fmt.Errorf("find cancelled review runs: %w", err)
		}
		count, err = q.CancelRunningReviewRunsBySession(ctx, gen.CancelRunningReviewRunsBySessionParams{
			Body: body, SessionID: sessionID,
		})
		if err != nil || count == 0 {
			return err
		}
		if err := persistReviewPlanOutcomesForRunsTx(ctx, tx, q, ids, domain.ReviewRunCancelled); err != nil {
			return err
		}
		return clearInactiveAutomaticReviewReservationsTx(ctx, tx)
	})
	return count, err
}

// CancelRunningReviewRunsBySessionAndHarness marks currently running review
// passes for a single reviewer harness as cancelled.
func (s *Store) CancelRunningReviewRunsBySessionAndHarness(ctx context.Context, sessionID domain.SessionID, harness domain.ReviewerHarness, body string) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var count int64
	err := s.reviewBudgetTx(ctx, "cancel running review runs by harness", func(tx *sql.Tx, q *gen.Queries) error {
		ids, err := reviewRunIDsTx(ctx, tx, `SELECT id FROM review_run WHERE session_id = ? AND harness = ? AND status = 'running' AND verdict = '' AND github_review_request_fingerprint = ''`, sessionID, harness)
		if err != nil {
			return fmt.Errorf("find cancelled review runs: %w", err)
		}
		count, err = q.CancelRunningReviewRunsBySessionAndHarness(ctx, gen.CancelRunningReviewRunsBySessionAndHarnessParams{
			Body: body, SessionID: sessionID, Harness: harness,
		})
		if err != nil || count == 0 {
			return err
		}
		if err := persistReviewPlanOutcomesForRunsTx(ctx, tx, q, ids, domain.ReviewRunCancelled); err != nil {
			return err
		}
		return clearInactiveAutomaticReviewReservationsTx(ctx, tx)
	})
	return count, err
}

// GetReviewRun returns one review pass by id.
func (s *Store) GetReviewRun(ctx context.Context, id string) (domain.ReviewRun, bool, error) {
	row, err := s.qr.GetReviewRun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("get review run %s: %w", id, err)
	}
	return reviewRunFromRow(row), true, nil
}

// GetReviewRunBySessionPRAndSHA returns the most recent review pass for a
// worker session, PR, and commit, ok=false if none. It lets a repeat trigger for
// the same PR head short-circuit to the existing run without colliding with
// another PR that happens to share the same head commit.
func (s *Store) GetReviewRunBySessionPRAndSHA(ctx context.Context, id domain.SessionID, prURL, targetSHA string) (domain.ReviewRun, bool, error) {
	row, err := s.qr.GetReviewRunBySessionPRAndSHA(ctx, gen.GetReviewRunBySessionPRAndSHAParams{SessionID: id, PRURL: prURL, TargetSha: targetSHA})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("get review run for session %s pr %s sha %s: %w", id, prURL, targetSHA, err)
	}
	return reviewRunFromRow(row), true, nil
}

// GetReviewRunBySessionPRSHAAndHarness returns the most recent review pass for
// a worker session, PR, commit, and reviewer harness, ok=false if none.
func (s *Store) GetReviewRunBySessionPRSHAAndHarness(ctx context.Context, id domain.SessionID, prURL, targetSHA string, harness domain.ReviewerHarness) (domain.ReviewRun, bool, error) {
	row, err := s.qr.GetReviewRunBySessionPRSHAAndHarness(ctx, gen.GetReviewRunBySessionPRSHAAndHarnessParams{SessionID: id, PRURL: prURL, TargetSha: targetSHA, Harness: harness})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("get review run for session %s pr %s sha %s harness %s: %w", id, prURL, targetSHA, harness, err)
	}
	return reviewRunFromRow(row), true, nil
}

// ListReviewRunsBySession returns all review passes for a worker session, newest first.
func (s *Store) ListReviewRunsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReviewRun, error) {
	rows, err := s.qr.ListReviewRunsBySession(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list review runs for session %s: %w", id, err)
	}
	out := make([]domain.ReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, reviewRunFromRow(row))
	}
	return out, nil
}

// ListRunningReviewRunsBySession returns only currently running unverdicted
// review passes for a worker session, newest first.
func (s *Store) ListRunningReviewRunsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReviewRun, error) {
	rows, err := s.qr.ListRunningReviewRunsBySession(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list running review runs for session %s: %w", id, err)
	}
	out := make([]domain.ReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, reviewRunFromRow(row))
	}
	return out, nil
}

// ListReviewRunsByBatch returns all passes in one trigger-created batch, oldest first.
func (s *Store) ListReviewRunsByBatch(ctx context.Context, id domain.SessionID, batchID string) ([]domain.ReviewRun, error) {
	rows, err := s.qr.ListReviewRunsByBatch(ctx, gen.ListReviewRunsByBatchParams{SessionID: id, BatchID: batchID})
	if err != nil {
		return nil, fmt.Errorf("list review runs for session %s batch %s: %w", id, batchID, err)
	}
	out := make([]domain.ReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, reviewRunFromRow(row))
	}
	return out, nil
}

func reviewFromGetReviewBySessionRow(r gen.GetReviewBySessionRow) domain.Review {
	return domain.Review{
		ID:                     r.ID,
		SessionID:              r.SessionID,
		ProjectID:              r.ProjectID,
		Harness:                r.Harness,
		PRURL:                  r.PRURL,
		ReviewerHandleID:       r.ReviewerHandleID,
		AgentSessionID:         r.AgentSessionID,
		ReviewerActivityState:  domain.ActivityState(r.ReviewerActivityState),
		ReviewerLaunchID:       r.ReviewerLaunchID,
		InterfaceMode:          domain.ReviewerInterfaceMode(r.InterfaceMode),
		ProviderConversationID: r.ProviderConversationID,
		ControllerGeneration:   r.ControllerGeneration,
		ControllerError:        r.ControllerError,
		IsArchived:             r.IsArchived,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	}
}

func reviewFromGetReviewBySessionAndHarnessRow(r gen.GetReviewBySessionAndHarnessRow) domain.Review {
	return domain.Review{
		ID:                     r.ID,
		SessionID:              r.SessionID,
		ProjectID:              r.ProjectID,
		Harness:                r.Harness,
		PRURL:                  r.PRURL,
		ReviewerHandleID:       r.ReviewerHandleID,
		AgentSessionID:         r.AgentSessionID,
		ReviewerActivityState:  domain.ActivityState(r.ReviewerActivityState),
		ReviewerLaunchID:       r.ReviewerLaunchID,
		InterfaceMode:          domain.ReviewerInterfaceMode(r.InterfaceMode),
		ProviderConversationID: r.ProviderConversationID,
		ControllerGeneration:   r.ControllerGeneration,
		ControllerError:        r.ControllerError,
		IsArchived:             r.IsArchived,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	}
}

func reviewFromListReviewsBySessionRow(r gen.ListReviewsBySessionRow) domain.Review {
	return domain.Review{
		ID:                     r.ID,
		SessionID:              r.SessionID,
		ProjectID:              r.ProjectID,
		Harness:                r.Harness,
		PRURL:                  r.PRURL,
		ReviewerHandleID:       r.ReviewerHandleID,
		AgentSessionID:         r.AgentSessionID,
		ReviewerActivityState:  domain.ActivityState(r.ReviewerActivityState),
		ReviewerLaunchID:       r.ReviewerLaunchID,
		InterfaceMode:          domain.ReviewerInterfaceMode(r.InterfaceMode),
		ProviderConversationID: r.ProviderConversationID,
		ControllerGeneration:   r.ControllerGeneration,
		ControllerError:        r.ControllerError,
		IsArchived:             r.IsArchived,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	}
}

func reviewFromReview(r gen.GetReviewByIDRow) domain.Review {
	return domain.Review{
		ID:                     r.ID,
		SessionID:              r.SessionID,
		ProjectID:              r.ProjectID,
		Harness:                r.Harness,
		PRURL:                  r.PRURL,
		ReviewerHandleID:       r.ReviewerHandleID,
		AgentSessionID:         r.AgentSessionID,
		ReviewerActivityState:  domain.ActivityState(r.ReviewerActivityState),
		ReviewerLaunchID:       r.ReviewerLaunchID,
		InterfaceMode:          domain.ReviewerInterfaceMode(r.InterfaceMode),
		ProviderConversationID: r.ProviderConversationID,
		ControllerGeneration:   r.ControllerGeneration,
		ControllerError:        r.ControllerError,
		IsArchived:             r.IsArchived,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	}
}

func reviewFromListRecoverableChatReviewsRow(r gen.ListRecoverableChatReviewsRow) domain.Review {
	return domain.Review{ID: r.ID, SessionID: r.SessionID, ProjectID: r.ProjectID, Harness: r.Harness, PRURL: r.PRURL, ReviewerHandleID: r.ReviewerHandleID, AgentSessionID: r.AgentSessionID, ReviewerActivityState: domain.ActivityState(r.ReviewerActivityState), ReviewerLaunchID: r.ReviewerLaunchID, InterfaceMode: domain.ReviewerInterfaceMode(r.InterfaceMode), ProviderConversationID: r.ProviderConversationID, ControllerGeneration: r.ControllerGeneration, ControllerError: r.ControllerError, IsArchived: r.IsArchived, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

func reviewRunFromRow(r gen.ReviewRun) domain.ReviewRun {
	var completedAt *time.Time
	if r.CompletedAt.Valid {
		t := r.CompletedAt.Time
		completedAt = &t
	}
	var deliveredAt *time.Time
	if r.DeliveredAt.Valid {
		t := r.DeliveredAt.Time
		deliveredAt = &t
	}
	run := domain.ReviewRun{
		ID:                             r.ID,
		ReviewID:                       r.ReviewID,
		SessionID:                      r.SessionID,
		BatchID:                        r.BatchID,
		Harness:                        r.Harness,
		TriggerSource:                  r.TriggerSource,
		PRURL:                          r.PRURL,
		TargetSHA:                      r.TargetSha,
		Status:                         r.Status,
		Verdict:                        r.Verdict,
		Body:                           r.Body,
		GithubReviewID:                 r.GithubReviewID,
		GithubReviewState:              r.GithubReviewState,
		GithubReviewAuthor:             r.GithubReviewAuthor,
		GithubReviewCommitSHA:          r.GithubReviewCommitSha,
		GithubReviewError:              r.GithubReviewError,
		GithubReviewRequestFingerprint: r.GithubReviewRequestFingerprint,
		GithubReviewEvent:              r.GithubReviewEvent,
		GithubReviewComments:           r.GithubReviewComments,
		GithubReviewExpectedActor:      r.GithubReviewExpectedActor,
		GithubReviewPRAuthor:           r.GithubReviewPRAuthor,
		WorkerHandoff:                  r.WorkerHandoff,
		CreatedAt:                      r.CreatedAt,
		CompletedAt:                    completedAt,
		DeliveredAt:                    deliveredAt,
		AutoInjectReview:               r.AutoInjectReview,
	}
	if r.ReviewEvidenceJson != "" {
		var envelope strictEvidence
		raw := []byte(r.ReviewEvidenceJson)
		if json.Unmarshal(raw, &envelope) == nil {
			if envelope.Plan != nil || envelope.ReviewPlan != nil || envelope.StrictPlanDigest != "" {
				run.EvidencePlan, run.ReviewPlan = envelope.Plan, envelope.ReviewPlan
				run.StrictPlanDigest = envelope.StrictPlanDigest
				run.AssessmentAuthority = envelope.Authority
			} else {
				var plan domain.ReviewEvidencePlan
				if json.Unmarshal(raw, &plan) == nil {
					run.EvidencePlan = &plan
				}
			}
		}
	}
	return run
}

// ListCurrentHeadReviewRunsForSession returns AO's review passes against the
// current head commit of each PR the session owns. Passes recorded for an
// earlier head are filtered out in SQL, so callers cannot let a stale run
// decide a derived column.
func (s *Store) ListCurrentHeadReviewRunsForSession(ctx context.Context, id domain.SessionID) ([]domain.CurrentHeadReviewRun, error) {
	rows, err := s.qr.ListCurrentHeadReviewRunsBySession(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list current-head review runs for %s: %w", id, err)
	}
	out := make([]domain.CurrentHeadReviewRun, 0, len(rows))
	for _, r := range rows {
		latestFailedAutoBody, _ := r.LatestFailedAutoBody.(string)
		permanent := latestFailedAutoBody != "" &&
			domain.ClassifyAutoReviewFailure(domain.ReviewRun{Status: domain.ReviewRunFailed, Body: latestFailedAutoBody}) == domain.AutoReviewFailurePermanent
		out = append(out, domain.CurrentHeadReviewRun{
			SessionID:            id,
			Harness:              r.Harness,
			PRURL:                r.PRURL,
			Status:               r.Status,
			Verdict:              r.Verdict,
			Body:                 r.Body,
			ID:                   r.ID,
			CreatedAt:            r.CreatedAt,
			FailedAutoRuns:       int(r.FailedAutoRuns),
			LatestFailedAutoBody: latestFailedAutoBody,
			AutoRetryBlocked:     r.AutoRetryBlocked != 0 || permanent,
		})
	}
	captureRows, err := s.qr.ListCurrentHeadEvidenceCaptureStatesBySession(ctx, string(id))
	if err != nil {
		return nil, fmt.Errorf("list current-head review evidence capture states for %s: %w", id, err)
	}
	out = mergeCurrentHeadEvidenceCaptureStates(out, captureRows)
	return out, nil
}

// ListCurrentHeadReviewRunsForSessions batches
// ListCurrentHeadReviewRunsForSession for session-list reads, returning every
// requested session id with an empty slice when the current head has no runs.
func (s *Store) ListCurrentHeadReviewRunsForSessions(ctx context.Context, ids []domain.SessionID) (map[domain.SessionID][]domain.CurrentHeadReviewRun, error) {
	out := make(map[domain.SessionID][]domain.CurrentHeadReviewRun, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("marshal session ids: %w", err)
	}
	rows, err := s.qr.ListCurrentHeadReviewRunsBySessions(ctx, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("list current-head review runs for sessions: %w", err)
	}
	for _, r := range rows {
		latestFailedAutoBody, _ := r.LatestFailedAutoBody.(string)
		permanent := latestFailedAutoBody != "" &&
			domain.ClassifyAutoReviewFailure(domain.ReviewRun{Status: domain.ReviewRunFailed, Body: latestFailedAutoBody}) == domain.AutoReviewFailurePermanent
		out[r.SessionID] = append(out[r.SessionID], domain.CurrentHeadReviewRun{
			SessionID:            r.SessionID,
			Harness:              r.Harness,
			PRURL:                r.PRURL,
			Status:               r.Status,
			Verdict:              r.Verdict,
			Body:                 r.Body,
			ID:                   r.ID,
			CreatedAt:            r.CreatedAt,
			FailedAutoRuns:       int(r.FailedAutoRuns),
			LatestFailedAutoBody: latestFailedAutoBody,
			AutoRetryBlocked:     r.AutoRetryBlocked != 0 || permanent,
		})
	}
	captureRows, err := s.qr.ListCurrentHeadEvidenceCaptureStatesBySessions(ctx, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("list current-head review evidence capture states for sessions: %w", err)
	}
	captureBySession := make(map[domain.SessionID][]gen.ReviewEvidenceCaptureState)
	for _, row := range captureRows {
		sid := domain.SessionID(row.SessionID)
		captureBySession[sid] = append(captureBySession[sid], row)
	}
	for sid, rowsForSession := range captureBySession {
		out[sid] = mergeCurrentHeadEvidenceCaptureStates(out[sid], rowsForSession)
	}
	for _, id := range ids {
		if out[id] == nil {
			out[id] = []domain.CurrentHeadReviewRun{}
		}
	}
	return out, nil
}

func mergeCurrentHeadEvidenceCaptureStates(runs []domain.CurrentHeadReviewRun, captureRows []gen.ReviewEvidenceCaptureState) []domain.CurrentHeadReviewRun {
	for _, state := range captureRows {
		matched := false
		for i := range runs {
			if runs[i].PRURL == state.PRURL {
				runs[i].EvidenceCaptureFailed = true
				if state.Blocked != 0 {
					runs[i].EvidenceCaptureBlocked = true
					runs[i].AutoRetryBlocked = true
				}
				matched = true
			}
		}
		if !matched {
			runs = append(runs, domain.CurrentHeadReviewRun{
				SessionID:              domain.SessionID(state.SessionID),
				PRURL:                  state.PRURL,
				Status:                 domain.ReviewRunFailed,
				Body:                   state.Reason,
				CreatedAt:              state.LastFailedAt,
				AutoRetryBlocked:       state.Blocked != 0,
				EvidenceCaptureFailed:  true,
				EvidenceCaptureBlocked: state.Blocked != 0,
			})
		}
	}
	return runs
}

// UpsertReviewEvidenceCaptureState persists a failed immutable evidence capture
// attempt for (session, PR) and increments attempt count while (targetSHA,
// baseSHA, classification) remain unchanged.
func (s *Store) UpsertReviewEvidenceCaptureState(ctx context.Context, state domain.ReviewEvidenceCaptureState) (domain.ReviewEvidenceCaptureState, error) {
	if state.SessionID == "" || state.PRURL == "" || state.TargetSHA == "" || state.Reason == "" {
		return domain.ReviewEvidenceCaptureState{}, errors.New("evidence capture state requires session id, PR URL, target sha, and reason")
	}
	classification := state.Classification
	if classification != domain.EvidenceCaptureDeterministic && classification != domain.EvidenceCaptureTransient {
		classification = domain.EvidenceCaptureTransient
	}
	lastFailedAt := state.LastFailedAt.UTC()
	if lastFailedAt.IsZero() {
		lastFailedAt = time.Now().UTC()
	}
	updatedAt := state.UpdatedAt.UTC()
	if updatedAt.IsZero() {
		updatedAt = lastFailedAt
	}
	var persisted domain.ReviewEvidenceCaptureState
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err := s.reviewBudgetTx(ctx, "upsert review evidence capture state", func(tx *sql.Tx, q *gen.Queries) error {
		attemptCount := int64(1)
		existing, err := q.GetReviewEvidenceCaptureState(ctx, gen.GetReviewEvidenceCaptureStateParams{
			SessionID: string(state.SessionID),
			PRURL:     state.PRURL,
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && existing.TargetSha == state.TargetSHA && existing.BaseSha == state.BaseSHA && existing.Classification == string(classification) {
			attemptCount = existing.AttemptCount + 1
		}
		blocked := classification == domain.EvidenceCaptureDeterministic || int(attemptCount) > domain.AutoReviewEvidenceRetryLimit
		var nextRetry sql.NullTime
		var nextRetryPtr *time.Time
		if !blocked {
			retryAt := lastFailedAt.Add(domain.AutoReviewRetryBackoff(int(attemptCount)))
			nextRetry = sql.NullTime{Time: retryAt, Valid: true}
			nextRetryPtr = &retryAt
		}
		blockedInt := int64(0)
		if blocked {
			blockedInt = 1
		}
		if err := q.UpsertReviewEvidenceCaptureState(ctx, gen.UpsertReviewEvidenceCaptureStateParams{
			SessionID:      string(state.SessionID),
			PRURL:          state.PRURL,
			TargetSha:      state.TargetSHA,
			BaseSha:        state.BaseSHA,
			Classification: string(classification),
			ReasonCode:     state.ReasonCode,
			Reason:         state.Reason,
			AttemptCount:   attemptCount,
			Blocked:        blockedInt,
			NextRetryAt:    nextRetry,
			LastFailedAt:   lastFailedAt,
			UpdatedAt:      updatedAt,
		}); err != nil {
			return err
		}
		persisted = domain.ReviewEvidenceCaptureState{
			SessionID:      state.SessionID,
			PRURL:          state.PRURL,
			TargetSHA:      state.TargetSHA,
			BaseSHA:        state.BaseSHA,
			Classification: classification,
			ReasonCode:     state.ReasonCode,
			Reason:         state.Reason,
			AttemptCount:   int(attemptCount),
			Blocked:        blocked,
			NextRetryAt:    nextRetryPtr,
			LastFailedAt:   lastFailedAt,
			UpdatedAt:      updatedAt,
		}
		return nil
	})
	return persisted, err
}

// ClearReviewEvidenceCaptureState deletes any persisted capture failure for
// (session, PR) after capture succeeds.
func (s *Store) ClearReviewEvidenceCaptureState(ctx context.Context, sessionID domain.SessionID, prURL string) error {
	if sessionID == "" || prURL == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.qw.ClearReviewEvidenceCaptureState(ctx, gen.ClearReviewEvidenceCaptureStateParams{
		SessionID: string(sessionID),
		PRURL:     prURL,
	})
}

// ListReviewEvidenceCaptureStatesBySession returns persisted evidence capture
// failures for a worker session.
func (s *Store) ListReviewEvidenceCaptureStatesBySession(ctx context.Context, sessionID domain.SessionID) ([]domain.ReviewEvidenceCaptureState, error) {
	rows, err := s.qr.ListReviewEvidenceCaptureStatesBySession(ctx, string(sessionID))
	if err != nil {
		return nil, fmt.Errorf("list review evidence capture states for %s: %w", sessionID, err)
	}
	out := make([]domain.ReviewEvidenceCaptureState, 0, len(rows))
	for _, r := range rows {
		var nextRetry *time.Time
		if r.NextRetryAt.Valid {
			t := r.NextRetryAt.Time
			nextRetry = &t
		}
		out = append(out, domain.ReviewEvidenceCaptureState{
			SessionID:      domain.SessionID(r.SessionID),
			PRURL:          r.PRURL,
			TargetSHA:      r.TargetSha,
			BaseSHA:        r.BaseSha,
			Classification: domain.EvidenceCaptureClassification(r.Classification),
			ReasonCode:     r.ReasonCode,
			Reason:         r.Reason,
			AttemptCount:   int(r.AttemptCount),
			Blocked:        r.Blocked != 0,
			NextRetryAt:    nextRetry,
			LastFailedAt:   r.LastFailedAt,
			UpdatedAt:      r.UpdatedAt,
		})
	}
	return out, nil
}

// ArchiveReviewsBySession retires surfaces after their controllers are settled.
func (s *Store) ArchiveReviewsBySession(ctx context.Context, workerID domain.SessionID, now time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.qw.ArchiveReviewsBySession(ctx, gen.ArchiveReviewsBySessionParams{SessionID: workerID, UpdatedAt: now})
}

// CommitNativeReviewVerdict atomically records the verdict and its side effects
// only while the reviewed head still belongs to this worker.
func (s *Store) CommitNativeReviewVerdict(ctx context.Context, run domain.ReviewRun) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	updated := false
	err := s.reviewBudgetTx(ctx, "commit native review verdict", func(tx *sql.Tx, q *gen.Queries) error {
		row, err := q.GetReviewRun(ctx, run.ID)
		if err != nil {
			return err
		}
		stored := reviewRunFromRow(row)
		if stored.StrictPlanDigest != "" {
			return fmt.Errorf("strict assessment required")
		}
		n, err := q.CommitNativeReviewVerdict(ctx, gen.CommitNativeReviewVerdictParams{
			ID: run.ID, Verdict: run.Verdict, Body: run.Body, Fingerprint: run.GithubReviewRequestFingerprint,
			GithubReviewEvent: run.GithubReviewEvent, GithubReviewComments: run.GithubReviewComments,
			GithubReviewExpectedActor: run.GithubReviewExpectedActor, GithubReviewPRAuthor: run.GithubReviewPRAuthor,
			AutoInjectReview: run.AutoInjectReview, WorkerHandoff: run.WorkerHandoff,
		})
		if err != nil || n == 0 {
			return err
		}
		updated = true
		stored.Status, stored.Verdict = domain.ReviewRunComplete, run.Verdict
		if stored.ReviewPlan != nil && stored.ReviewPlan.Native != nil {
			// Ordinary native coverage is the reviewer's own declaration; it is
			// recorded atomically with the verdict so a baseline never exists
			// without an authorized, committed result.
			if err := persistReviewPlanOutcomeTx(ctx, tx, stored, domain.ReviewPlanCoverageRecorded); err != nil {
				return err
			}
		}
		return recordAutomaticReviewVerdictTx(ctx, tx, stored, domain.ReviewRunComplete, run.Verdict)
	})
	return updated, err
}

// UpdateNativeReviewPublication records the provider outcome independently of delivery.
func (s *Store) UpdateNativeReviewPublication(ctx context.Context, run domain.ReviewRun) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.qw.UpdateNativeReviewPublication(ctx, gen.UpdateNativeReviewPublicationParams{
		ID: run.ID, GithubReviewID: run.GithubReviewID, GithubReviewState: run.GithubReviewState,
		GithubReviewAuthor: run.GithubReviewAuthor, GithubReviewCommitSha: run.GithubReviewCommitSHA,
		GithubReviewError: run.GithubReviewError,
	})
	return err
}

// UpdateNativeReviewHandoff compares the prior handoff state and optionally fences PR ownership and head.
func (s *Store) UpdateNativeReviewHandoff(ctx context.Context, id, previous, next string, requireCurrentHead bool) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateNativeReviewHandoff(ctx, gen.UpdateNativeReviewHandoffParams{
		ID: id, PreviousState: previous, NextState: next, RequireCurrentHead: requireCurrentHead,
	})
	return n > 0, err
}

// ListPendingNativeReviewPublications returns verdicts whose provider effects can be retried.
func (s *Store) ListPendingNativeReviewPublications(ctx context.Context) ([]domain.ReviewRun, error) {
	rows, err := s.qr.ListPendingNativeReviewPublications(ctx)
	return nativeReviewRuns(rows), err
}

// ListPendingNativeReviewHandoffs returns retryable worker deliveries and historical author mismatches.
func (s *Store) ListPendingNativeReviewHandoffs(ctx context.Context) ([]domain.ReviewRun, error) {
	rows, err := s.qr.ListPendingNativeReviewHandoffs(ctx)
	return nativeReviewRuns(rows), err
}

// ListNativeReviewRunsForPR links provider review observations back to AO-controlled delivery.
func (s *Store) ListNativeReviewRunsForPR(ctx context.Context, prURL string) ([]domain.ReviewRun, error) {
	rows, err := s.qr.ListNativeReviewRunsForPR(ctx, prURL)
	return nativeReviewRuns(rows), err
}

func nativeReviewRuns(rows []gen.ReviewRun) []domain.ReviewRun {
	runs := make([]domain.ReviewRun, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, reviewRunFromRow(row))
	}
	return runs
}
