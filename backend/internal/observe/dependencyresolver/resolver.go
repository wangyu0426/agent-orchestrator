// Package dependencyresolver reconciles explicitly configured GitHub issue
// roots and releases ready descendants through additive issue assignment.
package dependencyresolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const configuredRootDiscoveryReason = "configured root issues are discovery scopes and are not released"

// State is the dependency resolver's conservative outcome for an issue.
type State string

const (
	// StateReady means all prerequisites are complete and existing intake gates pass.
	StateReady State = "READY"
	// StateBlocked means at least one known prerequisite remains incomplete.
	StateBlocked State = "BLOCKED"
	// StateRunning means AO has already claimed the issue or a linked PR is active.
	StateRunning State = "RUNNING"
	// StateDone means the configured completion policy is satisfied.
	StateDone State = "DONE"
	// StateError means the dependency evidence is incomplete or inconsistent.
	StateError State = "ERROR"
)

// Result records an issue's resolver state, blockers, reason, and verified prerequisite commits.
type Result struct {
	State                State
	Blockers             []string
	Reason               string
	RequiredMergeCommits []string
}

// Store provides the durable project and session observations used by the resolver.
type Store interface {
	ListProjects(ctx context.Context) ([]domain.ProjectRecord, error)
	ListAllSessions(ctx context.Context) ([]domain.SessionRecord, error)
}

// SnapshotStore persists complete resolver observations and failed scan
// attempts for read-only project graph consumers.
type SnapshotStore interface {
	SaveTrackerDependencyGraphSnapshot(ctx context.Context, projectID string, snapshot domain.TrackerDependencyGraphSnapshot) error
	RecordTrackerDependencyGraphFailure(ctx context.Context, projectID string, attemptedAt time.Time, safeError string) error
}

// TrackerResolver selects a configured provider adapter for each project.
type TrackerResolver interface {
	Resolve(provider domain.TrackerProvider) (ports.Tracker, error)
}

// Config controls the resolver's cadence, bounds, logging, and project
// defaults. Zero values use the defaults in scheduler.go.
type Config struct {
	Tick time.Duration
	// ScanTimeout bounds one project's observation phase.
	ScanTimeout time.Duration
	// FailureBackoff suppresses a root's releases after a root-scoped failure.
	FailureBackoff time.Duration
	// CandidateTimeout bounds one candidate's revalidation and assignment.
	CandidateTimeout time.Duration
	// MaxReleasesPerCycle bounds release attempts per project per cycle.
	MaxReleasesPerCycle int
	// CandidateBackoffInitial and CandidateBackoffMax bound candidate retries.
	CandidateBackoffInitial time.Duration
	CandidateBackoffMax     time.Duration
	// RollingRechecks is how many cached DONE observations are re-observed
	// per project per cycle.
	RollingRechecks int
	// RootRetireAfter is how long a root must stay verified fully DONE before
	// its per-cycle root reads stop (negative disables retirement).
	RootRetireAfter time.Duration
	// RootAuditInterval bounds how long a retired root may go unverified.
	RootAuditInterval time.Duration
	Clock             func() time.Time
	Logger            *slog.Logger
	ProjectDefaults   domain.ProjectDefaults
}

// Observer periodically reconciles configured GitHub dependency roots.
type Observer struct {
	pollMu                  sync.Mutex
	resolver                TrackerResolver
	store                   Store
	tick                    time.Duration
	scanTimeout             time.Duration
	failureBackoff          time.Duration
	candidateTimeout        time.Duration
	maxReleases             int
	candidateBackoffInitial time.Duration
	candidateBackoffMax     time.Duration
	rollingRechecks         int
	rootRetireAfter         time.Duration
	rootAuditInterval       time.Duration
	clock                   func() time.Time
	logger                  *slog.Logger
	projectDefaults         domain.ProjectDefaults
	// backoffUntil suppresses releases for a root after a root-scoped failure.
	backoffUntil map[string]time.Time
	// candidates holds per-READY-issue fairness and backoff state.
	candidates map[string]*candidateState
	// caches holds per-project verified DONE observations (observation only).
	caches map[string]*projectObservationCache
	// providerBackoffUntil pauses all dependency reconciliation after GitHub
	// rate-limits a request. Written under statusMu by the poll goroutine.
	providerBackoffUntil time.Time
	// statusMu guards the published scheduler status (status, startedAt,
	// providerBackoffUntil writes) read by status readers on other goroutines.
	statusMu  sync.Mutex
	status    map[string]*projectStatus
	startedAt time.Time
	// withTimeout derives bounded phase contexts. Tests substitute a
	// virtual-clock implementation so budgets are deterministic.
	withTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// trigger wakes the poll loop immediately after an approved root change.
	trigger chan struct{}
}

// New creates a dependency observer with safe default scan bounds.
func New(resolver TrackerResolver, store Store, cfg Config) *Observer {
	o := &Observer{
		resolver: resolver, store: store, tick: cfg.Tick, scanTimeout: cfg.ScanTimeout,
		failureBackoff: cfg.FailureBackoff, candidateTimeout: cfg.CandidateTimeout,
		maxReleases: cfg.MaxReleasesPerCycle, candidateBackoffInitial: cfg.CandidateBackoffInitial,
		candidateBackoffMax: cfg.CandidateBackoffMax, rollingRechecks: cfg.RollingRechecks,
		rootRetireAfter: cfg.RootRetireAfter, rootAuditInterval: cfg.RootAuditInterval,
		caches: make(map[string]*projectObservationCache), clock: cfg.Clock, logger: cfg.Logger,
		projectDefaults: cfg.ProjectDefaults, backoffUntil: make(map[string]time.Time),
		candidates: make(map[string]*candidateState), withTimeout: context.WithTimeout,
		status: make(map[string]*projectStatus), trigger: make(chan struct{}, 1),
	}
	if o.tick <= 0 {
		o.tick = DefaultTickInterval
	}
	if o.scanTimeout <= 0 {
		o.scanTimeout = DefaultScanTimeout
	}
	if o.failureBackoff <= 0 {
		o.failureBackoff = DefaultFailureBackoff
	}
	if o.candidateTimeout <= 0 {
		o.candidateTimeout = DefaultCandidateTimeout
	}
	if o.maxReleases <= 0 {
		o.maxReleases = DefaultMaxReleasesPerCycle
	}
	if o.rollingRechecks <= 0 {
		o.rollingRechecks = DefaultRollingRechecks
	}
	if o.rootRetireAfter == 0 {
		o.rootRetireAfter = DefaultRootRetireAfter
	}
	if o.rootAuditInterval <= 0 {
		o.rootAuditInterval = DefaultRootAuditInterval
	}
	if o.candidateBackoffInitial <= 0 {
		o.candidateBackoffInitial = DefaultCandidateBackoffInitial
	}
	if o.candidateBackoffMax < o.candidateBackoffInitial {
		o.candidateBackoffMax = max(DefaultCandidateBackoffMax, o.candidateBackoffInitial)
	}
	if o.clock == nil {
		o.clock = time.Now
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	return o
}

// Start begins the immediate scan and periodic resolver loop.
func (o *Observer) Start(ctx context.Context) <-chan struct{} {
	o.markStarted(o.clock().UTC())
	return observe.StartTriggeredPollLoop(ctx, o.tick, o.trigger, o.Poll, o.logger, "tracker dependency resolver")
}

// Trigger requests an immediate non-blocking reconciliation scan. It returns
// true when the observer accepted or already had a pending scan trigger.
func (o *Observer) Trigger() bool {
	if o == nil || o.trigger == nil {
		return false
	}
	select {
	case o.trigger <- struct{}{}:
	default:
	}
	return true
}

// Poll performs one reconciliation cycle: for each project, a bounded
// observation phase and then a bounded release phase. A failed observation
// prevents writes for that project's cycle; other projects still run. Poll is
// single-flight, so cycles never overlap.
func (o *Observer) Poll(ctx context.Context) error {
	if !o.pollMu.TryLock() {
		return nil
	}
	defer o.pollMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.resolver == nil || o.store == nil {
		return nil
	}
	o.markStarted(o.clock().UTC())
	projects, err := o.store.ListProjects(ctx)
	if err != nil {
		return err
	}
	sessions, err := o.store.ListAllSessions(ctx)
	if err != nil {
		return err
	}
	active := activeIssues(sessions)
	for _, project := range projects {
		if err := ctx.Err(); err != nil {
			return err
		}
		cfg, _ := project.Config.EffectiveTrackerIntake(o.projectDefaults)
		cfg = cfg.WithDefaults()
		if len(cfg.DependencyRoots) == 0 {
			if err := o.publishEmptySnapshot(ctx, project, cfg); err != nil {
				o.logger.Error("tracker dependency resolver: could not publish empty graph snapshot", "project", project.ID, "err", err)
				o.recordScanFailure(ctx, project.ID, o.clock().UTC(), err)
			}
			continue
		}
		if !cfg.Enabled || cfg.Disabled {
			continue
		}
		now := o.clock().UTC()
		if now.Before(o.providerBackoffUntil) {
			o.logger.Debug("tracker dependency resolver: GitHub rate-limit backoff", "project", project.ID, "until", o.providerBackoffUntil)
			continue
		}
		projectCtx, cycle := o.beginProjectCycle(ctx, project.ID, now)
		err := o.pollProject(projectCtx, project, cfg, active, sessions, now, cycle)
		if err != nil {
			o.noteRateLimit(err, o.clock().UTC())
			if ctx.Err() == nil {
				o.recordScanFailure(ctx, project.ID, o.clock().UTC(), err)
			}
			o.logger.Error("tracker dependency resolver: project scan failed", "project", project.ID, "err", err)
		}
		o.finishProjectCycle(ctx, project.ID, cycle, err)
	}
	return nil
}

// publishEmptySnapshot keeps the graph of a project whose last root was removed
// current. Without it the last scan of the removed roots, including its error,
// would stand forever. A project that never had an observation gets none.
func (o *Observer) publishEmptySnapshot(ctx context.Context, project domain.ProjectRecord, cfg domain.TrackerIntakeConfig) error {
	store, ok := o.store.(interface {
		SnapshotStore
		GetTrackerDependencyGraphObservation(context.Context, string) (domain.TrackerDependencyGraphObservation, bool, error)
	})
	if !ok {
		return nil
	}
	observation, found, err := store.GetTrackerDependencyGraphObservation(ctx, project.ID)
	if err != nil || !found {
		return err
	}
	repo, err := trackerRepo(project, cfg)
	if err != nil {
		return err
	}
	configured := strings.TrimSpace(project.Config.WithDefaults().DefaultBranch)
	expectedBase := configured
	if configured == "" || strings.EqualFold(configured, domain.DefaultBranchAuto) {
		configured, expectedBase = domain.DefaultBranchAuto, ""
		// Reuse the branch the last scan resolved, so an idle project costs no
		// provider request per cycle.
		if last := observation.Snapshot; last != nil && sameRepo(last.ResolverInputs.Repository, repo.Native) {
			expectedBase = last.ResolverInputs.ExpectedBase
		}
	}
	if expectedBase == "" {
		tracker, err := o.resolver.Resolve(domain.TrackerProviderGitHub)
		if err != nil {
			return err
		}
		dependencies, ok := tracker.(ports.GitHubDependencyTracker)
		if !ok {
			return errors.New("GitHub tracker does not support dependency resolution")
		}
		scanCtx, cancel := o.withTimeout(ctx, o.scanTimeout)
		defer cancel()
		if expectedBase, err = dependencies.DefaultBranch(scanCtx, repo); err != nil {
			return err
		}
	}
	now := o.clock().UTC()
	return store.SaveTrackerDependencyGraphSnapshot(ctx, project.ID, makeGraphSnapshot(
		project.ID, now.Format(time.RFC3339Nano), now, nil, nil, nil, nil, nil, nil,
		domain.TrackerDependencyGraphResolverInputs{
			Repository:           repo.Native,
			DefaultBranch:        configured,
			ExpectedBase:         expectedBase,
			NoPRCompletionPolicy: cfg.NoPRCompletionPolicy,
		}))
}

func (o *Observer) pollProject(ctx context.Context, project domain.ProjectRecord, cfg domain.TrackerIntakeConfig, active map[string]bool, sessions []domain.SessionRecord, now time.Time, cycle *cycleRecord) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	repo, err := trackerRepo(project, cfg)
	if err != nil {
		return err
	}
	tracker, err := o.resolver.Resolve(domain.TrackerProviderGitHub)
	if err != nil {
		return err
	}
	dependencyTracker, ok := tracker.(ports.GitHubDependencyTracker)
	if !ok {
		return errors.New("GitHub tracker does not support dependency resolution")
	}
	// The observation budget covers only observation. The release phase below
	// runs on fresh per-candidate contexts derived from ctx.
	scanCtx, cancel := o.withTimeout(ctx, o.scanTimeout)
	defer cancel()

	expectedBase := strings.TrimSpace(project.Config.DefaultBranch)
	if expectedBase == "" || strings.EqualFold(expectedBase, domain.DefaultBranchAuto) {
		expectedBase, err = dependencyTracker.DefaultBranch(scanCtx, repo)
		if err != nil {
			return err
		}
	}
	if expectedBase == "" || strings.ContainsAny(expectedBase, " \t\n\r") {
		return fmt.Errorf("project %s has no valid expected target branch", project.ID)
	}

	snapshotID := now.Format(time.RFC3339Nano)
	configuredRootIssues := make(map[int]bool, len(cfg.DependencyRoots))
	for _, root := range cfg.DependencyRoots {
		configuredRootIssues[root.Issue] = true
	}
	// Completed history is served from the observation cache; everything
	// else is read live. Reads are also deduplicated across roots within this
	// cycle, so a prerequisite shared by several roots is read once.
	cache := o.observationCache(project.ID, observationCacheKey{
		repository: strings.ToLower(repo.Native), expectedBase: expectedBase, policy: cfg.NoPRCompletionPolicy,
	})
	// Publish the cache's statistics on every return path, including failed
	// cycles, so the status never reports a feed state outside its enum.
	defer func() { cycle.cache = cache.stats }()
	if err := cache.beginCycle(scanCtx, dependencyTracker, repo, o.rollingRechecks, now); err != nil {
		return fmt.Errorf("observation change feed: %w", err)
	}
	// Tracker observations carry completion evidence only; prerequisites are
	// attached per root from the manifests (manifestSet.attach).
	cycleReads := make(map[int]ports.GitHubDependencyObservation)
	observeEvidence := func(ctx context.Context, issue int) (ports.GitHubDependencyObservation, error) {
		if observation, ok := cycleReads[issue]; ok {
			return observation, nil
		}
		if observation, ok := cache.observation(issue); ok {
			cycleReads[issue] = observation
			return observation, nil
		}
		observation, err := dependencyTracker.ObserveDependencyIssue(ctx, repo, issue, expectedBase)
		if err != nil {
			return observation, err
		}
		cycleReads[issue] = observation
		cache.put(issue, observation, o.clock().UTC())
		return observation, nil
	}
	type configuredRootObservation struct {
		config domain.TrackerDependencyRoot
		issue  ports.GitHubDependencyIssue
		fenced bool
		// retained is a retired root's frozen snapshot (no root reads).
		retained *rootSnapshot
	}
	manifests := newManifestSet()
	// suppressed roots are still observed, so root membership and overlap
	// checks stay complete, but release nothing this cycle.
	suppressed := make(map[int]bool)
	rootObservations := make([]configuredRootObservation, 0, len(cfg.DependencyRoots))
	for root := range cache.lifecycle {
		if !configuredRootIssues[root] {
			delete(cache.lifecycle, root)
		}
	}
	// collectRoots reads every active root once, parses its manifest, and
	// takes a retired root's frozen manifest instead of reading it. It is
	// re-run after an ownership overlap reactivates retained roots, so each
	// reactivated root is read, parsed and rebuilt live.
	collectRoots := func() error {
		rootObservations = rootObservations[:0]
		manifests = newManifestSet()
		for root := range suppressed {
			delete(suppressed, root)
		}
		for _, root := range cfg.DependencyRoots {
			if frozen, ok := o.retainRoot(scanCtx, cache, observeEvidence, root.Issue, snapshotID, active, repo, now); ok && frozen.rm.hash != root.ApprovedManifestHash {
				// The owner changed or withdrew the approved revision since this
				// root was frozen: never keep scheduling a retired manifest the
				// owner no longer approves. Read it live and authorize it.
				cache.reactivate(root.Issue, "approval_changed", now)
			} else if ok {
				fenced := false
				if fence, ok := o.store.(interface {
					IsTrackerDependencyGraphRootFenced(context.Context, string, int, string) (bool, error)
				}); ok {
					var err error
					if fenced, err = fence.IsTrackerDependencyGraphRootFenced(ctx, project.ID, root.Issue, frozen.rootIssue.Body); err != nil {
						return fmt.Errorf("root #%d publication fence unavailable: %w", root.Issue, err)
					}
				}
				if !fenced {
					manifests.valid[root.Issue] = frozen.rm
					rootObservations = append(rootObservations, configuredRootObservation{config: root, issue: frozen.rootIssue, retained: &frozen})
					continue
				}
				cache.reactivate(root.Issue, "publication_fence", now)
			}
			rootIssue, err := dependencyTracker.GetDependencyIssue(scanCtx, repo, root.Issue)
			if err != nil {
				return fmt.Errorf("root #%d observation failed: read root issue: %w", root.Issue, err)
			}
			rootFenced := false
			if fence, ok := o.store.(interface {
				IsTrackerDependencyGraphRootFenced(context.Context, string, int, string) (bool, error)
			}); ok {
				rootFenced, err = fence.IsTrackerDependencyGraphRootFenced(ctx, project.ID, root.Issue, rootIssue.Body)
				if err != nil {
					return fmt.Errorf("root #%d publication fence unavailable: %w", root.Issue, err)
				}
			}
			if !rootFenced {
				key := rootKey(project.ID, root.Issue)
				if until, ok := o.backoffUntil[key]; ok && now.Before(until) {
					o.logger.Debug("tracker dependency resolver: root releases in failure backoff", "project", project.ID, "root", root.Issue, "until", until)
					suppressed[root.Issue] = true
				} else if err := dependencyTracker.ValidateAssignee(scanCtx, repo, root.ReleaseAssignee); err != nil {
					if _, limited := rateLimitResume(err, now); limited || scanCtx.Err() != nil {
						return fmt.Errorf("root #%d release assignee validation failed: %w", root.Issue, err)
					}
					// Root-scoped: this root releases nothing, other roots continue.
					o.backoffUntil[key] = now.Add(o.failureBackoff)
					suppressed[root.Issue] = true
					o.logger.Error("tracker dependency resolver: release assignee validation failed", "project", project.ID, "root", root.Issue, "assignee", root.ReleaseAssignee, "scope", "root", "err", err)
				}
			}
			if rootIssue.IsPullRequest {
				manifests.invalid[root.Issue] = "configured root is a pull request"
			} else {
				manifests.add(root.Issue, rootIssue.Body, root.ApprovedManifestHash)
			}
			rootObservations = append(rootObservations, configuredRootObservation{config: root, issue: rootIssue, fenced: rootFenced})
		}
		cycle.manifests = manifests.summaries(cfg.DependencyRoots)
		for _, root := range manifests.invalidRootNumbers() {
			suppressed[root] = true
			o.logger.Error("tracker dependency resolver: root manifest invalid; root releases nothing", "project", project.ID, "root", root, "reason", manifests.invalid[root])
		}
		return nil
	}
	if err := collectRoots(); err != nil {
		return err
	}

	var snapshots, fencedSnapshots []rootSnapshot
	var implicated []int
	buildSnapshots := func() error {
		snapshots = make([]rootSnapshot, 0, len(cfg.DependencyRoots))
		fencedSnapshots = make([]rootSnapshot, 0, len(cfg.DependencyRoots))
		projectIssueCount := 0
		projectEdgeCount := 0
		for _, root := range rootObservations {
			var snapshot rootSnapshot
			if root.retained != nil {
				snapshot = *root.retained
			} else {
				rm, ok := manifests.valid[root.config.Issue]
				if !ok {
					// Root-scoped failure: this root publishes and releases nothing and
					// claims no issue; independent healthy roots continue.
					continue
				}
				var err error
				snapshot, err = buildRootSnapshotFrom(scanCtx, manifests.attach(root.config.Issue, repo.Native, observeEvidence), repo, root.config.Issue, root.issue, rm, snapshotID)
				if err != nil {
					return fmt.Errorf("root #%d observation failed: %w", root.config.Issue, err)
				}
			}
			if root.fenced {
				// A fenced root is never classified, published, or used to release
				// its own children; its manifest still rules out overlapping roots.
				o.logger.Info("tracker dependency resolver: root fenced during graph publication", "project", project.ID, "root", root.config.Issue)
				fencedSnapshots = append(fencedSnapshots, snapshot)
			} else {
				snapshots = append(snapshots, snapshot)
			}
			projectIssueCount += len(snapshot.graph) + 1
			if projectIssueCount > domain.MaxTrackerDependencyIssuesPerProject {
				return fmt.Errorf("configured roots exceed maximum of %d observed issues per project", domain.MaxTrackerDependencyIssuesPerProject)
			}
			projectEdgeCount += len(snapshot.children)
			for _, observation := range snapshot.graph {
				projectEdgeCount += len(observation.BlockedBy)
			}
			if projectEdgeCount > domain.MaxTrackerDependencyEdgesPerProject {
				return fmt.Errorf("configured roots exceed maximum of %d dependency edges per project", domain.MaxTrackerDependencyEdgesPerProject)
			}
		}
		implicated = nil
		all := append(append([]rootSnapshot{}, snapshots...), fencedSnapshots...)
		if overlap := overlappingIssues(all); len(overlap) > 0 {
			// A retained (frozen) root may be stale ownership evidence: if a
			// member moved to another root's manifest, only a live read of the
			// retired root can reconcile it.
			for _, root := range rootObservations {
				if root.retained == nil {
					continue
				}
				for issue := range root.retained.children {
					if overlap[issue] {
						implicated = append(implicated, root.config.Issue)
						break
					}
				}
			}
		}
		if len(implicated) > 0 {
			return errRetainedRootOverlap
		}
		return nil
	}
	if err := buildSnapshots(); err != nil {
		if !errors.Is(err, errRetainedRootOverlap) {
			return err
		}
		for _, root := range implicated {
			cache.reactivate(root, "ownership_overlap", now)
			o.logger.Info("tracker dependency resolver: root reactivated", "root", root, "reason", "ownership_overlap")
		}
		if err := collectRoots(); err != nil {
			return err
		}
		implicated = nil
		if err := buildSnapshots(); err != nil && !errors.Is(err, errRetainedRootOverlap) {
			return err
		}
	}
	observedIssues := make(map[int]bool)
	for _, snapshot := range append(append([]rootSnapshot{}, snapshots...), fencedSnapshots...) {
		for issue := range snapshot.graph {
			observedIssues[issue] = true
		}
	}
	cache.prune(observedIssues)

	fencedIssues := make(map[int]bool)
	for _, snapshot := range fencedSnapshots {
		for _, issue := range rootSnapshotIssueNumbers(snapshot) {
			fencedIssues[issue] = true
		}
	}
	unsafeRoots := make(map[int]bool)
	if fence, ok := o.store.(interface {
		IsTrackerDependencyGraphIssueFenced(context.Context, string, int, string) (bool, error)
	}); ok {
		for _, snapshot := range snapshots {
			for _, issue := range rootSnapshotIssueNumbers(snapshot) {
				fenced, err := fence.IsTrackerDependencyGraphIssueFenced(scanCtx, project.ID, issue, rootSnapshotIssueBody(snapshot, issue))
				if err != nil {
					return fmt.Errorf("issue #%d publication fence unavailable: %w", issue, err)
				}
				if fenced {
					unsafeRoots[snapshot.root] = true
					break
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, snapshot := range snapshots {
			if unsafeRoots[snapshot.root] {
				continue
			}
			for _, issue := range rootSnapshotIssueNumbers(snapshot) {
				if fencedIssues[issue] {
					unsafeRoots[snapshot.root] = true
					changed = true
					break
				}
			}
		}
		for _, snapshot := range snapshots {
			if unsafeRoots[snapshot.root] {
				for _, issue := range rootSnapshotIssueNumbers(snapshot) {
					if !fencedIssues[issue] {
						fencedIssues[issue] = true
						changed = true
					}
				}
			}
		}
	}
	if len(unsafeRoots) > 0 {
		filtered := make([]rootSnapshot, 0, len(snapshots)-len(unsafeRoots))
		for _, snapshot := range snapshots {
			if !unsafeRoots[snapshot.root] {
				filtered = append(filtered, snapshot)
			}
		}
		snapshots = filtered
	}
	hasFencedRoot := len(fencedSnapshots) > 0 || len(unsafeRoots) > 0

	rootIDs := make(map[int]bool, len(cfg.DependencyRoots))
	for _, root := range cfg.DependencyRoots {
		rootIDs[root.Issue] = true
	}
	owners := make(map[int][]rootSnapshot, domain.MaxTrackerDependencyIssuesPerRoot)
	for _, snapshot := range snapshots {
		for issue := range snapshot.children {
			owners[issue] = append(owners[issue], snapshot)
		}
	}

	retainedRoots := make(map[int]bool)
	for _, root := range rootObservations {
		if root.retained != nil {
			retainedRoots[root.config.Issue] = true
		}
	}
	frontier := &domain.TrackerDependencySchedulerFrontier{Roots: make([]domain.TrackerDependencyRootFrontier, 0, len(snapshots))}
	for _, snapshot := range snapshots {
		counts := map[State]int{}
		for _, issue := range sortedIssueNumbers(snapshot.children) {
			result := classify(issue, repo.Native, cfg.NoPRCompletionPolicy, snapshot.graph, active, map[int]bool{}, map[int]Result{})
			if rootIDs[issue] {
				result = Result{State: StateError, Reason: configuredRootDiscoveryReason}
			}
			if len(owners[issue]) > 1 {
				result = Result{State: StateError, Reason: "issue belongs to more than one configured root"}
			}
			counts[result.State]++
			o.logIssueResolution(project.ID, snapshotID, snapshot.root, issue, result)
		}
		o.logger.Info("tracker dependency resolver: root snapshot",
			"project", project.ID, "root", snapshot.root, "snapshot", snapshotID,
			"children", len(snapshot.children), "ready", counts[StateReady], "blocked", counts[StateBlocked],
			"running", counts[StateRunning], "done", counts[StateDone], "error", counts[StateError],
			"observedAt", now,
		)
		o.updateLifecycle(cache, snapshot, retainedRoots[snapshot.root], counts, now)
		entry := cache.frontierRoot(snapshot, counts)
		frontier.Roots = append(frontier.Roots, entry)
		frontier.TotalNodes += entry.Children
		frontier.Ready += entry.Ready
		frontier.Running += entry.Running
		frontier.Blocked += entry.Blocked
		frontier.Done += entry.Done
		frontier.Error += entry.Error
		switch entry.Lifecycle {
		case domain.TrackerDependencyRootRetired:
			frontier.RootsRetired++
		case domain.TrackerDependencyRootQuiescent:
			frontier.RootsQuiescent++
			frontier.FrontierNodes += entry.Children - entry.Done
		default:
			frontier.RootsActive++
			frontier.FrontierNodes += entry.Children - entry.Done
		}
	}
	frontier.RetainedRoots, frontier.Reactivated, frontier.Refreshed = cache.stats.retained, cache.stats.reactivated, cache.stats.refreshed
	cycle.frontier = frontier
	if snapshotStore, ok := o.store.(SnapshotStore); ok && !hasFencedRoot && len(manifests.invalid) == 0 {
		defaultBranch := strings.TrimSpace(project.Config.WithDefaults().DefaultBranch)
		if strings.EqualFold(defaultBranch, domain.DefaultBranchAuto) {
			defaultBranch = domain.DefaultBranchAuto
		}
		observedAt := o.clock().UTC()
		stored := makeGraphSnapshot(project.ID, snapshotID, observedAt, cfg.DependencyRoots, snapshots, owners, rootIDs, active, sessions, domain.TrackerDependencyGraphResolverInputs{
			Repository:           repo.Native,
			DefaultBranch:        defaultBranch,
			ExpectedBase:         expectedBase,
			NoPRCompletionPolicy: cfg.NoPRCompletionPolicy,
		})
		if err := snapshotStore.SaveTrackerDependencyGraphSnapshot(ctx, project.ID, stored); err != nil {
			cycle.partialReason = "snapshot not persisted: " + safeScanError(err)
			o.logger.Error("tracker dependency resolver: could not persist complete graph snapshot", "project", project.ID, "snapshot", snapshotID, "err", err)
			o.recordScanFailure(ctx, project.ID, o.clock().UTC(), err)
		}
	}

	// Observation is complete; its budget must not be charged to releases.
	cancel()
	cycle.markObserved(o.clock().UTC())
	released, err := o.releasePhase(ctx, releaseInputs{
		project: project, repo: repo, dependencies: dependencyTracker, expectedBase: expectedBase,
		cfg: cfg, active: active, snapshotID: snapshotID, snapshots: snapshots, owners: owners,
		rootIDs: rootIDs, suppressed: suppressed,
	}, now)
	cache.refreshFromRelease(released.fresh)
	cycle.release, cycle.releaseErr = released, err
	if err != nil {
		return err
	}
	if invalid := manifests.invalidRootNumbers(); len(invalid) > 0 {
		cycle.partialReason = manifestFailure(invalid[0], manifests.invalid[invalid[0]])
		return fmt.Errorf("incomplete project snapshot: invalid ao-dag manifest for %s", formatInvalidRoots(invalid, manifests.invalid))
	}
	if hasFencedRoot {
		cycle.partialReason = "a configured root overlaps a fenced dependency graph publication"
		return errors.New("one or more configured roots overlap a fenced dependency graph; project snapshot is incomplete")
	}
	return nil
}

// errRetainedRootOverlap reports that a frozen retired root overlaps another
// root, so it must be re-read live before ownership is judged.
var errRetainedRootOverlap = errors.New("retained root overlaps another configured root")

type rootSnapshot struct {
	root          int
	snapshot      string
	rm            rootManifest
	rootIssue     ports.GitHubDependencyIssue
	manifestHash  string
	children      map[int]bool
	parentByChild map[int]int
	graph         map[int]ports.GitHubDependencyObservation
}

func directObserver(dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, expectedBase string) observeFunc {
	return func(ctx context.Context, issue int) (ports.GitHubDependencyObservation, error) {
		return dependencies.ObserveDependencyIssue(ctx, repo, issue, expectedBase)
	}
}

// observeFunc reads one issue's dependency observation.
type observeFunc func(ctx context.Context, issue int) (ports.GitHubDependencyObservation, error)

// buildRootSnapshotFrom builds one root's graph from its manifest. observeIssue
// must already attach manifest prerequisites.
func buildRootSnapshotFrom(ctx context.Context, observeIssue observeFunc, repo domain.TrackerRepo, root int, rootIssue ports.GitHubDependencyIssue, rm rootManifest, snapshot string) (rootSnapshot, error) {
	if rootIssue.IsPullRequest {
		return rootSnapshot{}, fmt.Errorf("configured root #%d is a pull request", root)
	}
	children, parentByChild := membershipOf(root, rm.manifest)
	graph, err := loadGraph(ctx, observeIssue, repo, sortedIssueNumbers(children))
	if err != nil {
		return rootSnapshot{}, err
	}
	return rootSnapshot{root: root, snapshot: snapshot, rootIssue: rootIssue, rm: rm, manifestHash: rm.hash, children: children, parentByChild: parentByChild, graph: graph}, nil
}

func sortedIssueNumbers(issues map[int]bool) []int {
	numbers := make([]int, 0, len(issues))
	for issue := range issues {
		numbers = append(numbers, issue)
	}
	sort.Ints(numbers)
	return numbers
}

func rootSnapshotIssueNumbers(snapshot rootSnapshot) []int {
	issues := make(map[int]bool, len(snapshot.children)+len(snapshot.graph)+1)
	if snapshot.root > 0 {
		issues[snapshot.root] = true
	}
	for issue := range snapshot.children {
		if issue > 0 {
			issues[issue] = true
		}
	}
	for issue := range snapshot.graph {
		if issue > 0 {
			issues[issue] = true
		}
	}
	return sortedIssueNumbers(issues)
}

func rootSnapshotIssueBody(snapshot rootSnapshot, issue int) string {
	if issue == snapshot.root {
		return snapshot.rootIssue.Body
	}
	if observation, ok := snapshot.graph[issue]; ok {
		return observation.Issue.Body
	}
	return ""
}

func loadGraph(ctx context.Context, observeIssue observeFunc, repo domain.TrackerRepo, starts []int) (map[int]ports.GitHubDependencyObservation, error) {
	graph := make(map[int]ports.GitHubDependencyObservation)
	edgeCount := 0
	queued := make(map[int]bool)
	queue := append([]int(nil), starts...)
	for _, issue := range starts {
		queued[issue] = true
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		issue := queue[0]
		queue = queue[1:]
		if _, exists := graph[issue]; exists {
			continue
		}
		if len(graph) >= domain.MaxTrackerDependencyIssuesPerRoot {
			return nil, fmt.Errorf("dependency graph exceeds maximum of %d issues", domain.MaxTrackerDependencyIssuesPerRoot)
		}
		observation, err := observeIssue(ctx, issue)
		if err != nil {
			return nil, fmt.Errorf("observe issue #%d: %w", issue, err)
		}
		if observation.Issue.Number != issue || observation.Issue.IsPullRequest {
			return nil, fmt.Errorf("issue #%d returned incomplete identity or is a pull request", issue)
		}
		edgeCount += len(observation.BlockedBy)
		if edgeCount > domain.MaxTrackerDependencyEdgesPerRoot {
			return nil, fmt.Errorf("dependency graph exceeds maximum of %d blocker edges", domain.MaxTrackerDependencyEdgesPerRoot)
		}
		graph[issue] = observation
		for _, blocker := range observation.BlockedBy {
			if blocker.Number <= 0 || !sameRepo(blocker.Repository, repo.Native) {
				return nil, fmt.Errorf("issue #%d has unsupported or malformed blocker %s#%d", issue, blocker.Repository, blocker.Number)
			}
			if !queued[blocker.Number] {
				queued[blocker.Number] = true
				queue = append(queue, blocker.Number)
			}
		}
	}
	return graph, nil
}

func classify(issue int, repository string, noPRPolicy domain.TrackerNoPRCompletionPolicy, graph map[int]ports.GitHubDependencyObservation, active map[string]bool, visiting map[int]bool, memo map[int]Result) Result {
	if result, ok := memo[issue]; ok {
		return result
	}
	if visiting[issue] {
		return Result{State: StateError, Reason: fmt.Sprintf("dependency cycle includes #%d", issue)}
	}
	observation, ok := graph[issue]
	if !ok {
		return Result{State: StateError, Reason: fmt.Sprintf("issue #%d is missing from the complete dependency snapshot", issue)}
	}
	isRunning := observation.Completion.Running || active[repoIssueKey(repository, issue)]
	if observation.Completion.Error != "" {
		result := classifyEvidenceConflict(issue, isRunning, observation.Completion.Error)
		memo[issue] = result
		return result
	}
	if !strings.EqualFold(observation.Issue.State, "open") && !strings.EqualFold(observation.Issue.State, "closed") {
		result := classifyEvidenceConflict(issue, isRunning, fmt.Sprintf("issue state %q is not eligible for dispatch or completion", observation.Issue.State))
		memo[issue] = result
		return result
	}
	if observation.Completion.Completed && !strings.EqualFold(observation.Issue.State, "closed") {
		result := classifyEvidenceConflict(issue, isRunning, "completion evidence conflicts with the current open issue state; the issue may have been reopened")
		memo[issue] = result
		return result
	}
	if observation.Completion.Completed && observation.Issue.StateReason != "" && !strings.EqualFold(observation.Issue.StateReason, "completed") {
		result := classifyEvidenceConflict(issue, isRunning, fmt.Sprintf("completion evidence conflicts with closed issue reason %q", observation.Issue.StateReason))
		memo[issue] = result
		return result
	}
	visiting[issue] = true
	defer delete(visiting, issue)
	blockers := make([]string, 0, len(observation.BlockedBy))
	mergeCommits := make([]string, 0, len(observation.BlockedBy)+1)
	for _, ref := range observation.BlockedBy {
		result := classify(ref.Number, repository, noPRPolicy, graph, active, visiting, memo)
		if result.State == StateError {
			if isRunning {
				running := Result{State: StateRunning, Reason: fmt.Sprintf("active work remains running; dependency conflict at blocker #%d: %s", ref.Number, result.Reason)}
				memo[issue] = running
				return running
			}
			failure := Result{State: StateError, Reason: fmt.Sprintf("blocker #%d is ERROR: %s", ref.Number, result.Reason)}
			memo[issue] = failure
			return failure
		}
		if result.State != StateDone {
			blockers = append(blockers, fmt.Sprintf("#%d:%s", ref.Number, result.State))
		} else {
			mergeCommits = append(mergeCommits, result.RequiredMergeCommits...)
		}
	}
	if len(blockers) > 0 {
		state := StateBlocked
		reason := "explicit prerequisites are not complete"
		if isRunning {
			state = StateRunning
			reason = "active work remains running despite changed or incomplete prerequisites"
		}
		result := Result{State: state, Blockers: blockers, Reason: reason, RequiredMergeCommits: uniqueMergeCommits(mergeCommits)}
		memo[issue] = result
		return result
	}
	if observation.Completion.Completed {
		if observation.Completion.PRNumber == 0 && noPRPolicy == domain.TrackerNoPRCompletionNever {
			result := Result{State: StateError, Reason: "no-PR completion is disabled by project policy"}
			memo[issue] = result
			return result
		}
		if validCommitSHA(observation.Completion.MergeCommitSHA) {
			mergeCommits = append(mergeCommits, strings.ToLower(observation.Completion.MergeCommitSHA))
		}
		result := Result{State: StateDone, Reason: observation.Completion.Reason, RequiredMergeCommits: uniqueMergeCommits(mergeCommits)}
		memo[issue] = result
		return result
	}
	if isRunning {
		result := Result{State: StateRunning, Reason: firstNonEmpty(observation.Completion.Reason, "an active AO session or linked pull request exists"), RequiredMergeCommits: uniqueMergeCommits(mergeCommits)}
		memo[issue] = result
		return result
	}
	if !strings.EqualFold(observation.Issue.State, "open") {
		result := Result{State: StateError, Reason: fmt.Sprintf("closed issue did not meet the completion policy: %s", observation.Issue.StateReason)}
		memo[issue] = result
		return result
	}
	result := Result{State: StateReady, Reason: "all explicit prerequisites are complete", RequiredMergeCommits: uniqueMergeCommits(mergeCommits)}
	if len(observation.BlockedBy) == 0 {
		result.Reason = "no explicit prerequisites"
	}
	memo[issue] = result
	return result
}

func classifyEvidenceConflict(issue int, isRunning bool, reason string) Result {
	if isRunning {
		return Result{State: StateRunning, Reason: fmt.Sprintf("active work remains running; dependency conflict at issue #%d: %s", issue, reason)}
	}
	return Result{State: StateError, Reason: reason}
}

func uniqueMergeCommits(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if validCommitSHA(value) && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func validCommitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, r := range value {
		isHex := r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'
		if !isHex {
			return false
		}
	}
	return true
}

// Manifests is one observation of every configured root's ao-dag manifest.
type Manifests struct {
	set manifestSet
	// recalled holds, per root, the members of its currently approved revision
	// as recorded by the last complete snapshot.
	recalled map[int]map[int]bool
}

// HasInvalidRoots reports whether any configured root's manifest cannot be
// trusted, so admission needs RecallMembership to tell members from others.
func (m *Manifests) HasInvalidRoots() bool { return m != nil && len(m.set.invalid) > 0 }

// RecallMembership takes root membership from the last complete snapshot. A
// root is recalled only when the snapshot observed the same repository and the
// revision the owner still approves; any other record proves nothing.
func (m *Manifests) RecallMembership(repo domain.TrackerRepo, snapshot *domain.TrackerDependencyGraphSnapshot) {
	if m == nil || snapshot == nil || !sameRepo(snapshot.ResolverInputs.Repository, repo.Native) {
		return
	}
	m.recalled = make(map[int]map[int]bool, len(snapshot.Roots))
	for _, root := range snapshot.Roots {
		if root.ManifestHash != "" && root.ManifestHash == m.set.approved[root.Issue] {
			m.recalled[root.Issue] = map[int]bool{}
		}
	}
	for _, edge := range snapshot.Edges {
		if members, ok := m.recalled[edge.FromIssue]; ok && edge.Kind == domain.TrackerDependencyGraphParentEdge {
			members[edge.ToIssue] = true
		}
	}
}

// gatingRoot returns the first invalid root that lists issue, in its body or its
// recalled membership. For an issue no valid root owns it also returns a root
// that might list it: an approved root whose membership was not recalled. A root
// never approved has no members beyond what its body claims.
func (m *Manifests) gatingRoot(issue int, owned bool) (int, bool) {
	for _, root := range m.set.invalidRootNumbers() {
		if _, listed := m.set.unapproved[root].manifest.Nodes[issue]; listed {
			return root, true
		}
		if m.set.approved[root] == "" {
			continue
		}
		if members, known := m.recalled[root]; members[issue] || (!known && !owned) {
			return root, true
		}
	}
	return 0, false
}

// ReadManifests reads each configured root once and parses its manifest. A
// transport failure is returned as an error (callers fail closed); a missing
// or invalid manifest is recorded per root and claims nothing.
func ReadManifests(ctx context.Context, dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, roots []domain.TrackerDependencyRoot) (*Manifests, error) {
	fresh, err := readFreshRoots(ctx, dependencies, repo, roots)
	if err != nil {
		return nil, err
	}
	return &Manifests{set: fresh.manifests}, nil
}

// CheckAdmission applies the same complete dependency graph to already
// assigned issues. It is used by tracker intake so manual or App-created
// assignment cannot bypass a newly added blocker.
func CheckAdmission(ctx context.Context, dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, manifests *Manifests, issue int, expectedBase string, active map[string]bool) (Result, error) {
	return CheckAdmissionWithPolicy(ctx, dependencies, repo, manifests, issue, expectedBase, active, domain.TrackerNoPRCompletionClosedCompleted)
}

// CheckAdmissionWithPolicy applies dependency admission using the project's
// explicit no-PR completion policy. Prerequisites come only from the
// configured roots' manifests. An issue no valid root lists is an ordinary
// issue with no prerequisites. While a configured root's manifest is invalid,
// admission fails closed for its members, even those a valid root also lists,
// and for any unowned issue that cannot be shown not to be one (see
// Manifests.RecallMembership).
func CheckAdmissionWithPolicy(ctx context.Context, dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, manifests *Manifests, issue int, expectedBase string, active map[string]bool, noPRPolicy domain.TrackerNoPRCompletionPolicy) (Result, error) {
	if issue <= 0 {
		return Result{State: StateError, Reason: "issue number must be positive"}, nil
	}
	if manifests == nil {
		return Result{}, errors.New("root manifests were not read")
	}
	owners := manifests.set.owners(issue)
	if len(owners) > 1 {
		return Result{State: StateError, Reason: "issue belongs to more than one configured root"}, nil
	}
	set := manifests.set
	if root, gated := manifests.gatingRoot(issue, len(owners) == 1); gated {
		return Result{State: StateError, Reason: "dependency membership cannot be verified: " + manifestFailure(root, set.invalid[root])}, nil
	}
	if len(owners) == 0 {
		// Shown not to belong to any invalid root: an ordinary issue. Only the
		// candidate is exempt; the guard on unowned prerequisites stays.
		set.nonMember = issue
	}
	root := 0
	if len(owners) == 1 {
		root = owners[0]
	}
	if expectedBase == "" {
		var err error
		expectedBase, err = dependencies.DefaultBranch(ctx, repo)
		if err != nil {
			return Result{}, err
		}
	}
	graph, err := loadGraph(ctx, set.attach(root, repo.Native, directObserver(dependencies, repo, expectedBase)), repo, []int{issue})
	if err != nil {
		return Result{}, err
	}
	return classify(issue, repo.Native, noPRPolicy, graph, active, map[int]bool{}, map[int]Result{}), nil
}

// release strictly revalidates one candidate against GitHub: its root
// membership and prerequisites (freshly re-read root manifests) and its
// current completion evidence. Only
// if it is still a member, READY, open and unowned does it add the release
// assignee. Nothing read during observation, and nothing cached across
// cycles, can authorize an assignment.
func (o *Observer) release(ctx context.Context, project domain.ProjectRecord, repo domain.TrackerRepo, dependencies ports.GitHubDependencyTracker, memo *candidateMemo, expectedBase string, candidate releaseCandidate, configuredRoots []domain.TrackerDependencyRoot, noPRPolicy domain.TrackerNoPRCompletionPolicy, active map[string]bool, snapshot string) (string, error) {
	issue, issueBody, login := candidate.issue, candidate.body, candidate.assignee
	if gate, ok := o.store.(interface {
		AcquireTrackerDependencyGraphIssueGate(context.Context, string, int, string) (func(), bool, error)
	}); ok {
		release, allowed, err := gate.AcquireTrackerDependencyGraphIssueGate(ctx, project.ID, issue, issueBody)
		if err != nil {
			return "", fmt.Errorf("acquire issue #%d publication gate: %w", issue, err)
		}
		if !allowed {
			o.logger.Info("tracker dependency resolver: issue fenced before release", "project", project.ID, "issue", issue)
			return releaseOutcomeFenced, nil
		}
		defer release()
	}
	if reader, ok := o.store.(interface {
		GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error)
	}); ok {
		currentProject, found, readErr := reader.GetProject(ctx, project.ID)
		if readErr != nil {
			return "", fmt.Errorf("reload project %s before release: %w", project.ID, readErr)
		}
		if !found || !currentProject.ArchivedAt.IsZero() {
			o.logger.Info("tracker dependency resolver: project unavailable before release", "project", project.ID, "issue", issue)
			return releaseOutcomeNotReady, nil
		}
		intake, _ := currentProject.Config.EffectiveTrackerIntake(o.projectDefaults)
		intake = intake.WithDefaults()
		if !intake.Enabled || intake.Disabled {
			o.logger.Info("tracker dependency resolver: tracker intake disabled before release", "project", project.ID, "issue", issue)
			return releaseOutcomeNotReady, nil
		}
		configuredRoots = intake.DependencyRoots
	}
	var currentRoot *domain.TrackerDependencyRoot
	for i := range configuredRoots {
		if configuredRoots[i].Issue == candidate.root {
			currentRoot = &configuredRoots[i]
			break
		}
	}
	if currentRoot == nil {
		o.logger.Info("tracker dependency resolver: root removed before release", "project", project.ID, "root", candidate.root, "issue", issue)
		return releaseOutcomeNotReady, nil
	}
	if !strings.EqualFold(strings.TrimSpace(currentRoot.ReleaseAssignee), strings.TrimSpace(login)) {
		o.logger.Info("tracker dependency resolver: root release assignee changed before release", "project", project.ID, "root", candidate.root, "issue", issue, "previous", login, "current", currentRoot.ReleaseAssignee)
		return releaseOutcomeNotReady, nil
	}
	fresh, err := readFreshRoots(ctx, dependencies, repo, configuredRoots)
	if err != nil {
		return "", fmt.Errorf("recheck root manifests: %w", err)
	}
	if fence, ok := o.store.(interface {
		IsTrackerDependencyGraphRootFenced(context.Context, string, int, string) (bool, error)
	}); ok {
		// Only the candidate's own root is fenced here: another root's open
		// publication must not stop independent healthy roots. If that root
		// also lists the candidate, verifyMembership reports shared ownership.
		fenced, fenceErr := fence.IsTrackerDependencyGraphRootFenced(ctx, project.ID, candidate.root, fresh.bodies[candidate.root])
		if fenceErr != nil {
			return "", fmt.Errorf("root #%d publication fence unavailable: %w", candidate.root, fenceErr)
		}
		if fenced {
			o.logger.Info("tracker dependency resolver: root fenced before release", "project", project.ID, "root", candidate.root, "issue", issue)
			return releaseOutcomeFenced, nil
		}
	}
	if reason := fresh.verifyMembership(issue, candidate.root); reason != "" {
		o.logIssueResolution(project.ID, snapshot, candidate.root, issue, Result{State: StateError, Reason: reason})
		return releaseOutcomeNotReady, nil
	}
	graph, err := loadGraph(ctx, fresh.manifests.attach(candidate.root, repo.Native, memo.releaseObserver(dependencies, repo, expectedBase, issue)), repo, []int{issue})
	if err != nil {
		return "", fmt.Errorf("recheck current dependency graph: %w", err)
	}
	result := classify(issue, repo.Native, noPRPolicy, graph, active, map[int]bool{}, map[int]Result{})
	if result.State != StateReady {
		o.logIssueResolution(project.ID, snapshot, 0, issue, result)
		return releaseOutcomeNotReady, nil
	}
	current := graph[issue].Issue
	disposition, err := releaseDisposition(result, current, login)
	if err != nil {
		return "", err
	}
	switch disposition {
	case DispositionAlreadyAssigned:
		o.logger.Info("tracker dependency resolver: release already assigned", "project", project.ID, "issue", issue, "assignee", login, "snapshot", snapshot)
		return releaseOutcomeAlreadyAssigned, nil
	case DispositionConflict:
		reason := fmt.Sprintf("ownership conflict: issue is already assigned to %s; release assignee %s was not added", strings.Join(current.Assignees, ", "), login)
		o.logIssueResolution(project.ID, snapshot, 0, issue, Result{State: StateError, Reason: reason})
		return releaseOutcomeConflict, nil
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("revalidation budget exhausted before assignment: %w", err)
	}
	memo.evict(issue)
	updated, err := dependencies.AddAssignee(ctx, repo, issue, login)
	if err != nil {
		if _, limited := rateLimitResume(err, o.clock()); limited || ctx.Err() != nil {
			// Rate limits are provider-scoped; an expired candidate budget is
			// candidate-scoped (an ambiguous write is reconciled next cycle by
			// the idempotent already-assigned check).
			return "", err
		}
		return "", &releaseWriteError{err: err}
	}
	if !containsStringFold(updated.Assignees, login) {
		return "", &releaseWriteError{err: errors.New("GitHub did not confirm the configured release assignee")}
	}
	o.logger.Info("tracker dependency resolver: released ready issue", "project", project.ID, "issue", issue, "assignee", login, "snapshot", snapshot)
	return releaseOutcomeReleased, nil
}

func (o *Observer) logIssueResolution(project, snapshot string, root, issue int, result Result) {
	attrs := []any{"project", project, "issue", issue, "state", result.State, "reason", result.Reason, "snapshot", snapshot}
	if root > 0 {
		attrs = append(attrs, "root", root)
	}
	if len(result.Blockers) > 0 {
		attrs = append(attrs, "blockers", result.Blockers)
	}
	if result.State == StateError {
		o.logger.Warn("tracker dependency resolver: issue resolution", attrs...)
		return
	}
	o.logger.Info("tracker dependency resolver: issue resolution", attrs...)
}

func trackerRepo(project domain.ProjectRecord, cfg domain.TrackerIntakeConfig) (domain.TrackerRepo, error) {
	native, err := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, cfg)
	if err != nil {
		return domain.TrackerRepo{}, err
	}
	return domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: native}, nil
}

func sameRepo(a, b string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(a), "/"), strings.Trim(strings.TrimSpace(b), "/"))
}

func activeIssues(sessions []domain.SessionRecord) map[string]bool {
	active := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		if session.IsTerminated || session.IssueID == "" {
			continue
		}
		if repo, issue, ok := parseGitHubIssueID(string(session.IssueID)); ok {
			active[repoIssueKey(repo, issue)] = true
		}
	}
	return active
}

// ActiveIssueKeys returns current AO session claims in the same canonical
// repository/issue form used by dependency admission.
func ActiveIssueKeys(sessions []domain.SessionRecord) map[string]bool {
	return activeIssues(sessions)
}

func parseGitHubIssueID(id string) (string, int, bool) {
	native, ok := strings.CutPrefix(strings.TrimSpace(id), "github:")
	if !ok {
		return "", 0, false
	}
	repo, numberText, ok := strings.Cut(native, "#")
	if !ok {
		return "", 0, false
	}
	issue, err := strconv.Atoi(numberText)
	if err != nil || issue <= 0 || !strings.Contains(repo, "/") {
		return "", 0, false
	}
	return strings.ToLower(repo), issue, true
}

// ActiveKey is the key under which ActiveIssueKeys-style maps mark an issue
// with a live AO session.
func ActiveKey(repo string, issue int) string { return repoIssueKey(repo, issue) }

func repoIssueKey(repo string, issue int) string {
	return strings.ToLower(repo) + "#" + strconv.Itoa(issue)
}

func rootKey(project string, issue int) string {
	return project + "#" + strconv.Itoa(issue)
}

func rootConfig(roots []domain.TrackerDependencyRoot, issue int) domain.TrackerDependencyRoot {
	for _, root := range roots {
		if root.Issue == issue {
			return root
		}
	}
	return domain.TrackerDependencyRoot{}
}

func containsLogin(values []string, login string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), login) {
			return true
		}
	}
	return false
}

func containsStringFold(values []string, login string) bool { return containsLogin(values, login) }

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
