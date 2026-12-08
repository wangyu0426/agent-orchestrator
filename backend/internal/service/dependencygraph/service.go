// Package dependencygraph provides the read-only project graph view backed by
// completed dependency resolver observations.
package dependencygraph

import (
	"context"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// DefaultFreshnessWindow is used when a resolver cadence is not configured.
const DefaultFreshnessWindow = 10 * time.Minute

// Store is the narrow durable read surface for the project graph API.
type Store interface {
	GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error)
	GetTrackerDependencyGraphObservation(ctx context.Context, projectID string) (domain.TrackerDependencyGraphObservation, bool, error)
}

// SchedulerStatusSource reports the live dependency release scheduler state.
// Implementations must not call the tracker.
type SchedulerStatusSource interface {
	TrackerDependencySchedulerStatus(projectID domain.ProjectID) (domain.TrackerDependencySchedulerStatus, bool)
}

// Service composes current project configuration with the resolver's last
// complete observation. It never calls the tracker or starts a resolver scan.
type Service struct {
	store           Store
	staleAfter      time.Duration
	projectDefaults domain.ProjectDefaults
	clock           func() time.Time
	scheduler       SchedulerStatusSource
}

// SetSchedulerStatusSource attaches the running scheduler. Without one, or for
// projects without dependency roots, the view omits scheduler status.
func (s *Service) SetSchedulerStatusSource(source SchedulerStatusSource) {
	s.scheduler = source
}

// New creates a graph reader. freshnessWindow should normally be twice the
// configured dependency-resolver interval.
func New(store Store, freshnessWindow time.Duration, defaults domain.ProjectDefaults) *Service {
	if freshnessWindow <= 0 {
		freshnessWindow = DefaultFreshnessWindow
	}
	return &Service{store: store, staleAfter: freshnessWindow, projectDefaults: defaults, clock: time.Now}
}

// Get returns the current configured roots and the last complete observed
// graph, if one exists. Graph absence remains a successful read with
// freshness=unavailable and complete=false.
func (s *Service) Get(ctx context.Context, projectID domain.ProjectID) (domain.TrackerDependencyGraphView, error) {
	project, found, err := s.store.GetProject(ctx, string(projectID))
	if err != nil {
		return domain.TrackerDependencyGraphView{}, err
	}
	if !found {
		return domain.TrackerDependencyGraphView{}, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	intake, _ := project.Config.EffectiveTrackerIntake(s.projectDefaults)
	intake = intake.WithDefaults()
	resolverInputs, resolverInputsValid := currentResolverInputs(project, intake)
	configuredRoots := append([]domain.TrackerDependencyRoot{}, intake.DependencyRoots...)
	view := domain.TrackerDependencyGraphView{
		ProjectID:       projectID,
		Freshness:       domain.TrackerDependencyGraphAbsent,
		Complete:        false,
		ConfiguredRoots: configuredRoots,
		SnapshotRoots:   []domain.TrackerDependencyGraphRoot{},
		Issues:          []domain.TrackerDependencyGraphIssue{},
		Edges:           []domain.TrackerDependencyGraphEdge{},
	}

	if s.scheduler != nil && intake.Enabled && !intake.Disabled && len(intake.DependencyRoots) > 0 {
		if status, ok := s.scheduler.TrackerDependencySchedulerStatus(projectID); ok {
			view.Scheduler = &status
		}
	}

	observation, exists, err := s.store.GetTrackerDependencyGraphObservation(ctx, string(projectID))
	if err != nil {
		return domain.TrackerDependencyGraphView{}, err
	}
	if !exists {
		return view, nil
	}
	if !observation.LastAttemptAt.IsZero() {
		lastAttempt := observation.LastAttemptAt.UTC()
		view.LastAttemptAt = &lastAttempt
	}
	view.LastScanError = observation.LastScanError
	if observation.Snapshot == nil {
		if observation.LastScanError != "" {
			view.StaleReason = "scan_failed_without_a_complete_snapshot"
		}
		return view, nil
	}

	snapshot := observation.Snapshot
	observedAt := snapshot.ObservedAt.UTC()
	view.Complete = true
	view.SnapshotID = snapshot.SnapshotID
	view.ObservedAt = &observedAt
	view.SnapshotRoots = append([]domain.TrackerDependencyGraphRoot{}, snapshot.Roots...)
	view.Issues = append([]domain.TrackerDependencyGraphIssue{}, snapshot.Issues...)
	view.Edges = append([]domain.TrackerDependencyGraphEdge{}, snapshot.Edges...)
	if view.LastAttemptAt == nil {
		lastAttempt := observedAt
		view.LastAttemptAt = &lastAttempt
	}

	view.Freshness = domain.TrackerDependencyGraphFresh
	switch {
	case observation.LastScanError != "":
		view.Freshness = domain.TrackerDependencyGraphStale
		view.StaleReason = "latest_scan_failed"
	case !sameRoots(configuredRoots, snapshot.Roots):
		view.Freshness = domain.TrackerDependencyGraphStale
		view.StaleReason = "configured_roots_changed"
	case !resolverInputsValid || !sameResolverInputs(resolverInputs, snapshot.ResolverInputs):
		view.Freshness = domain.TrackerDependencyGraphStale
		view.StaleReason = "resolver_inputs_changed"
	case s.clock().UTC().Sub(observedAt) > s.staleAfter:
		view.Freshness = domain.TrackerDependencyGraphStale
		view.StaleReason = "snapshot_expired"
	}
	return view, nil
}

func currentResolverInputs(project domain.ProjectRecord, intake domain.TrackerIntakeConfig) (domain.TrackerDependencyGraphResolverInputs, bool) {
	repository, err := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, intake)
	if err != nil {
		return domain.TrackerDependencyGraphResolverInputs{}, false
	}
	defaultBranch := strings.TrimSpace(project.Config.WithDefaults().DefaultBranch)
	if strings.EqualFold(defaultBranch, domain.DefaultBranchAuto) {
		defaultBranch = domain.DefaultBranchAuto
	}
	return domain.TrackerDependencyGraphResolverInputs{
		Repository:           repository,
		DefaultBranch:        defaultBranch,
		NoPRCompletionPolicy: intake.NoPRCompletionPolicy,
	}, true
}

func sameResolverInputs(current, observed domain.TrackerDependencyGraphResolverInputs) bool {
	if observed.Repository == "" || !strings.EqualFold(strings.TrimSpace(current.Repository), strings.TrimSpace(observed.Repository)) {
		return false
	}
	if observed.ExpectedBase == "" || current.DefaultBranch != observed.DefaultBranch || current.NoPRCompletionPolicy != observed.NoPRCompletionPolicy {
		return false
	}
	if current.DefaultBranch != domain.DefaultBranchAuto && current.DefaultBranch != observed.ExpectedBase {
		return false
	}
	return true
}

func sameRoots(configured []domain.TrackerDependencyRoot, observed []domain.TrackerDependencyGraphRoot) bool {
	if len(configured) != len(observed) {
		return false
	}
	byIssue := make(map[int]string, len(observed))
	for _, root := range observed {
		byIssue[root.Issue] = root.ReleaseAssignee
	}
	for _, root := range configured {
		if assignee, ok := byIssue[root.Issue]; !ok || assignee != root.ReleaseAssignee {
			return false
		}
	}
	return true
}
