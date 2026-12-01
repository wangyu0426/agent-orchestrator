package scheduledintake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// Store is the persistence surface required by the scheduled intake service.
type Store interface {
	GetProject(ctx context.Context, projectID string) (domain.ProjectRecord, bool, error)
	ListAllSessions(ctx context.Context) ([]domain.SessionRecord, error)
	CreateTrackerScheduledIntake(ctx context.Context, entry domain.TrackerScheduledIntake) error
	GetTrackerScheduledIntake(ctx context.Context, id string) (domain.TrackerScheduledIntake, bool, error)
	ListTrackerScheduledIntakes(ctx context.Context, projectID string) ([]domain.TrackerScheduledIntake, error)
	UpdateTrackerScheduledIntakeState(ctx context.Context, entry domain.TrackerScheduledIntake) error
	ListTrackerIntakeQuotaDeferrals(ctx context.Context, projectID string) ([]domain.TrackerIntakeQuotaDeferral, error)
	DeleteTrackerIntakeQuotaDeferral(ctx context.Context, projectID string, issueID domain.IssueID) error
}

// CreateRequest is the validated input for scheduling a one-shot tracker intake.
type CreateRequest struct {
	Issue         string
	NotBefore     string
	Harness       domain.AgentHarness
	Model         string
	Effort        string
	AllowFallback bool
}

// Service manages owner-authorized one-shot scheduled tracker intakes.
type Service struct {
	store           Store
	projectDefaults domain.ProjectDefaults
	clock           func() time.Time
}

// New constructs a scheduled intake service.
func New(st Store, projectDefaults domain.ProjectDefaults, clock func() time.Time) *Service {
	if clock == nil {
		clock = time.Now
	}
	return &Service{
		store:           st,
		projectDefaults: projectDefaults,
		clock:           clock,
	}
}

// Create validates and persists a new one-shot scheduled intake entry.
func (s *Service) Create(ctx context.Context, projectID domain.ProjectID, req CreateRequest) (domain.TrackerScheduledIntake, error) {
	release, err := trackerintake.AcquireScheduledAdmissionGate(ctx)
	if err != nil {
		return domain.TrackerScheduledIntake{}, err
	}
	defer release()
	pid := strings.TrimSpace(string(projectID))
	if pid == "" {
		return domain.TrackerScheduledIntake{}, apierr.Invalid("INVALID_PROJECT", "project id is required", nil)
	}
	project, ok, err := s.store.GetProject(ctx, pid)
	if err != nil {
		return domain.TrackerScheduledIntake{}, fmt.Errorf("load project: %w", err)
	}
	if !ok || !project.ArchivedAt.IsZero() {
		return domain.TrackerScheduledIntake{}, apierr.NotFound("PROJECT_NOT_FOUND", "project not found")
	}

	eff, _ := project.Config.EffectiveTrackerIntake(s.projectDefaults)
	intakeCfg := eff.WithDefaults()
	if !intakeCfg.Enabled {
		return domain.TrackerScheduledIntake{}, apierr.Invalid(
			"TRACKER_INTAKE_DISABLED",
			fmt.Sprintf("tracker intake is not enabled for project %s", project.ID),
			nil,
		)
	}
	if err := intakeCfg.Validate(); err != nil {
		return domain.TrackerScheduledIntake{}, apierr.Invalid(
			"INVALID_TRACKER_INTAKE_CONFIG",
			fmt.Sprintf("invalid tracker intake config for project %s: %v", project.ID, err),
			nil,
		)
	}

	notBefore, err := ParseNotBefore(req.NotBefore)
	if err != nil {
		return domain.TrackerScheduledIntake{}, apierr.Invalid("INVALID_NOT_BEFORE", err.Error(), nil)
	}

	issueID, err := s.normalizeIssueID(project, req.Issue)
	if err != nil {
		return domain.TrackerScheduledIntake{}, apierr.Invalid("INVALID_ISSUE", err.Error(), nil)
	}

	harness := domain.AgentHarness(strings.TrimSpace(string(req.Harness)))
	if harness != "" && !slices.Contains(domain.AllHarnesses, harness) {
		return domain.TrackerScheduledIntake{}, apierr.Invalid("INVALID_HARNESS", fmt.Sprintf("unsupported harness %q", harness), nil)
	}

	sessions, err := s.store.ListAllSessions(ctx)
	if err != nil {
		return domain.TrackerScheduledIntake{}, fmt.Errorf("list sessions: %w", err)
	}
	for _, sess := range sessions {
		if trackerintake.ScheduledIssueKey(sess.IssueID) == issueID && !sess.IsTerminated {
			return domain.TrackerScheduledIntake{}, apierr.Conflict(
				"SCHEDULED_INTAKE_SESSION_EXISTS",
				fmt.Sprintf("an active session (%s) already exists for issue %s", sess.ID, issueID),
				nil,
			)
		}
	}

	now := s.clock().UTC()
	entry := domain.TrackerScheduledIntake{
		ID:            newScheduleID(),
		ProjectID:     domain.ProjectID(project.ID),
		IssueID:       issueID,
		NotBefore:     notBefore,
		Harness:       harness,
		Model:         strings.TrimSpace(req.Model),
		Effort:        strings.TrimSpace(req.Effort),
		AllowFallback: req.AllowFallback,
		Status:        domain.TrackerScheduledIntakeScheduled,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	// Invalidate any prior quota deferral for this issue under the admission gate
	// before inserting the new schedule so a cleanup failure never leaves an
	// orphaned active schedule behind and the new route is evaluated fresh.
	if err := s.deleteQuotaDeferralsForIssue(ctx, project.ID, issueID); err != nil {
		return domain.TrackerScheduledIntake{}, fmt.Errorf("clear stale quota deferral for scheduled intake: %w", err)
	}
	if err := s.store.CreateTrackerScheduledIntake(ctx, entry); err != nil {
		if errors.Is(err, store.ErrScheduledIntakeConflict) {
			return domain.TrackerScheduledIntake{}, apierr.Conflict(
				"SCHEDULED_INTAKE_CONFLICT",
				fmt.Sprintf("an active scheduled intake already exists for issue %s", issueID),
				nil,
			)
		}
		return domain.TrackerScheduledIntake{}, fmt.Errorf("create scheduled intake: %w", err)
	}
	return entry, nil
}

// List returns scheduled intakes for a project (or all projects when projectID is empty).
func (s *Service) List(ctx context.Context, projectID domain.ProjectID, includeInactive bool) ([]domain.TrackerScheduledIntake, error) {
	entries, err := s.store.ListTrackerScheduledIntakes(ctx, strings.TrimSpace(string(projectID)))
	if err != nil {
		return nil, fmt.Errorf("list scheduled intakes: %w", err)
	}
	if includeInactive {
		return entries, nil
	}
	active := make([]domain.TrackerScheduledIntake, 0, len(entries))
	for _, entry := range entries {
		if entry.Status.IsActive() {
			active = append(active, entry)
		}
	}
	return active, nil
}

// Cancel cancels an active scheduled intake entry and clears any pending quota deferral.
func (s *Service) Cancel(ctx context.Context, projectID domain.ProjectID, scheduleID, reason string) (domain.TrackerScheduledIntake, error) {
	return s.cancel(ctx, projectID, scheduleID, reason, "")
}

// Reconcile closes a held schedule after the operator acknowledges the ambiguous session.
func (s *Service) Reconcile(ctx context.Context, projectID domain.ProjectID, scheduleID, reason string, sessionID domain.SessionID) (domain.TrackerScheduledIntake, error) {
	sessionID = domain.SessionID(strings.TrimSpace(string(sessionID)))
	if sessionID == "" {
		return domain.TrackerScheduledIntake{}, apierr.Invalid("INVALID_SESSION_ID", "reconciliation requires a session id", nil)
	}
	return s.cancel(ctx, projectID, scheduleID, reason, sessionID)
}

func (s *Service) cancel(ctx context.Context, projectID domain.ProjectID, scheduleID, reason string, reconcileSessionID domain.SessionID) (domain.TrackerScheduledIntake, error) {
	release, err := trackerintake.AcquireScheduledAdmissionGate(ctx)
	if err != nil {
		return domain.TrackerScheduledIntake{}, err
	}
	defer release()
	id := strings.TrimSpace(scheduleID)
	if id == "" {
		return domain.TrackerScheduledIntake{}, apierr.Invalid("INVALID_SCHEDULE_ID", "schedule id is required", nil)
	}
	entry, ok, err := s.store.GetTrackerScheduledIntake(ctx, id)
	if err != nil {
		return domain.TrackerScheduledIntake{}, fmt.Errorf("load scheduled intake: %w", err)
	}
	if !ok || (projectID != "" && entry.ProjectID != projectID) {
		return domain.TrackerScheduledIntake{}, apierr.NotFound("SCHEDULED_INTAKE_NOT_FOUND", "scheduled intake not found")
	}
	if entry.Status == domain.TrackerScheduledIntakeDispatched {
		return domain.TrackerScheduledIntake{}, apierr.Conflict(
			"SCHEDULED_INTAKE_ALREADY_DISPATCHED",
			fmt.Sprintf("scheduled intake %s was already dispatched as session %s", entry.ID, entry.SessionID),
			nil,
		)
	}
	if entry.Status == domain.TrackerScheduledIntakeCancelled {
		if reconcileSessionID != "" && reconcileSessionID != entry.SessionID {
			return domain.TrackerScheduledIntake{}, apierr.Conflict("SCHEDULED_INTAKE_RECONCILIATION_MISMATCH", "cancelled schedule does not match the acknowledged session", nil)
		}
		return entry, nil
	}
	now := s.clock().UTC()
	// A previous spawn may have persisted a session but failed before updating
	// its schedule. Do not acknowledge cancellation of an admitted task.
	sessions, err := s.store.ListAllSessions(ctx)
	if err != nil {
		return domain.TrackerScheduledIntake{}, fmt.Errorf("reconcile sessions before cancel: %w", err)
	}
	for _, session := range sessions {
		switch trackerintake.ClassifyScheduledSession(session, entry) {
		case trackerintake.ScheduledSessionConfirmedDispatch:
			entry.Status = domain.TrackerScheduledIntakeDispatched
			entry.StatusReason = "recovered existing session"
			entry.SessionID = session.ID
			entry.DispatchedAt = session.CreatedAt
			entry.LastEvaluatedAt = now
			entry.UpdatedAt = now
			if err := s.store.UpdateTrackerScheduledIntakeState(ctx, entry); err != nil {
				return domain.TrackerScheduledIntake{}, fmt.Errorf("reconcile scheduled session: %w", err)
			}
			return domain.TrackerScheduledIntake{}, apierr.Conflict("SCHEDULED_INTAKE_ALREADY_DISPATCHED",
				fmt.Sprintf("scheduled intake %s was already dispatched as session %s", entry.ID, session.ID), nil)
		case trackerintake.ScheduledSessionAmbiguousLaunch:
			if entry.SessionID == "" {
				entry.SessionID = session.ID
			}
		}
	}
	if entry.SessionID != "" {
		entry.StatusReason = trackerintake.ScheduledLaunchRecoveryMessage(entry)
		entry.LastEvaluatedAt = now
		entry.UpdatedAt = now
		if reconcileSessionID != entry.SessionID {
			if err := s.store.UpdateTrackerScheduledIntakeState(ctx, entry); err != nil {
				return domain.TrackerScheduledIntake{}, fmt.Errorf("record ambiguous scheduled session: %w", err)
			}
			return domain.TrackerScheduledIntake{}, apierr.Conflict("SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH", entry.StatusReason, nil)
		}
	} else if reconcileSessionID != "" {
		return domain.TrackerScheduledIntake{}, apierr.Conflict("SCHEDULED_INTAKE_NOT_AMBIGUOUS", "scheduled intake has no ambiguous launch to reconcile", nil)
	}
	reason = strings.TrimSpace(reason)
	if reconcileSessionID != "" {
		if reason != "" {
			reason = ": " + reason
		}
		reason = "ambiguous launch closed by operator without retry" + reason
	} else if reason == "" {
		reason = "cancelled by owner"
	}
	entry.Status = domain.TrackerScheduledIntakeCancelled
	entry.StatusReason = reason
	entry.CancelledAt = now
	entry.UpdatedAt = now
	if err := s.store.UpdateTrackerScheduledIntakeState(ctx, entry); err != nil {
		return domain.TrackerScheduledIntake{}, fmt.Errorf("cancel scheduled intake: %w", err)
	}
	_ = s.deleteQuotaDeferralsForIssue(ctx, string(entry.ProjectID), entry.IssueID)
	return entry, nil
}

func (s *Service) deleteQuotaDeferralsForIssue(ctx context.Context, projectID string, issueID domain.IssueID) error {
	deferrals, err := s.store.ListTrackerIntakeQuotaDeferrals(ctx, projectID)
	if err != nil {
		return err
	}
	targetKey := trackerintake.ScheduledIssueKey(issueID)
	for _, d := range deferrals {
		if trackerintake.ScheduledIssueKey(d.IssueID) == targetKey {
			if err := s.store.DeleteTrackerIntakeQuotaDeferral(ctx, projectID, d.IssueID); err != nil {
				return err
			}
		}
	}
	return nil
}

// ParseNotBefore parses an RFC3339 timestamp with an explicit timezone offset
// (Z or +/-HH:MM) and returns its UTC instant, rounding sub-millisecond
// precision up to the next millisecond so storage never admits before the
// requested deadline.
func ParseNotBefore(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("notBefore is required (RFC3339 with timezone offset, e.g. 2026-12-02T07:00:00+11:00)")
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid notBefore %q: must be RFC3339 with timezone offset (e.g. 2026-12-02T07:00:00+11:00)", raw)
	}
	t = t.UTC()
	if rem := t.Nanosecond() % int(time.Millisecond); rem != 0 {
		t = t.Add(time.Millisecond - time.Duration(rem))
	}
	return t, nil
}

func (s *Service) normalizeIssueID(project domain.ProjectRecord, raw string) (domain.IssueID, error) {
	eff, _ := project.Config.EffectiveTrackerIntake(s.projectDefaults)
	return trackerintake.NormalizeScheduledIssueID(project, eff.WithDefaults(), raw)
}

func newScheduleID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "sched_" + hex.EncodeToString(buf[:])
}
