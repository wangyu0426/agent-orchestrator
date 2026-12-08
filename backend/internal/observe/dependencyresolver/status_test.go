package dependencyresolver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func (h *simHarness) status(t *testing.T) domain.TrackerDependencySchedulerStatus {
	t.Helper()
	status, ok := h.observer.TrackerDependencySchedulerStatus("path-of-reasoning")
	if !ok {
		t.Fatal("scheduler status unavailable after a poll")
	}
	return status
}

func reasonCodes(status domain.TrackerDependencySchedulerStatus) []domain.TrackerDependencySchedulerReasonCode {
	codes := make([]domain.TrackerDependencySchedulerReasonCode, 0, len(status.Reasons))
	for _, reason := range status.Reasons {
		codes = append(codes, reason.Code)
	}
	return codes
}

func hasReason(status domain.TrackerDependencySchedulerStatus, code domain.TrackerDependencySchedulerReasonCode, issue int) bool {
	for _, reason := range status.Reasons {
		if reason.Code == code && reason.Issue == issue {
			return true
		}
	}
	return false
}

func TestSchedulerStatusUnavailableBeforeStart(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	if _, ok := h.observer.TrackerDependencySchedulerStatus("path-of-reasoning"); ok {
		t.Fatal("status reported before the scheduler started")
	}
}

func TestSchedulerStatusHealthyCycleAccountsEveryRequest(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	cycles := h.runCycles(t, 2)

	status := h.status(t)
	if status.Health != domain.TrackerDependencySchedulerHealthy || len(status.Reasons) != 0 {
		t.Fatalf("health = %s %v, want healthy", status.Health, reasonCodes(status))
	}
	cycle := status.LastCycle
	if cycle == nil || cycle.Outcome != domain.TrackerDependencySchedulerCycleOK {
		t.Fatalf("last cycle = %+v, want ok", cycle)
	}
	if got := cycle.ObserveRequests + cycle.ReleaseRequests; got != int64(cycles[1].requests) {
		t.Fatalf("observe+release requests = %d, want every tracker request (%d)", got, cycles[1].requests)
	}
	if got := time.Duration(cycle.ObserveMillis+cycle.ReleaseMillis) * time.Millisecond; got != cycles[1].duration {
		t.Fatalf("phase durations = %s, want the cycle duration %s", got, cycles[1].duration)
	}
	if cycle.ObservationCache.Hits == 0 || cycle.ObservationCache.FeedStatus != feedStatusOK {
		t.Fatalf("cache stats = %+v, want a warm cache and a working feed", cycle.ObservationCache)
	}
	if len(status.Candidates) != 0 {
		t.Fatalf("candidates = %+v, want none pending after every lane was released", status.Candidates)
	}
	if status.Budgets.MaxReleasesPerCycle != DefaultMaxReleasesPerCycle || status.Budgets.CandidateTimeoutMillis != DefaultCandidateTimeout.Milliseconds() {
		t.Fatalf("budgets = %+v, want the effective defaults", status.Budgets)
	}
	if h.logs.count("tracker dependency resolver: cycle summary") != 2 {
		t.Fatalf("cycle summaries = %d, want one per cycle", h.logs.count("tracker dependency resolver: cycle summary"))
	}
}

func TestSchedulerStatusReportsIsolatedCandidateFailureAsDegraded(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.fail = failIssueInRelease(410, errors.New("github tracker: 503 upstream connect error"))
	h.runCycles(t, 1)

	status := h.status(t)
	if status.Health != domain.TrackerDependencySchedulerDegraded {
		t.Fatalf("health = %s %v, want degraded: other lanes still progress", status.Health, reasonCodes(status))
	}
	// The cold first cycle observes the whole history and is reported as
	// close to its budget; that is an accurate early warning.
	if !hasReason(status, domain.TrackerDependencySchedulerObservationNearBudget, 0) {
		t.Fatalf("reasons = %+v, want the cold observation reported near its budget", status.Reasons)
	}
	if !hasReason(status, domain.TrackerDependencySchedulerCandidateBackoff, 410) {
		t.Fatalf("reasons = %+v, want candidate_backoff for #410", status.Reasons)
	}
	if len(status.Candidates) != 1 || status.Candidates[0].Issue != 410 || status.Candidates[0].Failures != 1 || status.Candidates[0].NextAttemptAt == nil {
		t.Fatalf("candidates = %+v, want only #410 pending with its backoff", status.Candidates)
	}
	if cycle := status.LastCycle; cycle.Released != 2 || cycle.Failed != 1 || cycle.StalledCycles != 0 {
		t.Fatalf("last cycle = %+v, want 2 released, 1 failed, no stall", cycle)
	}
}

func TestSchedulerStatusFailsWhenEveryReleaseKeepsFailing(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	lanes := map[int]bool{410: true, 411: true, 419: true}
	h.tracker.fail = func(ctx context.Context, _ string, issue int) error {
		if lanes[issue] && inRelease(ctx) {
			return errors.New("github tracker: 503 upstream connect error")
		}
		return nil
	}
	h.runCycles(t, 1)
	if status := h.status(t); status.Health != domain.TrackerDependencySchedulerDegraded || !hasReason(status, domain.TrackerDependencySchedulerReleaseFailures, 0) {
		t.Fatalf("after one failed cycle: health = %s %v, want degraded release_failures", status.Health, reasonCodes(status))
	}
	h.runCycles(t, 1)
	status := h.status(t)
	if status.Health != domain.TrackerDependencySchedulerFailing || status.Reasons[0].Code != domain.TrackerDependencySchedulerReleaseStalled {
		t.Fatalf("after two failed cycles: health = %s %v, want failing release_stalled first", status.Health, reasonCodes(status))
	}

	h.tracker.fail = nil
	h.clock.Advance(DefaultCandidateBackoffMax)
	h.runCycles(t, 1)
	if status := h.status(t); status.Health != domain.TrackerDependencySchedulerHealthy {
		t.Fatalf("after recovery: health = %s %v, want healthy", status.Health, reasonCodes(status))
	}
}

func TestSchedulerStatusReportsObservationFailureAndRecovery(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.fail = func(ctx context.Context, kind string, issue int) error {
		if issue == 1003 && kind == "pull" && !inRelease(ctx) {
			return errors.New("github tracker: 503 upstream connect error")
		}
		return nil
	}
	h.runCycles(t, 1)
	status := h.status(t)
	if status.Health != domain.TrackerDependencySchedulerFailing || !hasReason(status, domain.TrackerDependencySchedulerObservationFailed, 0) {
		t.Fatalf("health = %s %v, want failing observation_failed", status.Health, reasonCodes(status))
	}
	if cycle := status.LastCycle; cycle.Outcome != domain.TrackerDependencySchedulerCycleObservationFailed || cycle.ReleaseRequests != 0 || cycle.Attempted != 0 {
		t.Fatalf("last cycle = %+v, want observation_failed with no release activity", cycle)
	}
	h.tracker.fail = nil
	h.runCycles(t, 1)
	if status := h.status(t); status.Health == domain.TrackerDependencySchedulerFailing {
		t.Fatalf("after recovery: health = %s %v, want no failing reason", status.Health, reasonCodes(status))
	}
	h.runCycles(t, 1)
	if status := h.status(t); status.Health != domain.TrackerDependencySchedulerHealthy {
		t.Fatalf("once warm: health = %s %v, want healthy", status.Health, reasonCodes(status))
	}
}

func TestSchedulerStatusReportsOverdueCycles(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 2)
	h.clock.Set(h.status(t).LastCycle.FinishedAt.Add(h.observer.overdueAfter()))
	if status := h.status(t); status.Health != domain.TrackerDependencySchedulerHealthy {
		t.Fatalf("at the threshold: health = %s %v, want healthy", status.Health, reasonCodes(status))
	}
	h.clock.Advance(time.Second)
	status := h.status(t)
	if status.Health != domain.TrackerDependencySchedulerFailing || !hasReason(status, domain.TrackerDependencySchedulerCycleOverdue, 0) {
		t.Fatalf("past the threshold: health = %s %v, want failing cycle_overdue", status.Health, reasonCodes(status))
	}
}

func TestSchedulerStatusReportsRateLimitWithoutOverdue(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	resume := h.clock.Now().Add(time.Hour)
	h.tracker.fail = func(ctx context.Context, _ string, issue int) error {
		if issue == 410 && inRelease(ctx) {
			return simRateLimit{resume: resume}
		}
		return nil
	}
	h.runCycles(t, 1)
	h.clock.Advance(h.observer.overdueAfter() + time.Minute)
	status := h.status(t)
	if status.Health != domain.TrackerDependencySchedulerDegraded || !hasReason(status, domain.TrackerDependencySchedulerRateLimited, 0) || hasReason(status, domain.TrackerDependencySchedulerCycleOverdue, 0) {
		t.Fatalf("health = %s %v, want degraded provider_rate_limited and not overdue", status.Health, reasonCodes(status))
	}
	if status.ProviderBackoffUntil == nil || !status.ProviderBackoffUntil.Equal(resume) {
		t.Fatalf("provider backoff = %v, want %s", status.ProviderBackoffUntil, resume)
	}
}

func TestSchedulerHealthThresholds(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	o := New(nil, nil, Config{Clock: func() time.Time { return now }})
	o.markStarted(now.Add(-time.Minute))
	tests := []struct {
		name   string
		status projectStatus
		want   domain.TrackerDependencySchedulerReasonCode
		health domain.TrackerDependencySchedulerHealth
	}{
		{
			name: "observation near budget",
			status: projectStatus{lastCycle: &domain.TrackerDependencySchedulerCycle{
				FinishedAt: now, Outcome: domain.TrackerDependencySchedulerCycleOK, ObserveMillis: (DefaultScanTimeout * 4 / 5).Milliseconds(),
			}},
			want: domain.TrackerDependencySchedulerObservationNearBudget, health: domain.TrackerDependencySchedulerDegraded,
		},
		{
			name: "change feed failed",
			status: projectStatus{lastCycle: &domain.TrackerDependencySchedulerCycle{
				FinishedAt: now, Outcome: domain.TrackerDependencySchedulerCycleOK,
				ObservationCache: domain.TrackerDependencySchedulerCacheStats{FeedStatus: feedStatusFailed},
			}},
			want: domain.TrackerDependencySchedulerChangeFeedFailed, health: domain.TrackerDependencySchedulerDegraded,
		},
		{
			name: "ready issue waiting several cycles",
			status: projectStatus{
				lastCycle:  &domain.TrackerDependencySchedulerCycle{FinishedAt: now, Outcome: domain.TrackerDependencySchedulerCycleOK},
				candidates: []domain.TrackerDependencySchedulerCandidate{{Issue: 474, Root: 394, ReadySince: now.Add(-readyWaitingCycles*DefaultTickInterval - time.Second)}},
			},
			want: domain.TrackerDependencySchedulerReadyWaiting, health: domain.TrackerDependencySchedulerDegraded,
		},
		{
			name: "root suppressed",
			status: projectStatus{
				lastCycle:  &domain.TrackerDependencySchedulerCycle{FinishedAt: now, Outcome: domain.TrackerDependencySchedulerCycleOK},
				suppressed: []domain.TrackerDependencySchedulerRootBackoff{{Root: 394, Until: now.Add(time.Minute)}},
			},
			want: domain.TrackerDependencySchedulerRootSuppressed, health: domain.TrackerDependencySchedulerDegraded,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := tt.status
			o.statusMu.Lock()
			o.status["demo"] = &status
			o.statusMu.Unlock()
			got, _ := o.TrackerDependencySchedulerStatus("demo")
			if got.Health != tt.health || len(got.Reasons) != 1 || got.Reasons[0].Code != tt.want {
				t.Fatalf("health = %s %+v, want %s [%s]", got.Health, got.Reasons, tt.health, tt.want)
			}
		})
	}
}

func TestSchedulerStatusIsSafeToReadDuringPoll(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.observer.markStarted(h.clock.Now())
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = h.observer.TrackerDependencySchedulerStatus("path-of-reasoning")
			}
		}
	}()
	h.runCycles(t, 3)
	close(stop)
	wg.Wait()
}

var validFeedStatuses = []string{feedStatusOK, feedStatusUnavailable, feedStatusFailed, feedStatusOverflow, feedStatusSkipped}

func TestFailedCyclesReportAValidFeedStatus(t *testing.T) {
	tests := []struct {
		name string
		// fail returns the injected observation failure.
		fail func(ctx context.Context, kind string, issue int) error
		warm int
		want string
	}{
		{
			name: "root read fails before the cache is consulted",
			fail: func(ctx context.Context, kind string, issue int) error {
				if kind == "issue" && issue == 394 {
					return errors.New("github tracker: 503 upstream connect error")
				}
				return nil
			},
			want: feedStatusSkipped,
		},
		{
			name: "node read fails after a warm cache and a working feed",
			warm: 2,
			fail: func(ctx context.Context, kind string, issue int) error {
				if kind == "issue" && issue == 410 && !inRelease(ctx) {
					return errors.New("github tracker: 503 upstream connect error")
				}
				return nil
			},
			want: feedStatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSimHarness(t, 45, Config{})
			if tt.warm > 0 {
				h.runCycles(t, tt.warm)
			}
			h.tracker.fail = tt.fail
			h.clock.Advance(DefaultTickInterval)
			h.runCycles(t, 1)
			status := h.status(t)
			cycle := status.LastCycle
			if cycle == nil || cycle.Outcome != domain.TrackerDependencySchedulerCycleObservationFailed {
				t.Fatalf("last cycle = %+v, want observation_failed", cycle)
			}
			if !slices.Contains(validFeedStatuses, cycle.ObservationCache.FeedStatus) || cycle.ObservationCache.FeedStatus != tt.want {
				t.Fatalf("feedStatus = %q, want %q (one of %v)", cycle.ObservationCache.FeedStatus, tt.want, validFeedStatuses)
			}
		})
	}
}

// rootFencedStore reports one configured root as fenced for graph publication.
type rootFencedStore struct {
	*resolverFakeStore
	root int
}

func (s rootFencedStore) IsTrackerDependencyGraphRootFenced(_ context.Context, _ string, root int, _ string) (bool, error) {
	return root == s.root, nil
}

type failingSnapshotStore struct{ *resolverFakeStore }

func (failingSnapshotStore) SaveTrackerDependencyGraphSnapshot(context.Context, string, domain.TrackerDependencyGraphSnapshot) error {
	return errors.New("database is locked")
}

func TestPartialCycleIsNotReportedAsOK(t *testing.T) {
	tests := []struct {
		name  string
		store func(h *simHarness) Store
		want  string
	}{
		{"fenced root withholds the snapshot", func(h *simHarness) Store { return rootFencedStore{h.store, 213} }, "fenced"},
		{"snapshot persistence fails", func(h *simHarness) Store { return failingSnapshotStore{h.store} }, "database is locked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSimHarness(t, 45, Config{})
			h.observer.store = tt.store(h)
			h.runCycles(t, 1)

			status := h.status(t)
			cycle := status.LastCycle
			if cycle.Outcome != domain.TrackerDependencySchedulerCyclePartial || !strings.Contains(cycle.Error, tt.want) {
				t.Fatalf("last cycle = %s %q, want partial mentioning %q instead of ok", cycle.Outcome, cycle.Error, tt.want)
			}
			if cycle.Released == 0 {
				t.Fatalf("last cycle = %+v, want the independent roots' lanes released despite the missing snapshot", cycle)
			}
			if status.Health != domain.TrackerDependencySchedulerDegraded || !hasReason(status, domain.TrackerDependencySchedulerSnapshotIncomplete, 0) {
				t.Fatalf("health = %s %v, want degraded snapshot_incomplete (releases still progress)", status.Health, reasonCodes(status))
			}
			// The graph API must agree: the scan is recorded as failed, so the
			// last snapshot is reported stale rather than fresh.
			if observation := h.store.observations["path-of-reasoning"]; observation.LastScanError == "" {
				t.Fatalf("graph observation = %+v, want the failed scan recorded for freshness", observation)
			}
			if !slices.Contains(validFeedStatuses, cycle.ObservationCache.FeedStatus) {
				t.Fatalf("feedStatus = %q, want one of %v", cycle.ObservationCache.FeedStatus, validFeedStatuses)
			}
		})
	}
}
