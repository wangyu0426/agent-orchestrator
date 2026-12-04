package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// InsertExternalPRAdmission persists a newly admitted external PR.
func (s *Store) InsertExternalPRAdmission(ctx context.Context, a domain.ExternalPRAdmission) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var observedAt sql.NullTime
	if a.ObservedAt != nil {
		observedAt = sql.NullTime{Time: a.ObservedAt.UTC(), Valid: true}
	}
	err := s.qw.InsertExternalPRAdmission(ctx, gen.InsertExternalPRAdmissionParams{
		ID:                 a.ID,
		ProjectID:          string(a.ProjectID),
		Provider:           a.Provider,
		Host:               a.Host,
		Repo:               a.Repo,
		PRNumber:           int64(a.PRNumber),
		PRURL:              a.PRURL,
		ExpectedBaseSha:    a.ExpectedBaseSHA,
		ExpectedHeadSha:    a.ExpectedHeadSHA,
		LinkedIssue:        a.LinkedIssue,
		AllowedActor:       a.AllowedActor,
		AdmittedBy:         a.AdmittedBy,
		AdmittedAt:         a.AdmittedAt.UTC(),
		ProviderPRID:       a.ProviderPRID,
		PRState:            a.PRState,
		IsDraft:            a.IsDraft,
		IsMerged:           a.IsMerged,
		IsClosed:           a.IsClosed,
		LiveHeadSha:        a.LiveHeadSHA,
		LiveBaseSha:        a.LiveBaseSHA,
		LiveAuthor:         a.LiveAuthor,
		LiveAuthorType:     a.LiveAuthorType,
		LiveAuthorID:       a.LiveAuthorID,
		PRTitle:            a.PRTitle,
		SourceBranch:       a.SourceBranch,
		TargetBranch:       a.TargetBranch,
		ReviewCheckoutPath: a.ReviewCheckoutPath,
		ObservedAt:         observedAt,
		UpdatedAt:          a.UpdatedAt.UTC(),
	})
	if err != nil {
		return fmt.Errorf("insert external pr admission: %w", err)
	}
	return nil
}

// GetExternalPRAdmission fetches one admitted external PR by ID.
func (s *Store) GetExternalPRAdmission(ctx context.Context, id string) (domain.ExternalPRAdmission, bool, error) {
	row, err := s.qr.GetExternalPRAdmission(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalPRAdmission{}, false, nil
	}
	if err != nil {
		return domain.ExternalPRAdmission{}, false, fmt.Errorf("get external pr admission: %w", err)
	}
	return externalAdmissionFromRow(row), true, nil
}

// GetExternalPRAdmissionByPRAndHead fetches the immutable admission for (prURL, expectedHeadSHA).
func (s *Store) GetExternalPRAdmissionByPRAndHead(ctx context.Context, prURL, expectedHeadSHA string) (domain.ExternalPRAdmission, bool, error) {
	row, err := s.qr.GetExternalPRAdmissionByPRAndHead(ctx, gen.GetExternalPRAdmissionByPRAndHeadParams{
		PRURL:           prURL,
		ExpectedHeadSha: expectedHeadSHA,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalPRAdmission{}, false, nil
	}
	if err != nil {
		return domain.ExternalPRAdmission{}, false, fmt.Errorf("get external pr admission by pr and head: %w", err)
	}
	return externalAdmissionFromRow(row), true, nil
}

// ListExternalPRAdmissions lists external PR admissions, optionally filtered by project ID.
func (s *Store) ListExternalPRAdmissions(ctx context.Context, projectID domain.ProjectID) ([]domain.ExternalPRAdmission, error) {
	var (
		rows []gen.ExternalPRAdmission
		err  error
	)
	if strings.TrimSpace(string(projectID)) != "" {
		rows, err = s.qr.ListExternalPRAdmissionsByProject(ctx, string(projectID))
	} else {
		rows, err = s.qr.ListExternalPRAdmissions(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("list external pr admissions: %w", err)
	}
	out := make([]domain.ExternalPRAdmission, 0, len(rows))
	for _, row := range rows {
		out = append(out, externalAdmissionFromRow(row))
	}
	return out, nil
}

// UpdateExternalPRAdmissionObservation updates live provider facts while keeping
// immutable admission provenance intact.
func (s *Store) UpdateExternalPRAdmissionObservation(ctx context.Context, a domain.ExternalPRAdmission) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var observedAt sql.NullTime
	if a.ObservedAt != nil {
		observedAt = sql.NullTime{Time: a.ObservedAt.UTC(), Valid: true}
	}
	_, err := s.qw.UpdateExternalPRAdmissionObservation(ctx, gen.UpdateExternalPRAdmissionObservationParams{
		ProviderPRID:   a.ProviderPRID,
		PRState:        a.PRState,
		IsDraft:        a.IsDraft,
		IsMerged:       a.IsMerged,
		IsClosed:       a.IsClosed,
		LiveHeadSha:    a.LiveHeadSHA,
		LiveBaseSha:    a.LiveBaseSHA,
		LiveAuthor:     a.LiveAuthor,
		LiveAuthorType: a.LiveAuthorType,
		LiveAuthorID:   a.LiveAuthorID,
		PRTitle:        a.PRTitle,
		SourceBranch:   a.SourceBranch,
		TargetBranch:   a.TargetBranch,
		ObservedAt:     observedAt,
		UpdatedAt:      a.UpdatedAt.UTC(),
		ID:             a.ID,
	})
	if err != nil {
		return fmt.Errorf("update external pr admission observation: %w", err)
	}
	return nil
}

// UpdateExternalPRAdmissionCheckoutPath records the isolated review checkout directory.
func (s *Store) UpdateExternalPRAdmissionCheckoutPath(ctx context.Context, id, checkoutPath string, updatedAt time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.qw.UpdateExternalPRAdmissionCheckoutPath(ctx, gen.UpdateExternalPRAdmissionCheckoutPathParams{
		ReviewCheckoutPath: checkoutPath,
		UpdatedAt:          updatedAt.UTC(),
		ID:                 id,
	})
	if err != nil {
		return fmt.Errorf("update external pr admission checkout path: %w", err)
	}
	return nil
}

// InsertExternalPRReviewRun inserts a new external PR review run.
func (s *Store) InsertExternalPRReviewRun(ctx context.Context, r domain.ExternalPRReviewRun) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	findingsJSON := r.FindingsJSON
	if findingsJSON == "" {
		encoded, err := json.Marshal(nonNilExternalFindings(r.Findings))
		if err != nil {
			return fmt.Errorf("marshal external review findings: %w", err)
		}
		findingsJSON = string(encoded)
	}
	var deferralRetryAt, completedAt sql.NullTime
	if r.DeferralRetryAt != nil {
		deferralRetryAt = sql.NullTime{Time: r.DeferralRetryAt.UTC(), Valid: true}
	}
	if r.CompletedAt != nil {
		completedAt = sql.NullTime{Time: r.CompletedAt.UTC(), Valid: true}
	}
	err := s.qw.InsertExternalPRReviewRun(ctx, gen.InsertExternalPRReviewRunParams{
		ID:                             r.ID,
		AdmissionID:                    r.AdmissionID,
		ProjectID:                      string(r.ProjectID),
		PRURL:                          r.PRURL,
		TargetHeadSha:                  r.TargetHeadSHA,
		TargetBaseSha:                  r.TargetBaseSHA,
		Harness:                        string(r.Harness),
		Model:                          r.Model,
		Effort:                         r.Effort,
		InterfaceMode:                  string(r.InterfaceMode),
		TriggerSource:                  r.TriggerSource,
		ReviewIntent:                   r.ReviewIntent,
		RereviewReason:                 r.RereviewReason,
		RequestedBy:                    r.RequestedBy,
		Status:                         string(r.Status),
		Verdict:                        string(r.Verdict),
		Body:                           r.Body,
		FindingsJson:                   findingsJSON,
		ReviewerHandleID:               r.ReviewerHandleID,
		DeferralReason:                 r.DeferralReason,
		DeferralRetryAt:                deferralRetryAt,
		GithubReviewID:                 r.GithubReviewID,
		GithubReviewState:              r.GithubReviewState,
		GithubReviewAuthor:             r.GithubReviewAuthor,
		GithubReviewCommitSha:          r.GithubReviewCommitSHA,
		GithubReviewError:              r.GithubReviewError,
		GithubReviewRequestFingerprint: r.GithubReviewRequestFingerprint,
		GithubReviewEvent:              r.GithubReviewEvent,
		GithubReviewExpectedActor:      r.GithubReviewExpectedActor,
		GithubReviewPRAuthor:           r.GithubReviewPRAuthor,
		HandoffStatus:                  r.HandoffStatus,
		CreatedAt:                      r.CreatedAt.UTC(),
		CompletedAt:                    completedAt,
		UpdatedAt:                      r.UpdatedAt.UTC(),
	})
	if err != nil {
		if isSQLiteUnique(err) {
			return domain.ErrDuplicateReviewRun
		}
		return fmt.Errorf("insert external pr review run: %w", err)
	}
	return nil
}

// GetExternalPRReviewRun fetches one external PR review run by ID.
func (s *Store) GetExternalPRReviewRun(ctx context.Context, id string) (domain.ExternalPRReviewRun, bool, error) {
	row, err := s.qr.GetExternalPRReviewRun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalPRReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ExternalPRReviewRun{}, false, fmt.Errorf("get external pr review run: %w", err)
	}
	return externalReviewRunFromRow(row), true, nil
}

// GetExternalPRReviewRunByPRHeadIntent returns an active/completed/deferred run for (prURL, targetHeadSHA, reviewIntent).
func (s *Store) GetExternalPRReviewRunByPRHeadIntent(ctx context.Context, prURL, targetHeadSHA, reviewIntent string) (domain.ExternalPRReviewRun, bool, error) {
	row, err := s.qr.GetExternalPRReviewRunByPRHeadIntent(ctx, gen.GetExternalPRReviewRunByPRHeadIntentParams{
		PRURL:         prURL,
		TargetHeadSha: targetHeadSHA,
		ReviewIntent:  reviewIntent,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalPRReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ExternalPRReviewRun{}, false, fmt.Errorf("get external pr review run by intent: %w", err)
	}
	return externalReviewRunFromRow(row), true, nil
}

// ListExternalPRReviewRunsByAdmission lists all runs for an admission, newest first.
func (s *Store) ListExternalPRReviewRunsByAdmission(ctx context.Context, admissionID string) ([]domain.ExternalPRReviewRun, error) {
	rows, err := s.qr.ListExternalPRReviewRunsByAdmission(ctx, admissionID)
	if err != nil {
		return nil, fmt.Errorf("list external pr review runs by admission: %w", err)
	}
	out := make([]domain.ExternalPRReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, externalReviewRunFromRow(row))
	}
	return out, nil
}

// ListRunningExternalPRReviewRuns lists all external PR review runs currently in running status.
func (s *Store) ListRunningExternalPRReviewRuns(ctx context.Context) ([]domain.ExternalPRReviewRun, error) {
	rows, err := s.qr.ListRunningExternalPRReviewRuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("list running external pr review runs: %w", err)
	}
	out := make([]domain.ExternalPRReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, externalReviewRunFromRow(row))
	}
	return out, nil
}

// ListExternalPRReviewRunsByPRAndHead lists all runs for a (prURL, headSHA), newest first.
func (s *Store) ListExternalPRReviewRunsByPRAndHead(ctx context.Context, prURL, targetHeadSHA string) ([]domain.ExternalPRReviewRun, error) {
	rows, err := s.qr.ListExternalPRReviewRunsByPRAndHead(ctx, gen.ListExternalPRReviewRunsByPRAndHeadParams{
		PRURL:         prURL,
		TargetHeadSha: targetHeadSHA,
	})
	if err != nil {
		return nil, fmt.Errorf("list external pr review runs by pr and head: %w", err)
	}
	out := make([]domain.ExternalPRReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, externalReviewRunFromRow(row))
	}
	return out, nil
}

// UpdateExternalPRReviewRunHandle records the launched reviewer handle on a running run.
func (s *Store) UpdateExternalPRReviewRunHandle(ctx context.Context, id, handleID string, updatedAt time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateExternalPRReviewRunHandle(ctx, gen.UpdateExternalPRReviewRunHandleParams{
		ReviewerHandleID: handleID,
		UpdatedAt:        updatedAt.UTC(),
		ID:               id,
	})
	return n > 0, err
}

// FailExternalPRReviewRun marks a running or deferred run failed with optional publication/handoff reasons.
func (s *Store) FailExternalPRReviewRun(ctx context.Context, id, body, ghState, ghError, handoffStatus string, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	utc := now.UTC()
	n, err := s.qw.FailExternalPRReviewRun(ctx, gen.FailExternalPRReviewRunParams{
		Body:              body,
		GithubReviewState: ghState,
		GithubReviewError: ghError,
		HandoffStatus:     handoffStatus,
		CompletedAt:       sql.NullTime{Time: utc, Valid: true},
		UpdatedAt:         utc,
		ID:                id,
	})
	return n > 0, err
}

// FailRunningExternalPRReviewRun marks an orphaned running run failed without touching completed or deferred runs.
func (s *Store) FailRunningExternalPRReviewRun(ctx context.Context, id, body string, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	utc := now.UTC()
	n, err := s.qw.FailRunningExternalPRReviewRun(ctx, gen.FailRunningExternalPRReviewRunParams{
		Body:        body,
		CompletedAt: sql.NullTime{Time: utc, Valid: true},
		UpdatedAt:   utc,
		ID:          id,
	})
	return n > 0, err
}

// UpdateExternalPRReviewRunDeferred updates the target, deferral reason, and retry deadline on a deferred run.
func (s *Store) UpdateExternalPRReviewRunDeferred(ctx context.Context, id string, harness domain.ReviewerHarness, model, effort, reason string, retryAt *time.Time, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var retry sql.NullTime
	if retryAt != nil {
		retry = sql.NullTime{Time: retryAt.UTC(), Valid: true}
	}
	n, err := s.qw.UpdateExternalPRReviewRunDeferred(ctx, gen.UpdateExternalPRReviewRunDeferredParams{
		Harness:         string(harness),
		Model:           model,
		Effort:          effort,
		DeferralReason:  reason,
		DeferralRetryAt: retry,
		UpdatedAt:       now.UTC(),
		ID:              id,
	})
	return n > 0, err
}

// PromoteDeferredExternalPRReviewRun transitions a deferred run into running with its selected reviewer route.
func (s *Store) PromoteDeferredExternalPRReviewRun(ctx context.Context, id string, harness domain.ReviewerHarness, model, effort string, mode domain.ReviewerInterfaceMode, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.PromoteDeferredExternalPRReviewRun(ctx, gen.PromoteDeferredExternalPRReviewRunParams{
		Harness:       string(harness),
		Model:         model,
		Effort:        effort,
		InterfaceMode: string(mode),
		UpdatedAt:     now.UTC(),
		ID:            id,
	})
	return n > 0, err
}

// CommitExternalPRReviewVerdict atomically commits the AO verdict, findings, and
// initial publication/handoff states on a running external review run.
func (s *Store) CommitExternalPRReviewVerdict(ctx context.Context, r domain.ExternalPRReviewRun) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	findingsJSON := r.FindingsJSON
	if findingsJSON == "" {
		encoded, err := json.Marshal(nonNilExternalFindings(r.Findings))
		if err != nil {
			return false, fmt.Errorf("marshal external review findings: %w", err)
		}
		findingsJSON = string(encoded)
	}
	now := r.UpdatedAt.UTC()
	completedAt := now
	if r.CompletedAt != nil {
		completedAt = r.CompletedAt.UTC()
	}
	n, err := s.qw.CommitExternalPRReviewVerdict(ctx, gen.CommitExternalPRReviewVerdictParams{
		Verdict:                   string(r.Verdict),
		Body:                      r.Body,
		FindingsJson:              findingsJSON,
		GithubReviewState:         r.GithubReviewState,
		Fingerprint:               r.GithubReviewRequestFingerprint,
		GithubReviewEvent:         r.GithubReviewEvent,
		GithubReviewExpectedActor: r.GithubReviewExpectedActor,
		GithubReviewPRAuthor:      r.GithubReviewPRAuthor,
		HandoffStatus:             r.HandoffStatus,
		CompletedAt:               sql.NullTime{Time: completedAt, Valid: true},
		UpdatedAt:                 now,
		ID:                        r.ID,
	})
	return n > 0, err
}

// UpdateExternalPRReviewPublication records the provider publication outcome independently from the AO verdict.
func (s *Store) UpdateExternalPRReviewPublication(ctx context.Context, r domain.ExternalPRReviewRun) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateExternalPRReviewPublication(ctx, gen.UpdateExternalPRReviewPublicationParams{
		GithubReviewID:        r.GithubReviewID,
		GithubReviewState:     r.GithubReviewState,
		GithubReviewAuthor:    r.GithubReviewAuthor,
		GithubReviewCommitSha: r.GithubReviewCommitSHA,
		GithubReviewError:     r.GithubReviewError,
		UpdatedAt:             r.UpdatedAt.UTC(),
		ID:                    r.ID,
	})
	return n > 0, err
}

// UpdateExternalPRReviewHandoff updates the operator-facing handoff status on a completed run.
func (s *Store) UpdateExternalPRReviewHandoff(ctx context.Context, id, handoffStatus string, updatedAt time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateExternalPRReviewHandoff(ctx, gen.UpdateExternalPRReviewHandoffParams{
		HandoffStatus: handoffStatus,
		UpdatedAt:     updatedAt.UTC(),
		ID:            id,
	})
	return n > 0, err
}

// ListPendingExternalPRReviewPublications lists completed external review runs whose
// GitHub publication is still PENDING or DEGRADED.
func (s *Store) ListPendingExternalPRReviewPublications(ctx context.Context) ([]domain.ExternalPRReviewRun, error) {
	rows, err := s.qr.ListPendingExternalPRReviewPublications(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending external pr review publications: %w", err)
	}
	out := make([]domain.ExternalPRReviewRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, externalReviewRunFromRow(row))
	}
	return out, nil
}

func externalAdmissionFromRow(row gen.ExternalPRAdmission) domain.ExternalPRAdmission {
	var observedAt *time.Time
	if row.ObservedAt.Valid {
		t := row.ObservedAt.Time.UTC()
		observedAt = &t
	}
	return domain.ExternalPRAdmission{
		ID:                 row.ID,
		ProjectID:          domain.ProjectID(row.ProjectID),
		Provider:           row.Provider,
		Host:               row.Host,
		Repo:               row.Repo,
		PRNumber:           int(row.PRNumber),
		PRURL:              row.PRURL,
		ExpectedBaseSHA:    row.ExpectedBaseSha,
		ExpectedHeadSHA:    row.ExpectedHeadSha,
		LinkedIssue:        row.LinkedIssue,
		AllowedActor:       row.AllowedActor,
		AdmittedBy:         row.AdmittedBy,
		AdmittedAt:         row.AdmittedAt.UTC(),
		ProviderPRID:       row.ProviderPRID,
		PRState:            row.PRState,
		IsDraft:            row.IsDraft,
		IsMerged:           row.IsMerged,
		IsClosed:           row.IsClosed,
		LiveHeadSHA:        row.LiveHeadSha,
		LiveBaseSHA:        row.LiveBaseSha,
		LiveAuthor:         row.LiveAuthor,
		LiveAuthorType:     row.LiveAuthorType,
		LiveAuthorID:       row.LiveAuthorID,
		PRTitle:            row.PRTitle,
		SourceBranch:       row.SourceBranch,
		TargetBranch:       row.TargetBranch,
		ReviewCheckoutPath: row.ReviewCheckoutPath,
		ObservedAt:         observedAt,
		UpdatedAt:          row.UpdatedAt.UTC(),
	}
}

func externalReviewRunFromRow(row gen.ExternalPRReviewRun) domain.ExternalPRReviewRun {
	var deferralRetryAt, completedAt *time.Time
	if row.DeferralRetryAt.Valid {
		t := row.DeferralRetryAt.Time.UTC()
		deferralRetryAt = &t
	}
	if row.CompletedAt.Valid {
		t := row.CompletedAt.Time.UTC()
		completedAt = &t
	}
	findings := []domain.ExternalPRReviewFinding{}
	if strings.TrimSpace(row.FindingsJson) != "" {
		_ = json.Unmarshal([]byte(row.FindingsJson), &findings)
	}
	if findings == nil {
		findings = []domain.ExternalPRReviewFinding{}
	}
	return domain.ExternalPRReviewRun{
		ID:                             row.ID,
		AdmissionID:                    row.AdmissionID,
		ProjectID:                      domain.ProjectID(row.ProjectID),
		PRURL:                          row.PRURL,
		TargetHeadSHA:                  row.TargetHeadSha,
		TargetBaseSHA:                  row.TargetBaseSha,
		Harness:                        domain.ReviewerHarness(row.Harness),
		Model:                          row.Model,
		Effort:                         row.Effort,
		InterfaceMode:                  domain.ReviewerInterfaceMode(row.InterfaceMode),
		TriggerSource:                  row.TriggerSource,
		ReviewIntent:                   row.ReviewIntent,
		RereviewReason:                 row.RereviewReason,
		RequestedBy:                    row.RequestedBy,
		Status:                         domain.ExternalPRReviewRunStatus(row.Status),
		Verdict:                        domain.ReviewVerdict(row.Verdict),
		Body:                           row.Body,
		Findings:                       findings,
		FindingsJSON:                   row.FindingsJson,
		ReviewerHandleID:               row.ReviewerHandleID,
		DeferralReason:                 row.DeferralReason,
		DeferralRetryAt:                deferralRetryAt,
		GithubReviewID:                 row.GithubReviewID,
		GithubReviewState:              row.GithubReviewState,
		GithubReviewAuthor:             row.GithubReviewAuthor,
		GithubReviewCommitSHA:          row.GithubReviewCommitSha,
		GithubReviewError:              row.GithubReviewError,
		GithubReviewRequestFingerprint: row.GithubReviewRequestFingerprint,
		GithubReviewEvent:              row.GithubReviewEvent,
		GithubReviewExpectedActor:      row.GithubReviewExpectedActor,
		GithubReviewPRAuthor:           row.GithubReviewPRAuthor,
		HandoffStatus:                  row.HandoffStatus,
		CreatedAt:                      row.CreatedAt.UTC(),
		CompletedAt:                    completedAt,
		UpdatedAt:                      row.UpdatedAt.UTC(),
	}
}

func nonNilExternalFindings(in []domain.ExternalPRReviewFinding) []domain.ExternalPRReviewFinding {
	if in == nil {
		return []domain.ExternalPRReviewFinding{}
	}
	return in
}
