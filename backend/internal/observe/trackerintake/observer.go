// Package trackerintake implements the opt-in issue-intake observer. It polls a
// project's configured tracker for eligible issues and starts one worker session
// per issue, leaving PR/lifecycle handling to the existing observers.
package trackerintake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/sentryobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/telemetrymeta"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

const (
	// DefaultTickInterval is intentionally slower than runtime liveness checks:
	// intake is a backlog sweep, not an interactive status surface.
	DefaultTickInterval = time.Minute
	// DefaultFailureBackoff suppresses repeated polls for a project after an
	// intake failure. The observer retries automatically after this window.
	DefaultFailureBackoff = 5 * time.Minute
	// DefaultQuotaDeferralRecheckInterval bounds how long a quota-deferred issue
	// waits before admission is re-evaluated against current quota evidence.
	DefaultQuotaDeferralRecheckInterval = 5 * time.Minute
	// maxIntakePromptLen mirrors the session HTTP prompt limit. Intake uses the
	// session service directly, so it must enforce the same boundary itself.
	maxIntakePromptLen = 16 << 10

	intakePromptTruncationNotice = "\n\n[Issue content truncated to fit the session prompt limit. Open the linked issue for the full details.]\n"
	intakePromptFooter           = "\nImplement the requested change in this repository, run the relevant checks, and open or update a pull request when ready."
)

// Store provides project state and publication synchronization for intake.
type Store interface {
	ListProjects(ctx context.Context) ([]domain.ProjectRecord, error)
	ListAllSessions(ctx context.Context) ([]domain.SessionRecord, error)
	GetProject(ctx context.Context, projectID string) (domain.ProjectRecord, bool, error)
	ListTrackerIntakeQuotaDeferrals(ctx context.Context, projectID string) ([]domain.TrackerIntakeQuotaDeferral, error)
	UpsertTrackerIntakeQuotaDeferral(ctx context.Context, deferral domain.TrackerIntakeQuotaDeferral) error
	DeleteTrackerIntakeQuotaDeferral(ctx context.Context, projectID string, issueID domain.IssueID) error
	DeleteTrackerIntakeQuotaDeferralsForProject(ctx context.Context, projectID string) error
	AcquireTrackerDependencyGraphIssueGate(context.Context, string, int, string) (func(), bool, error)
}

// ScheduledIntakeStore is an optional store capability for one-shot scheduled
// tracker intakes with explicit not-before admission.
type ScheduledIntakeStore interface {
	ListTrackerScheduledIntakes(ctx context.Context, projectID string) ([]domain.TrackerScheduledIntake, error)
	UpdateTrackerScheduledIntakeState(ctx context.Context, entry domain.TrackerScheduledIntake) error
}

// scheduledAdmissionGate serializes schedule mutations and ordinary/scheduled
// intake admission in the daemon. The daemon's data-directory lock excludes
// a second daemon; persisted schedule/session records survive restarts.
var scheduledAdmissionGate = make(chan struct{}, 1)

// AcquireScheduledAdmissionGate is shared by schedule Create/Cancel and Poll.
func AcquireScheduledAdmissionGate(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case scheduledAdmissionGate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-scheduledAdmissionGate
			return nil, err
		}
		return func() { <-scheduledAdmissionGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Spawner is the session creation surface used by intake.
type Spawner interface {
	Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error)
}

// TrackerResolver picks the tracker adapter for a project's configured
// provider.
type TrackerResolver interface {
	Resolve(provider domain.TrackerProvider) (ports.Tracker, error)
}

// SingleTrackerResolver returns the same tracker for one specific provider and
// refuses every other provider. It exists so single-provider deployments don't
// need to construct a map.
type SingleTrackerResolver struct {
	Provider domain.TrackerProvider
	Adapter  ports.Tracker
}

// Resolve returns the wrapped adapter when the requested provider matches, or
// when the resolver was constructed without a provider pin.
func (s SingleTrackerResolver) Resolve(provider domain.TrackerProvider) (ports.Tracker, error) {
	if s.Adapter == nil {
		return nil, fmt.Errorf("tracker intake: no adapter for provider %q", provider)
	}
	if s.Provider == "" || provider == "" || provider == s.Provider {
		return s.Adapter, nil
	}
	return nil, fmt.Errorf("tracker intake: no adapter for provider %q", provider)
}

// Config holds optional observer knobs. Zero values use production defaults.
type Config struct {
	Tick                         time.Duration
	FailureBackoff               time.Duration
	QuotaDeferralRecheckInterval time.Duration
	Clock                        func() time.Time
	Logger                       *slog.Logger
	ProjectDefaults              domain.ProjectDefaults
}

// Observer polls configured projects and starts sessions for eligible issues.
type Observer struct {
	pollMu                       sync.Mutex
	resolver                     TrackerResolver
	store                        Store
	spawner                      Spawner
	tick                         time.Duration
	projectDefaults              domain.ProjectDefaults
	failureBackoff               time.Duration
	quotaDeferralRecheckInterval time.Duration
	clock                        func() time.Time
	logger                       *slog.Logger
	backoffUntil                 map[string]time.Time
	rotation                     int
}

// New constructs an Observer with safe defaults.
func New(resolver TrackerResolver, store Store, spawner Spawner, cfg Config) *Observer {
	o := &Observer{
		resolver: resolver, store: store, spawner: spawner, tick: cfg.Tick,
		failureBackoff: cfg.FailureBackoff, quotaDeferralRecheckInterval: cfg.QuotaDeferralRecheckInterval,
		clock: cfg.Clock, logger: cfg.Logger, projectDefaults: cfg.ProjectDefaults, backoffUntil: map[string]time.Time{},
	}
	if o.tick <= 0 {
		o.tick = DefaultTickInterval
	}
	if o.failureBackoff <= 0 {
		o.failureBackoff = DefaultFailureBackoff
	}
	if o.quotaDeferralRecheckInterval <= 0 {
		o.quotaDeferralRecheckInterval = DefaultQuotaDeferralRecheckInterval
	}
	if o.clock == nil {
		o.clock = time.Now
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	return o
}

// Start launches the observer loop. The first poll runs immediately inside the
// goroutine, keeping daemon startup non-blocking.
func (o *Observer) Start(ctx context.Context) <-chan struct{} {
	return observe.StartPollLoop(ctx, o.tick, o.Poll, o.logger, "tracker intake")
}

// Poll runs one synchronous intake pass. Store discovery failures are returned
// because they prevent the pass from knowing the current world; provider and
// spawn failures are logged and skipped so one bad issue/project does not block
// the rest of the daemon.
func (o *Observer) Poll(ctx context.Context) error {
	if !o.pollMu.TryLock() {
		return nil
	}
	defer o.pollMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.resolver == nil || o.store == nil || o.spawner == nil {
		return nil
	}
	release, err := AcquireScheduledAdmissionGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	now := o.clock().UTC()
	projects, err := o.store.ListProjects(ctx)
	if err != nil {
		return err
	}
	enabledProjects := make([]domain.ProjectRecord, 0, len(projects))
	for _, project := range projects {
		if project.ArchivedAt.IsZero() {
			if eff, _ := project.Config.EffectiveTrackerIntake(o.projectDefaults); eff.Enabled {
				enabledProjects = append(enabledProjects, project)
				continue
			}
		}
		if err := o.store.DeleteTrackerIntakeQuotaDeferralsForProject(ctx, project.ID); err != nil {
			return fmt.Errorf("clear disabled tracker intake quota deferrals for project %s: %w", project.ID, err)
		}
	}
	if len(enabledProjects) == 0 {
		return nil
	}
	sessions, err := o.store.ListAllSessions(ctx)
	if err != nil {
		return err
	}
	schedStore, _ := o.store.(ScheduledIntakeStore)
	schedulesByProject := make(map[domain.ProjectID][]domain.TrackerScheduledIntake)
	scheduledHolds := make(map[domain.IssueID]domain.TrackerScheduledIntake)
	if schedStore != nil {
		schedules, err := schedStore.ListTrackerScheduledIntakes(ctx, "")
		if err != nil {
			return fmt.Errorf("list scheduled intakes: %w", err)
		}
		for _, entry := range schedules {
			key := ScheduledIssueKey(entry.IssueID)
			if preferScheduledHold(entry, scheduledHolds[key]) {
				scheduledHolds[key] = entry
			}
		}
		for _, entry := range scheduledHolds {
			schedulesByProject[entry.ProjectID] = append(schedulesByProject[entry.ProjectID], entry)
		}
	}

	seen := seenIssueIDs(sessions)
	activeDependencies := dependencyresolver.ActiveIssueKeys(sessions)
	// Rotate the starting project each poll so a project listed first cannot
	// take every freed slot while later projects starve.
	if n := len(enabledProjects); n > 1 {
		start := o.rotation % n
		o.rotation++
		enabledProjects = append(append([]domain.ProjectRecord{}, enabledProjects[start:]...), enabledProjects[:start]...)
	}
	for _, project := range enabledProjects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if until, ok := o.backoffUntil[project.ID]; ok && now.Before(until) {
			o.logger.Debug("tracker intake: project in failure backoff", "project", project.ID, "until", until)
			continue
		}
		if failed := o.pollProject(ctx, project, seen, activeDependencies, now, schedStore, schedulesByProject[domain.ProjectID(project.ID)], scheduledHolds); failed {
			o.backoffUntil[project.ID] = now.Add(o.failureBackoff)
		} else {
			delete(o.backoffUntil, project.ID)
		}
	}
	return nil
}

// preferScheduledHold gives an active replacement priority over terminal history.
func preferScheduledHold(entry, current domain.TrackerScheduledIntake) bool {
	if current.ID == "" {
		return true
	}
	if entry.Status.IsActive() != current.Status.IsActive() {
		return entry.Status.IsActive()
	}
	if entry.CreatedAt.Equal(current.CreatedAt) {
		return entry.ID > current.ID
	}
	return entry.CreatedAt.After(current.CreatedAt)
}

// pollProject returns failed=true for conditions that should be retried after a
// backoff window rather than logged on every poll.
func (o *Observer) pollProject(ctx context.Context, project domain.ProjectRecord, seen map[domain.IssueID]bool, activeDependencies map[string]bool, now time.Time, schedStore ScheduledIntakeStore, schedules []domain.TrackerScheduledIntake, scheduledHolds map[domain.IssueID]domain.TrackerScheduledIntake) (failed bool) {
	eff, _ := project.Config.EffectiveTrackerIntake(o.projectDefaults)
	cfg := eff.WithDefaults()
	if !cfg.Enabled {
		return false
	}
	if err := cfg.Validate(); err != nil {
		o.logger.Warn("tracker intake: skipping project with invalid config", "project", project.ID, "err", err)
		return true
	}
	repo, ok := trackerRepo(project, cfg)
	if !ok {
		o.logger.Warn("tracker intake: skipping project without tracker scope", "project", project.ID, "provider", cfg.Provider, "origin", project.RepoOriginURL)
		return true
	}
	tracker, err := o.resolver.Resolve(cfg.Provider)
	if err != nil {
		o.logger.Warn("tracker intake: no adapter for provider", "project", project.ID, "provider", cfg.Provider, "err", err)
		return true
	}
	var dependencyTracker ports.GitHubDependencyTracker
	var expectedBase string
	rootIssues := make(map[int]bool, len(cfg.DependencyRoots))
	// Root manifests are the only dependency source. They are read lazily, at
	// most once per project poll, and only when an assigned issue needs a
	// dependency admission decision.
	var rootManifests *dependencyresolver.Manifests
	var rootManifestsErr error
	if len(cfg.DependencyRoots) > 0 {
		if repo.Provider != domain.TrackerProviderGitHub {
			o.logger.Error("tracker intake: dependency roots require GitHub", "project", project.ID, "provider", repo.Provider)
			return true
		}
		var ok bool
		dependencyTracker, ok = tracker.(ports.GitHubDependencyTracker)
		if !ok {
			o.logger.Error("tracker intake: GitHub dependency admission capability unavailable", "project", project.ID)
			return true
		}
		expectedBase = strings.TrimSpace(project.Config.DefaultBranch)
		if expectedBase == "" || strings.EqualFold(expectedBase, domain.DefaultBranchAuto) {
			expectedBase, err = dependencyTracker.DefaultBranch(ctx, repo)
			if err != nil {
				o.logger.Error("tracker intake: resolve dependency target branch failed", "project", project.ID, "repo", repo.Native, "err", err)
				return true
			}
		}
		for _, root := range cfg.DependencyRoots {
			rootIssues[root.Issue] = true
		}
	}
	issues, err := tracker.List(ctx, repo, domain.ListFilter{
		State:    domain.ListOpen,
		Assignee: cfg.Assignee,
	})
	if err != nil {
		o.logger.Error("tracker intake: list issues failed", "project", project.ID, "repo", repo.Native, "err", err)
		return true
	}
	persistedDeferrals, err := o.store.ListTrackerIntakeQuotaDeferrals(ctx, project.ID)
	if err != nil {
		o.logger.Error("tracker intake: list quota deferrals failed", "project", project.ID, "err", err)
		return true
	}
	deferrals := make(map[domain.IssueID]domain.TrackerIntakeQuotaDeferral, len(persistedDeferrals))
	for _, deferral := range persistedDeferrals {
		deferrals[deferral.IssueID] = deferral
	}
	scheduledByIssue := make(map[domain.IssueID]domain.TrackerScheduledIntake)
	if len(schedules) > 0 {
		for _, entry := range schedules {
			scheduledByIssue[ScheduledIssueKey(entry.IssueID)] = entry
		}
		// A matching uncommitted launch holds admission even if the session
		// terminated. Persist its ID so the hold survives loss of the session row.
		if len(scheduledByIssue) > 0 {
			sessions, err := o.store.ListAllSessions(ctx)
			if err != nil {
				o.logger.Error("tracker intake: reconcile scheduled sessions failed", "project", project.ID, "err", err)
				return true
			}
			for _, session := range sessions {
				key := ScheduledIssueKey(session.IssueID)
				entry, ok := scheduledByIssue[key]
				if !ok || !entry.Status.IsActive() {
					continue
				}
				switch ClassifyScheduledSession(session, entry) {
				case ScheduledSessionConfirmedDispatch:
					o.markScheduledIntakeDispatched(ctx, schedStore, entry, session.ID, now)
					entry.Status = domain.TrackerScheduledIntakeDispatched
					scheduledByIssue[key] = entry
				case ScheduledSessionAmbiguousLaunch:
					if entry.SessionID == "" {
						entry.SessionID = session.ID
						scheduledByIssue[key] = entry
						o.updateScheduledIntakeStatus(ctx, schedStore, entry, entry.Status, ScheduledLaunchRecoveryMessage(entry), now)
					}
				}
			}
		}
	}
	// Provider list order is unspecified. Admit oldest (lowest number) first so
	// the queue is FIFO and a capacity-refused issue stays at the head across polls.
	issues = sortIssuesOldestFirst(issues)
	authorized := make(map[domain.IssueID]bool, len(issues))
	processed := make(map[domain.IssueID]bool, len(issues))
	var spawnFailed bool
	// capacityFull latches on the first capacity refusal in this poll: later
	// issues stay queued behind it so intake order (FIFO) is never inverted.
	var capacityFull bool
	for _, issue := range issues {
		if ctx.Err() != nil {
			return true
		}
		if issue.State != domain.IssueOpen || !issueMatchesConfig(issue, cfg) {
			continue
		}
		issueID := CanonicalIssueID(issue.ID)
		if issueID == "" {
			continue
		}
		scheduleKey := ScheduledIssueKey(issueID)
		authorized[scheduleKey] = true
		if processed[scheduleKey] {
			continue
		}
		processed[scheduleKey] = true
		sched, hasSched := scheduledByIssue[scheduleKey]
		if hold, held := scheduledHolds[scheduleKey]; held && hold.ProjectID != domain.ProjectID(project.ID) {
			o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "scheduled hold belongs to another project")
			continue
		}
		if hasSched && sched.AssignmentAssignee != "" && !sched.AssignmentConfirmed && sched.Status.IsActive() {
			continue
		}
		if hasSched && !sched.Status.IsActive() {
			o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "schedule terminal hold")
			continue
		}
		if hasSched && sched.SessionID != "" {
			o.logger.Warn("tracker intake: failing closed on ambiguous scheduled launch",
				"project", project.ID, "issue", issueID, "schedule_id", sched.ID, "session", sched.SessionID)
			continue
		}
		if seen[scheduleKey] {
			o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "session already exists")
			if hasSched {
				o.cancelScheduledIntake(ctx, schedStore, sched, "session already exists", now)
				sched.Status = domain.TrackerScheduledIntakeCancelled
				scheduledByIssue[scheduleKey] = sched
			}
			continue
		}
		if hasSched && now.Before(sched.NotBefore) {
			o.logger.Debug("tracker intake: issue gated by scheduled not-before",
				"project", project.ID, "issue", issueID, "schedule_id", sched.ID, "not_before", sched.NotBefore)
			continue
		}
		if repo.Provider == domain.TrackerProviderGitHub {
			if fence, ok := o.store.(interface {
				IsTrackerDependencyGraphIssueFenced(context.Context, string, int, string) (bool, error)
			}); ok {
				number, valid := issueNumberForRepo(issue.ID.Native, repo.Native)
				if valid {
					fenced, err := fence.IsTrackerDependencyGraphIssueFenced(ctx, project.ID, number, issue.Body)
					if err != nil {
						o.logger.Error("tracker intake: dependency graph publication fence unavailable", "project", project.ID, "issue", issueID, "err", err)
						return true
					}
					if fenced {
						o.logger.Info("tracker intake: issue fenced during dependency graph publication", "project", project.ID, "issue", issueID)
						continue
					}
				}
			}
		}
		var requiredBaseCommits []string
		if len(cfg.DependencyRoots) > 0 {
			number, ok := issueNumberForRepo(issue.ID.Native, repo.Native)
			if !ok {
				o.logger.Error("tracker intake: dependency admission issue identity is malformed", "project", project.ID, "issue", issueID)
				spawnFailed = true
				continue
			}
			if rootIssues[number] {
				o.logger.Info("tracker intake: configured root is discovery-only", "project", project.ID, "issue", issueID)
				o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "configured dependency root")
				continue
			}
			if rootManifests == nil && rootManifestsErr == nil {
				rootManifests, rootManifestsErr = dependencyresolver.ReadManifests(ctx, dependencyTracker, repo, cfg.DependencyRoots)
			}
			var admission dependencyresolver.Result
			err := rootManifestsErr
			if err == nil {
				admission, err = dependencyresolver.CheckAdmissionWithPolicy(ctx, dependencyTracker, repo, rootManifests, number, expectedBase, activeDependencies, cfg.NoPRCompletionPolicy)
			}
			if err != nil {
				o.logger.Error("tracker intake: dependency admission check failed", "project", project.ID, "issue", issueID, "err", err)
				spawnFailed = true
				continue
			}
			if admission.State != dependencyresolver.StateReady {
				attrs := []any{"project", project.ID, "issue", issueID, "state", admission.State, "reason", admission.Reason}
				if len(admission.Blockers) > 0 {
					attrs = append(attrs, "blockers", admission.Blockers)
				}
				if admission.State == dependencyresolver.StateError {
					o.logger.Warn("tracker intake: issue denied by dependency gate", attrs...)
					spawnFailed = true
				} else {
					o.logger.Info("tracker intake: issue not ready under dependency gate", attrs...)
				}
				o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "dependency admission changed")
				if hasSched {
					o.updateScheduledIntakeStatus(ctx, schedStore, sched, domain.TrackerScheduledIntakeScheduled, "dependency gate: "+admission.Reason, now)
				}
				continue
			}
			requiredBaseCommits = admission.RequiredMergeCommits
		}
		if deferral, deferred := deferrals[issueID]; deferred && now.Before(deferral.NextCheckAt) {
			o.logger.Debug("tracker intake: issue waiting for quota recheck",
				"project", project.ID, "issue", issueID, "admission_decision", deferral.Decision, "reason", deferral.Reason,
				"next_check_at", deferral.NextCheckAt, "reset_hint_at", deferral.ResetHintAt,
				"last_quota_observation_at", deferral.LastQuotaObservationAt,
				"route_constraints", deferral.RouteConstraints, "quota_windows", deferral.QuotaWindows)
			continue
		}
		var releaseGraphGate func()
		if repo.Provider == domain.TrackerProviderGitHub {
			number, valid := issueNumberForRepo(issue.ID.Native, repo.Native)
			if !valid {
				o.logger.Error("tracker intake: dependency graph gate issue identity is malformed", "project", project.ID, "issue", issueID)
				spawnFailed = true
				continue
			}
			release, allowed, gateErr := o.store.AcquireTrackerDependencyGraphIssueGate(ctx, project.ID, number, issue.Body)
			if gateErr != nil {
				o.logger.Error("tracker intake: dependency graph publication gate unavailable", "project", project.ID, "issue", issueID, "err", gateErr)
				return true
			}
			if !allowed {
				o.logger.Info("tracker intake: issue fenced before spawn", "project", project.ID, "issue", issueID)
				continue
			}
			releaseGraphGate = release

			// The initial project list is a poll snapshot. A dependency graph may
			// have been published while this issue was being listed or admitted;
			// refresh the intake policy under the same gate held through Spawn so
			// an old no-roots config cannot start a newly configured root or child.
			currentProject, found, readErr := o.store.GetProject(ctx, project.ID)
			if readErr != nil {
				releaseGraphGate()
				o.logger.Error("tracker intake: refresh project config before spawn failed", "project", project.ID, "issue", issueID, "err", readErr)
				return true
			}
			if !found || !currentProject.ArchivedAt.IsZero() {
				releaseGraphGate()
				continue
			}
			currentEffective, _ := currentProject.Config.EffectiveTrackerIntake(o.projectDefaults)
			currentCfg := currentEffective.WithDefaults()
			currentRepo, currentRepoOK := trackerRepo(currentProject, currentCfg)
			if !currentCfg.Enabled || currentCfg.Validate() != nil || !currentRepoOK || currentRepo != repo ||
				!sameIntakeSnapshot(project, currentProject, cfg, currentCfg) {
				releaseGraphGate()
				o.logger.Info("tracker intake: project config changed before spawn; deferring issue", "project", project.ID, "issue", issueID)
				o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "effective intake config changed")
				continue
			}
		}
		spawnCfg := ports.SpawnConfig{
			ProjectID:                 domain.ProjectID(project.ID),
			IssueID:                   issueID,
			Kind:                      domain.KindWorker,
			Prompt:                    BuildIssuePrompt(issue),
			CreatedBy:                 domain.SessionCreatedByAutomation,
			RequireFreshDefaultBranch: len(cfg.DependencyRoots) > 0,
			RequiredBaseBranch:        expectedBase,
			RequiredBaseCommits:       requiredBaseCommits,
		}
		if hasSched {
			allowFallback := sched.AllowFallback
			spawnCfg.EnforceWorkerQuota = true
			spawnCfg.AllowQuotaFallback = &allowFallback
			spawnCfg.RequireFreshQuota = true
			reqKey := ScheduledIntakeClientRequestPrefix(sched.ID) + strconv.FormatInt(now.UnixNano(), 10)
			spawnCfg.ClientRequestID = reqKey
			spawnCfg.ClientRequestHash = reqKey
			if sched.Harness != "" {
				spawnCfg.Harness = sched.Harness
			}
			if sched.Model != "" {
				spawnCfg.AgentConfig.Model = sched.Model
			}
			if sched.Effort != "" {
				spawnCfg.AgentConfig.Effort = sched.Effort
				spawnCfg.EffortOverride = true
			}
		}
		if capacityFull {
			if releaseGraphGate != nil {
				releaseGraphGate()
			}
			continue
		}
		session, _, _, spawnErr := o.spawner.Spawn(ctx, spawnCfg)
		if releaseGraphGate != nil {
			releaseGraphGate()
		}
		if err := spawnErr; err != nil {
			var apiErr *apierr.Error
			if errors.As(err, &apiErr) && apiErr.Code == "WORKER_CAPACITY_FULL" {
				// Not a failure: leave the issue unclaimed and unspawned. The next
				// poll (and any capacity release) re-evaluates it from scratch, so
				// nothing is persisted that could go stale or starve.
				capacityFull = true
				if hasSched {
					o.updateScheduledIntakeStatus(ctx, schedStore, sched, domain.TrackerScheduledIntakeScheduled, "waiting for worker capacity: "+apiErr.Message, now)
				}
				o.logger.Info("tracker intake: issue queued for worker capacity",
					"project", project.ID, "issue", issueID, "scope", apiErr.Details["scope"],
					"limit", apiErr.Details["limit"], "used", apiErr.Details["used"], "reason", apiErr.Details["reason"])
				continue
			}
			if errors.As(err, &apiErr) && apiErr.Code == "WORKER_QUOTA_DEFERRED" {
				deferral := quotaDeferralFromError(project.ID, issueID, err, apiErr, now, o.quotaDeferralRecheckInterval)
				if saveErr := o.store.UpsertTrackerIntakeQuotaDeferral(ctx, deferral); saveErr != nil {
					o.logger.Error("tracker intake: persist quota deferral failed", "project", project.ID, "issue", issueID, "err", saveErr)
					spawnFailed = true
					continue
				}
				deferrals[issueID] = deferral
				if hasSched {
					o.updateScheduledIntakeStatus(ctx, schedStore, sched, domain.TrackerScheduledIntakePendingQuota, deferral.Reason, now)
				}
				o.logger.Info("tracker intake: issue deferred for quota",
					"project", project.ID, "issue", issueID, "admission_decision", deferral.Decision, "reason", deferral.Reason,
					"next_check_at", deferral.NextCheckAt, "reset_hint_at", deferral.ResetHintAt,
					"last_quota_observation_at", deferral.LastQuotaObservationAt,
					"route_constraints", deferral.RouteConstraints, "quota_windows", deferral.QuotaWindows)
				continue
			}
			if _, deferred := deferrals[issueID]; deferred {
				o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "admission no longer confirms quota exhaustion")
			}
			if hasSched {
				o.updateScheduledIntakeStatus(ctx, schedStore, sched, domain.TrackerScheduledIntakeScheduled, err.Error(), now)
			}
			logAttrs := []any{"project", project.ID, "issue", issueID}
			if apiErr != nil {
				if apiErr.Code != "" {
					logAttrs = append(logAttrs, "code", apiErr.Code)
				}
				if h, ok := apiErr.Details["harness"].(string); ok && h != "" {
					logAttrs = append(logAttrs, "harness", h)
				}
				if m, ok := apiErr.Details["mode"].(string); ok && m != "" {
					logAttrs = append(logAttrs, "mode", m)
				}
			}
			logAttrs = append(logAttrs, "err", err)
			o.logger.Error("tracker intake: spawn issue session failed", logAttrs...)
			// An automated spawn has no HTTP request, so the request logger never
			// sees it. Bad input (an invalid issue or project) stays out.
			if kind, code := telemetrymeta.ErrorKindAndCode(err); kind == "internal" || sentryobs.IsFaultCode(code) {
				sentryobs.CaptureBackground(ctx, err, "trackerintake", "tracker_spawn", nil)
			}
			if apiErr != nil && (apiErr.Code == "AUTO_SPAWN_PAUSED" || apiErr.Code == "WORKER_QUOTA_NO_READY_ROUTE") {
				return true
			}
			spawnFailed = true
			continue
		}
		seen[scheduleKey] = true
		o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "session dispatched")
		if hasSched {
			o.markScheduledIntakeDispatched(ctx, schedStore, sched, session.ID, now)
			sched.Status = domain.TrackerScheduledIntakeDispatched
			scheduledByIssue[scheduleKey] = sched
		}
		o.logger.Info("tracker intake: issue dispatched",
			"project", project.ID, "issue", issueID, "session", session.ID,
			"harness", session.Harness, "model", session.Metadata.Model, "effort", session.Metadata.Effort)
	}
	for issueID := range deferrals {
		key := ScheduledIssueKey(issueID)
		if !authorized[key] || seen[key] {
			o.clearQuotaDeferral(ctx, project.ID, issueID, deferrals, "issue is no longer authorized and open")
		}
	}
	for issueID, sched := range scheduledByIssue {
		if !sched.Status.IsActive() || sched.SessionID != "" || authorized[issueID] {
			continue
		}
		if seen[issueID] {
			o.cancelScheduledIntake(ctx, schedStore, sched, "session already exists", now)
			continue
		}
		if now.Before(sched.NotBefore) {
			continue
		}
		if tid, ok := parseCanonicalIssueID(sched.IssueID); ok {
			if fetched, err := tracker.Get(ctx, tid); err == nil && (fetched.State == domain.IssueDone || fetched.State == domain.IssueCancelled) {
				o.cancelScheduledIntake(ctx, schedStore, sched, "issue closed", now)
				continue
			}
		}
		if sched.AssignmentAssignee != "" && !sched.AssignmentConfirmed {
			continue // Preserve the recoverable assignment reason for open or unavailable issues.
		}
		o.updateScheduledIntakeStatus(ctx, schedStore, sched, domain.TrackerScheduledIntakeScheduled, "waiting for issue authorization", now)
	}
	return spawnFailed
}

func quotaDeferralFromError(projectID string, issueID domain.IssueID, err error, apiErr *apierr.Error, now time.Time, interval time.Duration) domain.TrackerIntakeQuotaDeferral {
	deferred := domain.TrackerIntakeQuotaDeferral{
		ProjectID: domain.ProjectID(projectID), IssueID: issueID,
		Reason: apiErr.Message, UpdatedAt: now,
	}
	var quotaErr *workerquota.DeferredError
	if errors.As(err, &quotaErr) {
		deferred.Decision = string(quotaErr.Decision)
		if deferred.Decision == "" {
			deferred.Decision = string(workerquota.DecisionQuotaExhausted)
		}
		deferred.Reason = quotaErr.Reason
		deferred.RouteConstraints = append([]workerquota.Target(nil), quotaErr.RouteConstraints...)
		deferred.ResetHintAt = quotaErr.RetryAt
		deferred.LastQuotaObservationAt = quotaErr.ObservedAt
		for _, target := range deferred.RouteConstraints {
			for _, window := range quotaErr.Windows[target] {
				deferred.QuotaWindows = append(deferred.QuotaWindows, domain.TrackerIntakeQuotaWindow{
					Target: target, BucketID: window.BucketID,
					ObservedAt: window.ObservedAt, ValidUntil: window.ValidUntil,
					ResetAt: window.ResetAt, Remaining: window.Remaining,
					RemainingKnown: window.RemainingKnown, ReserveFloor: window.ReserveFloor,
					HasReserveFloor: window.HasReserveFloor,
					Fresh:           window.Fresh, Decision: string(window.Decision), Exhausted: window.Exhausted,
				})
			}
		}
	}
	if deferred.Reason == "" {
		deferred.Reason = "all configured worker routes are quota-exhausted"
	}
	deferred.NextCheckAt = now.Add(interval)
	if deferred.ResetHintAt.After(now) && deferred.ResetHintAt.Before(deferred.NextCheckAt) {
		deferred.NextCheckAt = deferred.ResetHintAt
	}
	return deferred
}

func (o *Observer) clearQuotaDeferral(ctx context.Context, projectID string, issueID domain.IssueID, deferrals map[domain.IssueID]domain.TrackerIntakeQuotaDeferral, reason string) {
	if _, found := deferrals[issueID]; !found {
		return
	}
	if err := o.store.DeleteTrackerIntakeQuotaDeferral(ctx, projectID, issueID); err != nil {
		o.logger.Warn("tracker intake: clear quota deferral failed", "project", projectID, "issue", issueID, "reason", reason, "err", err)
		return
	}
	delete(deferrals, issueID)
}

func (o *Observer) updateScheduledIntakeStatus(ctx context.Context, schedStore ScheduledIntakeStore, sched domain.TrackerScheduledIntake, status domain.TrackerScheduledIntakeStatus, reason string, now time.Time) {
	if schedStore == nil {
		return
	}
	sched.Status = status
	sched.StatusReason = reason
	sched.LastEvaluatedAt = now
	sched.UpdatedAt = now
	if err := schedStore.UpdateTrackerScheduledIntakeState(ctx, sched); err != nil {
		o.logger.Warn("tracker intake: update scheduled intake status failed", "project", sched.ProjectID, "issue", sched.IssueID, "schedule_id", sched.ID, "err", err)
	}
}

func (o *Observer) markScheduledIntakeDispatched(ctx context.Context, schedStore ScheduledIntakeStore, sched domain.TrackerScheduledIntake, sessionID domain.SessionID, now time.Time) {
	if schedStore == nil {
		return
	}
	sched.Status = domain.TrackerScheduledIntakeDispatched
	sched.SessionID = sessionID
	sched.StatusReason = ""
	sched.DispatchedAt = now
	sched.LastEvaluatedAt = now
	sched.UpdatedAt = now
	if err := schedStore.UpdateTrackerScheduledIntakeState(ctx, sched); err != nil {
		o.logger.Warn("tracker intake: mark scheduled intake dispatched failed", "project", sched.ProjectID, "issue", sched.IssueID, "schedule_id", sched.ID, "err", err)
	}
}

func (o *Observer) cancelScheduledIntake(ctx context.Context, schedStore ScheduledIntakeStore, sched domain.TrackerScheduledIntake, reason string, now time.Time) {
	if schedStore == nil {
		return
	}
	sched.Status = domain.TrackerScheduledIntakeCancelled
	sched.StatusReason = reason
	sched.CancelledAt = now
	sched.LastEvaluatedAt = now
	sched.UpdatedAt = now
	if err := schedStore.UpdateTrackerScheduledIntakeState(ctx, sched); err != nil {
		o.logger.Warn("tracker intake: cancel scheduled intake failed", "project", sched.ProjectID, "issue", sched.IssueID, "schedule_id", sched.ID, "err", err)
	}
}

func parseCanonicalIssueID(issueID domain.IssueID) (domain.TrackerID, bool) {
	provider, rest, ok := strings.Cut(strings.TrimSpace(string(issueID)), ":")
	if !ok || provider == "" || rest == "" {
		return domain.TrackerID{}, false
	}
	native, host, _ := strings.Cut(rest, "@")
	if native == "" {
		return domain.TrackerID{}, false
	}
	return domain.TrackerID{
		Provider: domain.TrackerProvider(provider),
		Native:   native,
		Host:     host,
	}, true
}

func sameIntakeSnapshot(snapshot, current domain.ProjectRecord, snapshotIntake, currentIntake domain.TrackerIntakeConfig) bool {
	return snapshot.Config.DefaultBranch == current.Config.DefaultBranch &&
		snapshot.RepoOriginURL == current.RepoOriginURL &&
		reflect.DeepEqual(snapshotIntake, currentIntake)
}

func issueNumberForRepo(native, repo string) (int, bool) {
	issueRepo, numberText, ok := strings.Cut(strings.TrimSpace(native), "#")
	if !ok || !strings.EqualFold(issueRepo, repo) {
		return 0, false
	}
	number, err := strconv.Atoi(numberText)
	return number, err == nil && number > 0
}

func issueMatchesConfig(issue domain.Issue, cfg domain.TrackerIntakeConfig) bool {
	assignee := strings.TrimSpace(cfg.Assignee)
	switch {
	case assignee == "":
		return true
	case assignee == "*":
		return len(issue.Assignees) > 0
	case strings.EqualFold(assignee, "none"):
		return len(issue.Assignees) == 0
	default:
		return containsFold(issue.Assignees, assignee)
	}
}

func containsFold(values []string, needle string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), needle) {
			return true
		}
	}
	return false
}

func seenIssueIDs(sessions []domain.SessionRecord) map[domain.IssueID]bool {
	seen := make(map[domain.IssueID]bool, len(sessions))
	for _, sess := range sessions {
		if sess.IssueID != "" && !sess.IsTerminated {
			seen[ScheduledIssueKey(sess.IssueID)] = true
		}
	}
	return seen
}

// ScheduledIntakeClientRequestPrefix returns the durable ClientRequestID prefix
// used to link a worker spawn attempt to a one-shot scheduled intake entry.
func ScheduledIntakeClientRequestPrefix(scheduleID string) string {
	return "scheduled-intake:" + strings.TrimSpace(scheduleID) + ":"
}

// ScheduledSessionOutcome classifies a persisted session relative to an active
// scheduled intake entry.
type ScheduledSessionOutcome int

const (
	// ScheduledSessionNone means the session is unrelated to this launch.
	ScheduledSessionNone ScheduledSessionOutcome = iota
	// ScheduledSessionConfirmedDispatch means durable launch completion evidence
	// (ClientRequestCommitted) proves the scheduled launch succeeded.
	ScheduledSessionConfirmedDispatch
	// ScheduledSessionAmbiguousLaunch means an uncommitted session exists
	// for this schedule; admission must fail closed until the operator recovers.
	ScheduledSessionAmbiguousLaunch
)

// ClassifyScheduledSession distinguishes confirmed and ambiguous launches
// from unrelated sessions.
func ClassifyScheduledSession(session domain.SessionRecord, entry domain.TrackerScheduledIntake) ScheduledSessionOutcome {
	if session.ProjectID != entry.ProjectID || ScheduledIssueKey(session.IssueID) != ScheduledIssueKey(entry.IssueID) {
		return ScheduledSessionNone
	}
	if strings.HasPrefix(session.ClientRequestID, ScheduledIntakeClientRequestPrefix(entry.ID)) {
		if session.ClientRequestCommitted {
			return ScheduledSessionConfirmedDispatch
		}
		// Termination alone is not durable proof that execution never started.
		// Any matching uncommitted scheduled attempt remains ambiguous and fails closed.
		return ScheduledSessionAmbiguousLaunch
	}
	return ScheduledSessionNone
}

// ScheduledLaunchRecoveryMessage describes how to close a held schedule.
func ScheduledLaunchRecoveryMessage(entry domain.TrackerScheduledIntake) string {
	return fmt.Sprintf("ambiguous launch: inspect session %s, then run ao intake cancel %s --project %s --reconcile-session %s to close the schedule without retrying",
		entry.SessionID, entry.ID, entry.ProjectID, entry.SessionID)
}

// ScheduledIssueKey normalizes GitHub's case-insensitive repository identity
// without changing the canonical IDs used by existing session records.
func ScheduledIssueKey(id domain.IssueID) domain.IssueID {
	tid, ok := parseCanonicalIssueID(id)
	if !ok {
		return id
	}
	if tid.Provider == domain.TrackerProviderGitHub {
		tid.Native = strings.ToLower(tid.Native)
	}
	tid.Host = strings.ToLower(tid.Host)
	return CanonicalIssueID(tid)
}

// NormalizeScheduledIssueID resolves references against exactly the tracker
// scope used by ordinary intake, rejecting foreign repositories and hosts.
func NormalizeScheduledIssueID(project domain.ProjectRecord, cfg domain.TrackerIntakeConfig, raw string) (domain.IssueID, error) {
	repo, ok := trackerRepo(project, cfg)
	if !ok || (repo.Provider != domain.TrackerProviderGitHub && repo.Provider != domain.TrackerProviderGitLab) {
		return "", errors.New("project has no supported tracker repository")
	}
	raw = strings.TrimSpace(raw)
	if provider, rest, found := strings.Cut(raw, ":"); found {
		if !strings.EqualFold(provider, string(repo.Provider)) {
			return "", errors.New("issue provider does not match project tracker")
		}
		raw = rest
	}
	if native, host, found := strings.Cut(raw, "@"); found {
		if !strings.EqualFold(host, repo.Host) || host == "" {
			return "", errors.New("issue host does not match project tracker")
		}
		raw = native
	}
	numberText := strings.TrimPrefix(raw, "#")
	if !strings.HasPrefix(raw, "#") {
		if issueRepo, number, found := strings.Cut(raw, "#"); found {
			sameRepo := issueRepo == repo.Native
			if repo.Provider == domain.TrackerProviderGitHub {
				sameRepo = strings.EqualFold(issueRepo, repo.Native)
			}
			if !sameRepo {
				return "", errors.New("issue repository does not match project tracker")
			}
			numberText = number
		}
	}
	number, err := strconv.Atoi(numberText)
	if err != nil || number <= 0 || strings.HasPrefix(numberText, "+") {
		return "", errors.New("issue must identify a positive issue number in the project tracker")
	}
	return ScheduledIssueKey(CanonicalIssueID(domain.TrackerID{
		Provider: repo.Provider, Native: fmt.Sprintf("%s#%d", repo.Native, number), Host: repo.Host,
	})), nil
}

// CanonicalIssueID stores tracker issue ids in sessions.issue_id with the
// provider included, so future providers cannot collide on native ids. For
// GitLab self-managed instances the host is appended after '@' so issues
// from different hosts with the same project path and iid are distinct
// (e.g. gitlab.com/group/repo#7 vs gitlab.internal/group/repo#7). GitHub
// and gitlab.com (zero-value host) produce the same format as before.
func CanonicalIssueID(id domain.TrackerID) domain.IssueID {
	provider := id.Provider
	if provider == "" {
		provider = domain.TrackerProviderGitHub
	}
	native := strings.TrimSpace(id.Native)
	if native == "" {
		return ""
	}
	host := strings.TrimSpace(id.Host)
	if host != "" {
		return domain.IssueID(string(provider) + ":" + native + "@" + host)
	}
	return domain.IssueID(string(provider) + ":" + native)
}

// BuildIssuePrompt turns normalized issue facts into the worker's initial task.
func BuildIssuePrompt(issue domain.Issue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Work on tracker issue %s.\n\n", CanonicalIssueID(issue.ID))
	if issue.Title != "" {
		fmt.Fprintf(&b, "Title: %s\n", issue.Title)
	}
	if issue.URL != "" {
		fmt.Fprintf(&b, "URL: %s\n", issue.URL)
	}
	if len(issue.Labels) > 0 {
		fmt.Fprintf(&b, "Labels: %s\n", strings.Join(issue.Labels, ", "))
	}
	if len(issue.Assignees) > 0 {
		fmt.Fprintf(&b, "Assignees: %s\n", strings.Join(issue.Assignees, ", "))
	}
	body := strings.TrimSpace(issue.Body)
	if body != "" {
		fmt.Fprintf(&b, "\nBody:\n%s\n", body)
	}
	b.WriteString(intakePromptFooter)
	return capIntakePrompt(b.String())
}

func capIntakePrompt(prompt string) string {
	if len(prompt) <= maxIntakePromptLen {
		return prompt
	}
	prefix := strings.TrimSuffix(prompt, intakePromptFooter)
	prefixBudget := maxIntakePromptLen - len(intakePromptTruncationNotice) - len(intakePromptFooter)
	if prefixBudget <= 0 {
		return truncateUTF8(prompt, maxIntakePromptLen)
	}
	return truncateUTF8(prefix, prefixBudget) + intakePromptTruncationNotice + intakePromptFooter
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut]
}

func trackerRepo(project domain.ProjectRecord, cfg domain.TrackerIntakeConfig) (domain.TrackerRepo, bool) {
	provider := cfg.Provider
	if provider == "" {
		provider = domain.InferTrackerProvider(project.RepoOriginURL)
	}
	native := strings.TrimSpace(cfg.Repo)
	if native == "" {
		native, _ = parseRepoNative(project.RepoOriginURL, provider)
	}
	if native == "" {
		return domain.TrackerRepo{}, false
	}
	host := repoHostFromOrigin(project.RepoOriginURL, provider)
	return domain.TrackerRepo{Provider: provider, Native: native, Host: host}, true
}

// parseRepoNative extracts the provider-native repo identifier ("owner/repo"
// or "group/subgroup/repo") from a remote URL. For GitHub it accepts
// github.com, *.github.com, and *.ghe.io hosts. For GitLab it accepts any
// host (self-managed hosts are validated by the SCM provider at fetch time).
func parseRepoNative(remote string, provider domain.TrackerProvider) (string, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", false
	}
	if strings.HasPrefix(remote, "git@") {
		if _, rest, ok := strings.Cut(remote, ":"); ok {
			return cleanRepoPath(rest, provider), true
		}
		return "", false
	}
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		if provider == domain.TrackerProviderGitHub {
			host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
			if host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.io") {
				return cleanRepoPath(u.Path, provider), true
			}
			return "", false
		}
		// GitLab: accept any host.
		return cleanRepoPath(u.Path, provider), true
	}
	return cleanRepoPath(remote, provider), true
}

// repoHostFromOrigin extracts the host from the SCM origin URL for the given
// provider. For GitHub the host is always "" (GitHub tracker IDs don't use
// Host). For GitLab, "gitlab.com" and "www.gitlab.com" normalize to ""
// (zero value = gitlab.com); self-managed hosts pass through unchanged.
func repoHostFromOrigin(remote string, provider domain.TrackerProvider) string {
	if provider != domain.TrackerProviderGitLab {
		return ""
	}
	host := hostFromRemote(remote)
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "gitlab.com" || host == "www.gitlab.com" {
		return ""
	}
	return host
}

// hostFromRemote extracts the hostname (with port) from a git remote URL,
// supporting both HTTPS and SSH scp-like forms.
func hostFromRemote(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	if strings.HasPrefix(remote, "git@") {
		rest := strings.TrimPrefix(remote, "git@")
		if colonIdx := strings.Index(rest, ":"); colonIdx > 0 {
			return rest[:colonIdx]
		}
		return ""
	}
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		return u.Host // includes port if present
	}
	return ""
}

func cleanRepoPath(path string, provider domain.TrackerProvider) string {
	path = strings.Trim(strings.TrimSpace(path), "/")
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return ""
	}
	// GitLab supports nested groups (group/subgroup/repo). The full namespace
	// path is required for GraphQL's fullPath parameter and REST project lookups.
	if provider == domain.TrackerProviderGitLab {
		for _, p := range parts {
			if strings.TrimSpace(p) == "" {
				return ""
			}
		}
		return strings.Join(parts, "/")
	}
	// GitHub: take the last two segments (owner/repo). Sub-path segments
	// beyond owner/repo (e.g. blob/main) are ignored.
	owner := strings.TrimSpace(parts[len(parts)-2])
	repo := strings.TrimSpace(parts[len(parts)-1])
	if owner == "" || repo == "" {
		return ""
	}
	return owner + "/" + repo
}

// sortIssuesOldestFirst returns a copy ordered by issue number ascending (issue
// numbers grow with creation), then by id for a total, deterministic order.
func sortIssuesOldestFirst(issues []domain.Issue) []domain.Issue {
	out := append([]domain.Issue(nil), issues...)
	number := func(i domain.Issue) int {
		_, n, ok := strings.Cut(i.ID.Native, "#")
		if !ok {
			return math.MaxInt
		}
		v, err := strconv.Atoi(n)
		if err != nil {
			return math.MaxInt
		}
		return v
	}
	sort.SliceStable(out, func(a, b int) bool {
		na, nb := number(out[a]), number(out[b])
		if na != nb {
			return na < nb
		}
		return out[a].ID.Native < out[b].ID.Native
	})
	return out
}
