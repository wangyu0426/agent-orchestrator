package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// UpsertTrackerIntakeQuotaDeferral saves the bounded retry and quota evidence
// for one tracker task. Route and window summaries contain no provider secrets.
func (s *Store) UpsertTrackerIntakeQuotaDeferral(ctx context.Context, deferral domain.TrackerIntakeQuotaDeferral) error {
	routes, err := json.Marshal(struct {
		RouteConstraints []domain.WorkerQuotaTarget `json:"routeConstraints"`
		Decision         string                     `json:"decision,omitempty"`
	}{RouteConstraints: deferral.RouteConstraints, Decision: deferral.Decision})
	if err != nil {
		return fmt.Errorf("encode tracker intake quota routes: %w", err)
	}
	windows, err := json.Marshal(deferral.QuotaWindows)
	if err != nil {
		return fmt.Errorf("encode tracker intake quota windows: %w", err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.UpsertTrackerIntakeQuotaDeferral(ctx, gen.UpsertTrackerIntakeQuotaDeferralParams{
		ProjectID:            string(deferral.ProjectID),
		IssueID:              string(deferral.IssueID),
		RouteConstraintsJson: string(routes),
		QuotaWindowsJson:     string(windows),
		Reason:               deferral.Reason,
		ResetHintAt:          timeToUnixMilli(deferral.ResetHintAt),
		NextCheckAt:          timeToUnixMilli(deferral.NextCheckAt),
		LastQuotaObservedAt:  timeToUnixMilli(deferral.LastQuotaObservationAt),
		UpdatedAt:            timeToUnixMilli(deferral.UpdatedAt),
	}); err != nil {
		return fmt.Errorf("save tracker intake quota deferral for %s/%s: %w", deferral.ProjectID, deferral.IssueID, err)
	}
	return nil
}

// ListTrackerIntakeQuotaDeferrals reads every deferred issue for one project.
func (s *Store) ListTrackerIntakeQuotaDeferrals(ctx context.Context, projectID string) ([]domain.TrackerIntakeQuotaDeferral, error) {
	rows, err := s.qr.ListTrackerIntakeQuotaDeferrals(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list tracker intake quota deferrals for project %s: %w", projectID, err)
	}
	deferrals := make([]domain.TrackerIntakeQuotaDeferral, 0, len(rows))
	for _, row := range rows {
		deferral := domain.TrackerIntakeQuotaDeferral{
			ProjectID:              domain.ProjectID(row.ProjectID),
			IssueID:                domain.IssueID(row.IssueID),
			Reason:                 row.Reason,
			ResetHintAt:            unixMilliToTime(row.ResetHintAt),
			NextCheckAt:            unixMilliToTime(row.NextCheckAt),
			LastQuotaObservationAt: unixMilliToTime(row.LastQuotaObservedAt),
			UpdatedAt:              unixMilliToTime(row.UpdatedAt),
		}
		var routeSnapshot struct {
			RouteConstraints []domain.WorkerQuotaTarget `json:"routeConstraints"`
			Decision         string                     `json:"decision,omitempty"`
		}
		if err := json.Unmarshal([]byte(row.RouteConstraintsJson), &routeSnapshot); err == nil {
			deferral.RouteConstraints = routeSnapshot.RouteConstraints
			deferral.Decision = routeSnapshot.Decision
		} else if err := json.Unmarshal([]byte(row.RouteConstraintsJson), &deferral.RouteConstraints); err != nil {
			return nil, fmt.Errorf("decode tracker intake quota routes for %s/%s: %w", row.ProjectID, row.IssueID, err)
		}
		if err := json.Unmarshal([]byte(row.QuotaWindowsJson), &deferral.QuotaWindows); err != nil {
			return nil, fmt.Errorf("decode tracker intake quota windows for %s/%s: %w", row.ProjectID, row.IssueID, err)
		}
		deferrals = append(deferrals, deferral)
	}
	return deferrals, nil
}

// DeleteTrackerIntakeQuotaDeferral removes stale, cancelled, completed, or
// successfully dispatched issue state.
func (s *Store) DeleteTrackerIntakeQuotaDeferral(ctx context.Context, projectID string, issueID domain.IssueID) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.DeleteTrackerIntakeQuotaDeferral(ctx, gen.DeleteTrackerIntakeQuotaDeferralParams{
		ProjectID: projectID,
		IssueID:   string(issueID),
	}); err != nil {
		return fmt.Errorf("delete tracker intake quota deferral for %s/%s: %w", projectID, issueID, err)
	}
	return nil
}

// DeleteTrackerIntakeQuotaDeferralsForProject clears pending work when intake
// is disabled or its authorization rule is removed.
func (s *Store) DeleteTrackerIntakeQuotaDeferralsForProject(ctx context.Context, projectID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.DeleteTrackerIntakeQuotaDeferralsForProject(ctx, projectID); err != nil {
		return fmt.Errorf("delete tracker intake quota deferrals for project %s: %w", projectID, err)
	}
	return nil
}

func timeToUnixMilli(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().UnixMilli()
}

func unixMilliToTime(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}
