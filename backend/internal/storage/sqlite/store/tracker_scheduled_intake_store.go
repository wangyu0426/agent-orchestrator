package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// ErrScheduledIntakeConflict indicates an active scheduled intake already exists
// for the same project and issue.
var ErrScheduledIntakeConflict = errors.New("active scheduled intake already exists for issue")

// CreateTrackerScheduledIntake persists a new one-shot scheduled intake entry.
// Returns ErrScheduledIntakeConflict if an active schedule already exists for
// the same (project_id, issue_id).
func (s *Store) CreateTrackerScheduledIntake(ctx context.Context, entry domain.TrackerScheduledIntake) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	allowFallback := int64(0)
	if entry.AllowFallback {
		allowFallback = 1
	}
	notBefore := entry.NotBefore.UTC()
	if !notBefore.IsZero() {
		if rem := notBefore.Nanosecond() % int(time.Millisecond); rem != 0 {
			notBefore = notBefore.Add(time.Millisecond - time.Duration(rem))
		}
	}
	err := s.qw.InsertTrackerScheduledIntake(ctx, gen.InsertTrackerScheduledIntakeParams{
		ID:              entry.ID,
		ProjectID:       string(entry.ProjectID),
		IssueID:         string(entry.IssueID),
		NotBefore:       timeToUnixMilli(notBefore),
		Harness:         string(entry.Harness),
		Model:           entry.Model,
		Effort:          entry.Effort,
		AllowFallback:   allowFallback,
		Status:          string(entry.Status),
		StatusReason:    entry.StatusReason,
		SessionID:       string(entry.SessionID),
		CreatedAt:       timeToUnixMilli(entry.CreatedAt),
		UpdatedAt:       timeToUnixMilli(entry.UpdatedAt),
		LastEvaluatedAt: timeToUnixMilli(entry.LastEvaluatedAt),
		DispatchedAt:    timeToUnixMilli(entry.DispatchedAt),
		CancelledAt:     timeToUnixMilli(entry.CancelledAt),

		AssignmentAssignee:  entry.AssignmentAssignee,
		AssignmentConfirmed: boolInt(entry.AssignmentConfirmed),
	})
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ErrScheduledIntakeConflict
		}
		return fmt.Errorf("insert tracker scheduled intake %s: %w", entry.ID, err)
	}
	return nil
}

// GetTrackerScheduledIntake fetches one scheduled intake entry by ID.
func (s *Store) GetTrackerScheduledIntake(ctx context.Context, id string) (domain.TrackerScheduledIntake, bool, error) {
	row, err := s.qr.GetTrackerScheduledIntake(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrackerScheduledIntake{}, false, nil
	}
	if err != nil {
		return domain.TrackerScheduledIntake{}, false, fmt.Errorf("get tracker scheduled intake %s: %w", id, err)
	}
	return scheduledIntakeFromRow(row), true, nil
}

// GetActiveTrackerScheduledIntakeByIssue fetches the active scheduled intake for
// a project/issue pair, if any.
func (s *Store) GetActiveTrackerScheduledIntakeByIssue(ctx context.Context, projectID string, issueID domain.IssueID) (domain.TrackerScheduledIntake, bool, error) {
	row, err := s.qr.GetActiveTrackerScheduledIntakeByIssue(ctx, gen.GetActiveTrackerScheduledIntakeByIssueParams{
		ProjectID: projectID,
		IssueID:   string(issueID),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrackerScheduledIntake{}, false, nil
	}
	if err != nil {
		return domain.TrackerScheduledIntake{}, false, fmt.Errorf("get active tracker scheduled intake for %s/%s: %w", projectID, issueID, err)
	}
	return scheduledIntakeFromRow(row), true, nil
}

// ListTrackerScheduledIntakes lists scheduled intakes across all projects, or
// for one project when projectID is non-empty.
func (s *Store) ListTrackerScheduledIntakes(ctx context.Context, projectID string) ([]domain.TrackerScheduledIntake, error) {
	var (
		rows []gen.TrackerScheduledIntake
		err  error
	)
	if projectID == "" {
		rows, err = s.qr.ListTrackerScheduledIntakes(ctx)
	} else {
		rows, err = s.qr.ListTrackerScheduledIntakesByProject(ctx, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("list tracker scheduled intakes: %w", err)
	}
	return scheduledIntakesFromRows(rows), nil
}

// ListActiveTrackerScheduledIntakesByProject lists scheduled and pending_quota
// entries for one project.
func (s *Store) ListActiveTrackerScheduledIntakesByProject(ctx context.Context, projectID string) ([]domain.TrackerScheduledIntake, error) {
	rows, err := s.qr.ListActiveTrackerScheduledIntakesByProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list active tracker scheduled intakes for project %s: %w", projectID, err)
	}
	return scheduledIntakesFromRows(rows), nil
}

// UpdateTrackerScheduledIntakeState updates the durable lifecycle state of a
// scheduled intake entry.
func (s *Store) UpdateTrackerScheduledIntakeState(ctx context.Context, entry domain.TrackerScheduledIntake) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	current, err := s.qw.GetTrackerScheduledIntake(ctx, entry.ID)
	if err != nil {
		return fmt.Errorf("read tracker scheduled intake %s before update: %w", entry.ID, err)
	}
	if !domain.TrackerScheduledIntakeStatus(current.Status).IsActive() {
		return ErrScheduledIntakeConflict
	}
	if err := s.qw.UpdateTrackerScheduledIntakeState(ctx, gen.UpdateTrackerScheduledIntakeStateParams{
		Status:          string(entry.Status),
		StatusReason:    entry.StatusReason,
		SessionID:       string(entry.SessionID),
		UpdatedAt:       timeToUnixMilli(entry.UpdatedAt),
		LastEvaluatedAt: timeToUnixMilli(entry.LastEvaluatedAt),
		DispatchedAt:    timeToUnixMilli(entry.DispatchedAt),
		CancelledAt:     timeToUnixMilli(entry.CancelledAt),

		AssignmentConfirmed: boolInt(entry.AssignmentConfirmed),
		ID:                  entry.ID,
	}); err != nil {
		return fmt.Errorf("update tracker scheduled intake %s: %w", entry.ID, err)
	}
	return nil
}

func scheduledIntakeFromRow(row gen.TrackerScheduledIntake) domain.TrackerScheduledIntake {
	return domain.TrackerScheduledIntake{
		ID:              row.ID,
		ProjectID:       domain.ProjectID(row.ProjectID),
		IssueID:         domain.IssueID(row.IssueID),
		NotBefore:       unixMilliToTime(row.NotBefore),
		Harness:         domain.AgentHarness(row.Harness),
		Model:           row.Model,
		Effort:          row.Effort,
		AllowFallback:   row.AllowFallback != 0,
		Status:          domain.TrackerScheduledIntakeStatus(row.Status),
		StatusReason:    row.StatusReason,
		SessionID:       domain.SessionID(row.SessionID),
		CreatedAt:       unixMilliToTime(row.CreatedAt),
		UpdatedAt:       unixMilliToTime(row.UpdatedAt),
		LastEvaluatedAt: unixMilliToTime(row.LastEvaluatedAt),
		DispatchedAt:    unixMilliToTime(row.DispatchedAt),
		CancelledAt:     unixMilliToTime(row.CancelledAt),

		AssignmentAssignee:  row.AssignmentAssignee,
		AssignmentConfirmed: row.AssignmentConfirmed == 1,
	}
}

func scheduledIntakesFromRows(rows []gen.TrackerScheduledIntake) []domain.TrackerScheduledIntake {
	out := make([]domain.TrackerScheduledIntake, 0, len(rows))
	for _, row := range rows {
		out = append(out, scheduledIntakeFromRow(row))
	}
	return out
}
