package dependencyresolver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Health thresholds. Health is derived when status is read, so a scheduler
// that stops cycling is reported as failing even though no cycle records it.
const (
	// stalledCyclesFailing is how many consecutive cycles may attempt releases
	// with every attempt failing before health is failing.
	stalledCyclesFailing = 2
	// readyWaitingCycles is how many tick intervals a pending READY issue may
	// wait before it is reported.
	readyWaitingCycles = 3
	// observationNearBudgetPercent reports observation that used most of its budget.
	observationNearBudgetPercent = 75
)

// projectStatus is the published scheduler state for one project. It is
// written by the poll goroutine at cycle boundaries and read by status
// readers, always under Observer.statusMu. It holds copies, never references
// into the scheduler's working state.
type projectStatus struct {
	running       bool
	lastCycle     *domain.TrackerDependencySchedulerCycle
	stalledCycles int
	candidates    []domain.TrackerDependencySchedulerCandidate
	suppressed    []domain.TrackerDependencySchedulerRootBackoff
}

// cycleRecord collects one project cycle's measurements as it runs.
type cycleRecord struct {
	startedAt time.Time
	requests  *ports.TrackerRequestCounter
	observed  bool
	// partial: observation and releases completed for unfenced roots, but no
	// project snapshot was published because a root overlaps a fenced graph
	// publication.
	partialReason   string
	observeDoneAt   time.Time
	observeRequests int64
	manifests       []domain.TrackerDependencySchedulerManifest
	release         releasePhaseResult
	releaseErr      error
	cache           cacheCycleStats
	frontier        *domain.TrackerDependencySchedulerFrontier
}

// markObserved closes the observation phase's measurements.
func (c *cycleRecord) markObserved(now time.Time) {
	c.observed = true
	c.observeDoneAt = now
	c.observeRequests = c.requests.Load()
}

func (o *Observer) markStarted(now time.Time) {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	if o.startedAt.IsZero() {
		o.startedAt = now
	}
}

func (o *Observer) beginProjectCycle(ctx context.Context, projectID string, now time.Time) (context.Context, *cycleRecord) {
	counted, requests := ports.WithTrackerRequestCounter(ctx)
	o.statusMu.Lock()
	status := o.projectStatusLocked(projectID)
	status.running = true
	o.statusMu.Unlock()
	return counted, &cycleRecord{startedAt: now, requests: requests}
}

func (o *Observer) projectStatusLocked(projectID string) *projectStatus {
	status := o.status[projectID]
	if status == nil {
		status = &projectStatus{}
		o.status[projectID] = status
	}
	return status
}

// finishProjectCycle publishes the cycle's outcome and logs its summary. A
// cycle interrupted by shutdown is not recorded.
func (o *Observer) finishProjectCycle(ctx context.Context, projectID string, cycle *cycleRecord, err error) {
	finishedAt := o.clock().UTC()
	if ctx.Err() != nil {
		o.statusMu.Lock()
		o.projectStatusLocked(projectID).running = false
		o.statusMu.Unlock()
		return
	}
	summary := domain.TrackerDependencySchedulerCycle{
		StartedAt:  cycle.startedAt,
		FinishedAt: finishedAt,
		Outcome:    domain.TrackerDependencySchedulerCycleOK,
	}
	if err != nil {
		summary.Error = safeScanError(err)
	} else if cycle.partialReason != "" {
		summary.Error = cycle.partialReason
	}
	observeEnd := finishedAt
	switch {
	case !cycle.observed:
		summary.Outcome = domain.TrackerDependencySchedulerCycleObservationFailed
		summary.ObserveRequests = cycle.requests.Load()
	default:
		observeEnd = cycle.observeDoneAt
		summary.ObserveRequests = cycle.observeRequests
		summary.ReleaseRequests = cycle.requests.Load() - cycle.observeRequests
		summary.ReleaseMillis = finishedAt.Sub(observeEnd).Milliseconds()
		switch {
		case cycle.releaseErr != nil:
			summary.Outcome = domain.TrackerDependencySchedulerCycleReleaseFailed
		case cycle.partialReason != "" || err != nil:
			// An error after a complete observation that is not a release
			// failure still means the cycle did not complete cleanly.
			summary.Outcome = domain.TrackerDependencySchedulerCyclePartial
		}
	}
	summary.ObserveMillis = observeEnd.Sub(cycle.startedAt).Milliseconds()
	summary.Ready = cycle.release.ready
	summary.Attempted = cycle.release.attempted
	summary.Released = cycle.release.released
	summary.Failed = cycle.release.failed
	summary.Deferred = cycle.release.deferred
	if cycle.cache.feedStatus == "" {
		// The cycle failed before the observation cache was consulted.
		cycle.cache.feedStatus = feedStatusSkipped
	}
	summary.ObservationCache = domain.TrackerDependencySchedulerCacheStats{
		Entries: cycle.cache.entries, Hits: cycle.cache.hits, Misses: cycle.cache.misses,
		RollingRechecked: cycle.cache.rollingEvicted, FeedEvicted: cycle.cache.feedEvicted,
		ReleaseEvicted: cycle.cache.releaseEvicted, FeedStatus: cycle.cache.feedStatus,
		Flushed: cycle.cache.flushedByChange,
	}
	summary.Manifests = append([]domain.TrackerDependencySchedulerManifest{}, cycle.manifests...)

	summary.Frontier = cycle.frontier
	candidates := o.publishedCandidates(projectID)
	suppressed := o.publishedSuppressedRoots(projectID, finishedAt)

	o.statusMu.Lock()
	status := o.projectStatusLocked(projectID)
	if cycle.observed {
		// A stall is READY work whose every release attempt failed.
		if summary.Ready > 0 && summary.Attempted > 0 && summary.Released == 0 && summary.Failed == summary.Attempted {
			status.stalledCycles++
		} else {
			status.stalledCycles = 0
		}
	}
	summary.StalledCycles = status.stalledCycles
	status.running = false
	status.lastCycle = &summary
	status.candidates = candidates
	status.suppressed = suppressed
	o.statusMu.Unlock()

	level := o.logger.Info
	if summary.Outcome != domain.TrackerDependencySchedulerCycleOK {
		level = o.logger.Warn
	}
	level("tracker dependency resolver: cycle summary",
		"project", projectID, "outcome", summary.Outcome,
		"observeDuration", time.Duration(summary.ObserveMillis)*time.Millisecond,
		"releaseDuration", time.Duration(summary.ReleaseMillis)*time.Millisecond,
		"observeRequests", summary.ObserveRequests, "releaseRequests", summary.ReleaseRequests,
		"ready", summary.Ready, "attempted", summary.Attempted, "released", summary.Released,
		"failed", summary.Failed, "deferred", summary.Deferred, "stalledCycles", summary.StalledCycles,
		"cacheEntries", summary.ObservationCache.Entries, "cacheHits", summary.ObservationCache.Hits,
		"cacheMisses", summary.ObservationCache.Misses, "rollingRechecked", summary.ObservationCache.RollingRechecked,
		"feedEvicted", summary.ObservationCache.FeedEvicted, "releaseEvicted", summary.ObservationCache.ReleaseEvicted,
		"feedStatus", summary.ObservationCache.FeedStatus,
		"err", summary.Error,
	)
}

// publishedCandidates copies this project's pending READY candidates. Issues
// released this cycle are no longer pending.
func (o *Observer) publishedCandidates(projectID string) []domain.TrackerDependencySchedulerCandidate {
	prefix := projectID + "#"
	out := make([]domain.TrackerDependencySchedulerCandidate, 0)
	for key, state := range o.candidates {
		if !strings.HasPrefix(key, prefix) || state.readySince.IsZero() || state.lastOutcome == releaseOutcomeReleased {
			continue
		}
		issue := 0
		if _, err := fmt.Sscanf(strings.TrimPrefix(key, prefix), "%d", &issue); err != nil {
			continue
		}
		candidate := domain.TrackerDependencySchedulerCandidate{
			Issue: issue, Root: state.root, ReadySince: state.readySince, Failures: state.failures,
			LastOutcome: state.lastOutcome, LastError: state.lastError,
			LastAttemptAt: optionalTime(state.lastAttemptAt), NextAttemptAt: optionalTime(state.nextAttemptAt),
		}
		out = append(out, candidate)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Issue < out[j].Issue })
	return out
}

func (o *Observer) publishedSuppressedRoots(projectID string, now time.Time) []domain.TrackerDependencySchedulerRootBackoff {
	prefix := projectID + "#"
	out := make([]domain.TrackerDependencySchedulerRootBackoff, 0)
	for key, until := range o.backoffUntil {
		if !strings.HasPrefix(key, prefix) || !now.Before(until) {
			continue
		}
		root := 0
		if _, err := fmt.Sscanf(strings.TrimPrefix(key, prefix), "%d", &root); err != nil {
			continue
		}
		out = append(out, domain.TrackerDependencySchedulerRootBackoff{Root: root, Until: until})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	return out
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func (o *Observer) setProviderBackoff(until time.Time) {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	if until.After(o.providerBackoffUntil) {
		o.providerBackoffUntil = until
	}
}

// overdueAfter is how long after the last completed cycle (or scheduler start)
// health reports cycle_overdue: two missed ticks beyond a worst-case cycle.
func (o *Observer) overdueAfter() time.Duration {
	return 2*o.tick + o.scanTimeout + time.Duration(o.maxReleases)*o.candidateTimeout
}

// TrackerDependencySchedulerStatus reports the scheduler's live state and
// derived health for one project. ok is false until the scheduler has started.
// It never calls the tracker.
func (o *Observer) TrackerDependencySchedulerStatus(projectID domain.ProjectID) (domain.TrackerDependencySchedulerStatus, bool) {
	now := o.clock().UTC()
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	if o.startedAt.IsZero() {
		return domain.TrackerDependencySchedulerStatus{}, false
	}
	status := domain.TrackerDependencySchedulerStatus{
		StartedAt:       o.startedAt,
		Candidates:      []domain.TrackerDependencySchedulerCandidate{},
		SuppressedRoots: []domain.TrackerDependencySchedulerRootBackoff{},
		Budgets: domain.TrackerDependencySchedulerBudgets{
			TickIntervalMillis:        o.tick.Milliseconds(),
			ObservationTimeoutMillis:  o.scanTimeout.Milliseconds(),
			CandidateTimeoutMillis:    o.candidateTimeout.Milliseconds(),
			MaxReleasesPerCycle:       o.maxReleases,
			CandidateBackoffMinMillis: o.candidateBackoffInitial.Milliseconds(),
			CandidateBackoffMaxMillis: o.candidateBackoffMax.Milliseconds(),
			RollingRechecks:           o.rollingRechecks,
			RootRetireAfterMillis:     o.rootRetireAfter.Milliseconds(),
			RootAuditIntervalMillis:   o.rootAuditInterval.Milliseconds(),
		},
	}
	rateLimited := now.Before(o.providerBackoffUntil)
	if rateLimited {
		status.ProviderBackoffUntil = optionalTime(o.providerBackoffUntil)
	}
	stalled := 0
	if published := o.status[string(projectID)]; published != nil {
		status.Running = published.running
		stalled = published.stalledCycles
		if published.lastCycle != nil {
			cycle := *published.lastCycle
			status.LastCycle = &cycle
		}
		status.Candidates = append(status.Candidates, published.candidates...)
		for _, root := range published.suppressed {
			if now.Before(root.Until) {
				status.SuppressedRoots = append(status.SuppressedRoots, root)
			}
		}
	}
	status.Reasons = o.healthReasons(status, stalled, rateLimited, now)
	status.Health = domain.TrackerDependencySchedulerHealthy
	for _, reason := range status.Reasons {
		if failingReason(reason.Code) {
			status.Health = domain.TrackerDependencySchedulerFailing
			break
		}
		status.Health = domain.TrackerDependencySchedulerDegraded
	}
	return status, true
}

func failingReason(code domain.TrackerDependencySchedulerReasonCode) bool {
	switch code {
	case domain.TrackerDependencySchedulerObservationFailed,
		domain.TrackerDependencySchedulerCycleOverdue,
		domain.TrackerDependencySchedulerReleaseStalled:
		return true
	}
	return false
}

// healthReasons lists failing reasons first, then degraded ones, each in a
// deterministic order.
func (o *Observer) healthReasons(status domain.TrackerDependencySchedulerStatus, stalled int, rateLimited bool, now time.Time) []domain.TrackerDependencySchedulerReason {
	reasons := make([]domain.TrackerDependencySchedulerReason, 0)
	add := func(code domain.TrackerDependencySchedulerReasonCode, issue int, format string, args ...any) {
		reasons = append(reasons, domain.TrackerDependencySchedulerReason{Code: code, Issue: issue, Message: fmt.Sprintf(format, args...)})
	}
	cycle := status.LastCycle
	if cycle != nil && cycle.Outcome == domain.TrackerDependencySchedulerCycleObservationFailed {
		add(domain.TrackerDependencySchedulerObservationFailed, 0, "last observation failed closed; nothing was released: %s", cycle.Error)
	}
	since, sinceLabel := status.StartedAt, "scheduler start"
	if cycle != nil {
		since, sinceLabel = cycle.FinishedAt, "the last completed cycle"
	}
	if !rateLimited && now.Sub(since) > o.overdueAfter() {
		add(domain.TrackerDependencySchedulerCycleOverdue, 0, "no cycle completed in %s since %s (expected every %s)", now.Sub(since).Round(time.Second), sinceLabel, o.tick)
	}
	if stalled >= stalledCyclesFailing {
		add(domain.TrackerDependencySchedulerReleaseStalled, 0, "READY issues exist but every release attempt failed for %d consecutive cycles", stalled)
	} else if stalled > 0 {
		add(domain.TrackerDependencySchedulerReleaseFailures, 0, "every release attempt failed in the last cycle")
	}
	if rateLimited {
		add(domain.TrackerDependencySchedulerRateLimited, 0, "GitHub rate limit; dependency reconciliation paused until %s", status.ProviderBackoffUntil.Format(time.RFC3339))
	}
	for _, root := range status.SuppressedRoots {
		add(domain.TrackerDependencySchedulerRootSuppressed, root.Root, "root #%d releases paused until %s after a root-scoped failure", root.Root, root.Until.Format(time.RFC3339))
	}
	for _, candidate := range status.Candidates {
		switch {
		case candidate.Failures > 0:
			// Reported until an attempt succeeds, including after the backoff
			// elapses and before the next cycle retries it.
			next := "next cycle"
			if candidate.NextAttemptAt != nil && now.Before(*candidate.NextAttemptAt) {
				next = candidate.NextAttemptAt.Format(time.RFC3339)
			}
			add(domain.TrackerDependencySchedulerCandidateBackoff, candidate.Issue, "#%d failed %d consecutive release attempt(s); next attempt %s: %s", candidate.Issue, candidate.Failures, next, candidate.LastError)
		case now.Sub(candidate.ReadySince) > readyWaitingCycles*o.tick:
			add(domain.TrackerDependencySchedulerReadyWaiting, candidate.Issue, "#%d has been READY and unreleased for %s", candidate.Issue, now.Sub(candidate.ReadySince).Round(time.Second))
		}
	}
	if cycle != nil && cycle.Outcome != domain.TrackerDependencySchedulerCycleObservationFailed && o.scanTimeout > 0 &&
		cycle.ObserveMillis*100 > o.scanTimeout.Milliseconds()*observationNearBudgetPercent {
		add(domain.TrackerDependencySchedulerObservationNearBudget, 0, "observation took %s of its %s budget", (time.Duration(cycle.ObserveMillis) * time.Millisecond).Round(time.Second), o.scanTimeout)
	}
	if cycle != nil && cycle.Outcome == domain.TrackerDependencySchedulerCyclePartial {
		add(domain.TrackerDependencySchedulerSnapshotIncomplete, 0, "the last cycle published no snapshot (graph freshness is stale): %s", cycle.Error)
	}
	if cycle != nil {
		for _, manifest := range cycle.Manifests {
			if manifest.Error != "" {
				add(domain.TrackerDependencySchedulerManifestInvalid, manifest.Root, "root #%d has no valid ao-dag manifest; it releases nothing: %s", manifest.Root, manifest.Error)
			}
		}
	}
	if cycle != nil && cycle.ObservationCache.FeedStatus == feedStatusFailed {
		add(domain.TrackerDependencySchedulerChangeFeedFailed, 0, "change feed failed; cached history relies on rolling rechecks and release revalidation")
	}
	sort.SliceStable(reasons, func(i, j int) bool {
		return failingReason(reasons[i].Code) && !failingReason(reasons[j].Code)
	})
	return reasons
}
