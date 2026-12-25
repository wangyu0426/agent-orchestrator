package scheduledintake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Match normalized requests even after dispatch or cancellation. For a new
// schedule of the same issue the owner must choose a new deadline.
func matchSchedule(schedules []domain.TrackerScheduledIntake, request domain.TrackerScheduledIntake) (domain.TrackerScheduledIntake, error) {
	var match, usedDeadline domain.TrackerScheduledIntake
	for _, entry := range schedules {
		if trackerintake.ScheduledIssueKey(entry.IssueID) != request.IssueID {
			continue
		}
		sameDeadline := entry.NotBefore.Equal(request.NotBefore)
		if entry.ProjectID == request.ProjectID && sameDeadline &&
			entry.Harness == request.Harness && entry.Model == request.Model && entry.Effort == request.Effort &&
			entry.AllowFallback == request.AllowFallback && strings.EqualFold(entry.AssignmentAssignee, request.AssignmentAssignee) {
			if match.ID == "" || entry.Status.IsActive() || (!match.Status.IsActive() && entry.CreatedAt.After(match.CreatedAt)) {
				match = entry
			}
			continue
		}
		if entry.Status.IsActive() {
			return domain.TrackerScheduledIntake{}, apierr.Conflict("SCHEDULED_INTAKE_CONFLICT",
				fmt.Sprintf("issue %s already has a conflicting hold %s in project %s", entry.IssueID, entry.ID, entry.ProjectID), nil)
		}
		if sameDeadline && usedDeadline.ID == "" {
			usedDeadline = entry
		}
	}
	if match.ID == "" && usedDeadline.ID != "" {
		return domain.TrackerScheduledIntake{}, apierr.Conflict("SCHEDULED_INTAKE_CONFLICT",
			fmt.Sprintf("schedule %s in project %s already used this deadline for issue %s. Choose a new not-before time.",
				usedDeadline.ID, usedDeadline.ProjectID, usedDeadline.IssueID), nil)
	}
	return match, nil
}

// assign runs under the admission gate shared with polling and cancellation.
// Any uncertain outcome leaves the durable pending state in place.
func (s *Service) assign(ctx context.Context, entry domain.TrackerScheduledIntake) domain.TrackerScheduledIntake {
	persisted, ok, err := s.store.GetTrackerScheduledIntake(ctx, entry.ID)
	if err != nil || !ok || !persisted.Status.IsActive() || persisted.AssignmentAssignee != entry.AssignmentAssignee {
		entry.StatusReason = "assignment pending: could not verify the durable hold; repeat the same request"
		return entry
	}
	if persisted.AssignmentConfirmed {
		return persisted
	}

	// A held assignment changes nothing on GitHub and stays pending.
	releaseAdmission, err := drainbarrier.Admit(ctx, s.admission, drainbarrier.ScopeForProject(string(persisted.ProjectID)), drainbarrier.SourceResolverAssign)
	if err != nil {
		if errors.Is(err, drainbarrier.ErrHeld) {
			persisted.StatusReason = "assignment pending: a drain barrier holds new admissions; repeat the same request"
			return persisted
		}
		entry.StatusReason = "assignment pending: could not check the drain barrier; repeat the same request"
		return entry
	}
	defer releaseAdmission()

	assignmentCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	entry = persisted
	entry.StatusReason = s.assignIssue(assignmentCtx, persisted)
	entry.AssignmentConfirmed = entry.StatusReason == ""
	entry.UpdatedAt = s.clock().UTC()
	if err := s.store.UpdateTrackerScheduledIntakeState(ctx, entry); err != nil {
		persisted.StatusReason = "assignment pending: could not record the outcome; repeat the same request to verify GitHub assignment"
		return persisted
	}
	return entry
}

func (s *Service) assignIssue(ctx context.Context, entry domain.TrackerScheduledIntake) string {
	const retry = "; repeat the same request to retry"
	if s.assigner == nil {
		return "assignment pending: configure the daemon's GitHub operator credentials" + retry
	}
	issueRef := strings.TrimPrefix(string(entry.IssueID), "github:")
	repository, numberText, _ := strings.Cut(issueRef, "#")
	number, err := strconv.Atoi(numberText)
	if err != nil || number < 1 {
		return "assignment pending: invalid GitHub issue reference"
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: repository}
	login := s.operatorLogin
	if login == "" {
		login, err = s.assigner.AuthenticatedLogin(ctx)
		if err != nil || strings.TrimSpace(login) == "" {
			return "assignment pending: verify the daemon's GitHub operator credentials" + retry
		}
	}
	canWrite, err := s.assigner.HasRepositoryWriteAccess(ctx, repo, login)
	if err != nil || !canWrite {
		return "assignment pending: verify that the GitHub operator has write access to the repository" + retry
	}
	issue, err := s.assigner.GetDependencyIssue(ctx, repo, number)
	if err != nil {
		return "assignment pending: check the GitHub issue and operator access" + retry
	}
	if issue.Number != number || issue.IsPullRequest || issue.State != "open" {
		return "assignment pending: the reference must be an open GitHub issue"
	}
	hasAssignee := func(issue ports.GitHubDependencyIssue) bool {
		return slices.ContainsFunc(issue.Assignees, func(login string) bool {
			return strings.EqualFold(login, entry.AssignmentAssignee)
		})
	}
	if hasAssignee(issue) {
		return ""
	}
	assigned, err := s.assigner.AddAssignee(ctx, repo, number, entry.AssignmentAssignee)
	if err != nil || assigned.Number != number || !hasAssignee(assigned) {
		return "assignment pending: check GitHub issue-write permission and whether the configured intake assignee is assignable" + retry
	}
	return ""
}
