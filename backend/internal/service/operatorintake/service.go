// Package operatorintake serves the operator gateway's two work-intake writes:
// schedule an existing issue with an explicit worker route, and create an issue.
package operatorintake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	scheduledintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
)

// Input limits. The title and body limits are GitHub's own.
const (
	MaxTitleRunes = 256
	MaxBodyRunes  = 65536
	MaxLabels     = 20
	MaxLabelRunes = 50
)

const createTimeout = 30 * time.Second

// ErrIssueOutcomeUnknown means GitHub may or may not have created the issue.
var ErrIssueOutcomeUnknown = errors.New("issue creation outcome unknown")

// RejectionKind says why a request was refused.
type RejectionKind int

// The reasons a request is refused before or instead of a write.
const (
	RejectedInvalid RejectionKind = iota
	RejectedNotFound
	RejectedUnavailable
)

// Rejection is a refusal that wrote nothing. The HTTP layer maps it to a status.
type Rejection struct {
	Kind    RejectionKind
	Code    string
	Message string
}

func (r *Rejection) Error() string { return r.Message }

func invalid(code, message string) error { return &Rejection{RejectedInvalid, code, message} }

func notFound(code, message string) error { return &Rejection{RejectedNotFound, code, message} }

func unavailable(message string) error {
	return &Rejection{RejectedUnavailable, "TRACKER_UNAVAILABLE", message}
}

// Store reads configured projects.
type Store interface {
	GetProject(ctx context.Context, projectID string) (domain.ProjectRecord, bool, error)
}

// Scheduler is the one-shot scheduled intake service.
type Scheduler interface {
	Create(ctx context.Context, projectID domain.ProjectID, req scheduledintakesvc.CreateRequest) (domain.TrackerScheduledIntake, error)
}

// ScheduleRequest schedules an existing issue of a configured project.
type ScheduleRequest struct {
	ProjectID  domain.ProjectID    `json:"projectId" minLength:"1"`
	Issue      int                 `json:"issue" minimum:"1"`
	NotBefore  string              `json:"notBefore" minLength:"1"`
	TimeZone   string              `json:"timeZone,omitempty"`
	Assign     bool                `json:"assign,omitempty"`
	Harness    domain.AgentHarness `json:"harness" minLength:"1"`
	Model      string              `json:"model,omitempty"`
	Effort     string              `json:"effort,omitempty"`
	NoFallback *bool               `json:"noFallback,omitempty" description:"Defaults to true: the schedule never spills over to another worker route."`
}

// CreateIssueRequest creates one unassigned issue in the project repository.
type CreateIssueRequest struct {
	Title  string   `json:"title" minLength:"1"`
	Body   string   `json:"body"`
	Labels []string `json:"labels,omitempty"`
}

// Service implements both writes.
type Service struct {
	store    Store
	defaults domain.ProjectDefaults
	schedule Scheduler
	issues   ports.GitHubOperatorIssues
}

// New constructs the service. A nil issues adapter refuses both writes.
func New(store Store, defaults domain.ProjectDefaults, schedule Scheduler, issues ports.GitHubOperatorIssues) *Service {
	return &Service{store: store, defaults: defaults, schedule: schedule, issues: issues}
}

// Schedule checks that the issue exists, then creates the schedule exactly as
// `ao intake schedule` would. Repeating an identical request returns the
// existing schedule; a different active schedule for the issue is a conflict.
func (s *Service) Schedule(ctx context.Context, req ScheduleRequest) (domain.TrackerScheduledIntake, error) {
	var none domain.TrackerScheduledIntake
	if req.Issue < 1 {
		return none, invalid("INVALID_ISSUE", "issue must be a positive issue number")
	}
	if strings.TrimSpace(string(req.Harness)) == "" {
		return none, invalid("INVALID_HARNESS", "harness is required")
	}
	repo, err := s.projectRepo(ctx, req.ProjectID)
	if err != nil {
		return none, err
	}
	issue, found, err := s.issues.FindIssue(ctx, repo, req.Issue)
	if err != nil {
		slog.WarnContext(ctx, "operator intake: issue lookup failed", "project", req.ProjectID, "issue", req.Issue, "error", err)
		return none, unavailable("could not read the issue from GitHub; nothing was scheduled")
	}
	if !found || issue.IsPullRequest {
		return none, notFound("ISSUE_NOT_FOUND", "the project repository has no issue with that number")
	}
	return s.schedule.Create(ctx, req.ProjectID, scheduledintakesvc.CreateRequest{
		Issue:         strconv.Itoa(req.Issue),
		NotBefore:     req.NotBefore,
		TimeZone:      req.TimeZone,
		Assign:        req.Assign,
		Harness:       req.Harness,
		Model:         req.Model,
		Effort:        req.Effort,
		AllowFallback: req.NoFallback != nil && !*req.NoFallback,
	})
}

// CreateIssue creates one issue. An error wrapping ErrIssueOutcomeUnknown means
// the caller must check GitHub before retrying.
func (s *Service) CreateIssue(ctx context.Context, projectID domain.ProjectID, req CreateIssueRequest) (ports.CreatedTrackerIssue, error) {
	var none ports.CreatedTrackerIssue
	title := strings.TrimSpace(req.Title)
	if title == "" || utf8.RuneCountInString(title) > MaxTitleRunes {
		return none, invalid("INVALID_TITLE", fmt.Sprintf("title must contain 1-%d characters", MaxTitleRunes))
	}
	if utf8.RuneCountInString(req.Body) > MaxBodyRunes {
		return none, invalid("INVALID_BODY", fmt.Sprintf("body must not exceed %d characters", MaxBodyRunes))
	}
	if len(req.Labels) > MaxLabels {
		return none, invalid("INVALID_LABELS", fmt.Sprintf("at most %d labels are allowed", MaxLabels))
	}
	for _, label := range req.Labels {
		if strings.TrimSpace(label) == "" || utf8.RuneCountInString(label) > MaxLabelRunes {
			return none, invalid("INVALID_LABELS", fmt.Sprintf("each label must contain 1-%d characters", MaxLabelRunes))
		}
	}
	repo, err := s.projectRepo(ctx, projectID)
	if err != nil {
		return none, err
	}
	// A caller that disconnects must not abort a create already on the wire.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	created, err := s.issues.CreateIssue(createCtx, repo, title, req.Body, req.Labels)
	if err == nil {
		return created, nil
	}
	slog.WarnContext(ctx, "operator intake: issue creation failed", "project", projectID, "error", err)
	if errors.Is(err, ports.ErrTrackerIssueNotCreated) {
		return none, invalid("ISSUE_NOT_CREATED", "GitHub did not create the issue; check the daemon log for its reason")
	}
	return none, fmt.Errorf("%w: %w", ErrIssueOutcomeUnknown, err)
}

func (s *Service) projectRepo(ctx context.Context, projectID domain.ProjectID) (domain.TrackerRepo, error) {
	var none domain.TrackerRepo
	if s.issues == nil {
		return none, unavailable("the daemon has no GitHub tracker configured")
	}
	project, found, err := s.store.GetProject(ctx, string(projectID))
	if err != nil {
		return none, fmt.Errorf("load project: %w", err)
	}
	if !found || !project.ArchivedAt.IsZero() {
		return none, notFound("PROJECT_NOT_FOUND", "project not found")
	}
	intake, _ := project.Config.EffectiveTrackerIntake(s.defaults)
	repo, ok := trackerintake.ProjectRepo(project, intake.WithDefaults())
	if !ok || repo.Provider != domain.TrackerProviderGitHub {
		return none, invalid("TRACKER_REPO_UNSUPPORTED", "the project has no GitHub tracker repository")
	}
	return repo, nil
}
