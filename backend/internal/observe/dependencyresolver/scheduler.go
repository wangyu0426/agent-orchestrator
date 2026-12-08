package dependencyresolver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Scheduler defaults. These are the single source of truth for the
// resolver's budgets, fairness and retry policy; Config fields override them
// and zero values fall back here.
//
// Budget scopes (per project, per cycle):
//
//   - Observe phase: one ScanTimeout context covers default-branch lookup,
//     configured-root reads, release-assignee validation, the change feed, the
//     sub-issue walk, node observation, and publication-fence reads. A failed
//     or expired observation fails the whole project closed: no snapshot is
//     published and nothing is released.
//   - Release phase: begins only after observation completes and is never
//     charged to the observation budget. At most MaxReleasesPerCycle candidates
//     are attempted; each gets its own CandidateTimeout context that covers the
//     publication gate, strict revalidation of the candidate's prerequisite
//     closure, and the additive assignment.
//
// Worst-case project cycle: ScanTimeout + MaxReleasesPerCycle*CandidateTimeout
// (4m + 3*60s = 7m with defaults). Cycles never overlap: Poll is single-flight
// (pollMu.TryLock) and runs on one poll goroutine whose ticker drops ticks
// while a cycle is in progress.
const (
	// DefaultTickInterval is the default cadence for periodic dependency scans.
	DefaultTickInterval = 5 * time.Minute
	// DefaultScanTimeout bounds one project's observation phase.
	DefaultScanTimeout = 4 * time.Minute
	// DefaultCandidateTimeout bounds one candidate's revalidation and assignment.
	DefaultCandidateTimeout = 60 * time.Second
	// DefaultMaxReleasesPerCycle bounds release attempts per project per cycle.
	DefaultMaxReleasesPerCycle = 3
	// DefaultCandidateBackoffInitial is the first retry delay after a
	// candidate-scoped release failure; it doubles per consecutive failure.
	DefaultCandidateBackoffInitial = time.Minute
	// DefaultCandidateBackoffMax caps the candidate retry delay.
	DefaultCandidateBackoffMax = 15 * time.Minute
	// DefaultRollingRechecks is how many cached DONE observations are fully
	// re-observed per project per cycle.
	DefaultRollingRechecks = 5
	// DefaultFailureBackoff suppresses a root's releases after a root-scoped
	// failure (assignment write rejected or release assignee not assignable).
	DefaultFailureBackoff = time.Minute
	// DefaultRateLimitBackoff is used when GitHub rate-limits a request
	// without a usable reset hint.
	DefaultRateLimitBackoff = 5 * time.Minute
)

// candidateState is the scheduler's memory of one READY issue. It drives
// fairness (least-recently-attempted first) and candidate-scoped backoff, and
// is reported through scheduler status.
type candidateState struct {
	root          int
	readySince    time.Time
	failures      int
	lastAttemptAt time.Time
	nextAttemptAt time.Time
	lastError     string
	lastOutcome   string
}

// releaseCandidate is one READY, unassigned, singly-owned child eligible for
// a release attempt this cycle.
type releaseCandidate struct {
	root     int
	issue    int
	body     string
	assignee string
}

// releaseWriteError marks a failure of the GitHub assignment write itself.
// Write failures (permission, validation, unconfirmed assignee) are
// root-scoped because they are likely to affect every candidate of the root.
type releaseWriteError struct{ err error }

func (e *releaseWriteError) Error() string { return e.err.Error() }
func (e *releaseWriteError) Unwrap() error { return e.err }

// rateLimitHint is implemented by tracker rate-limit errors. Matching the
// behavior keeps this package independent of adapter types.
type rateLimitHint interface {
	RateLimitResume(now time.Time) time.Time
}

// rateLimitResume reports whether err is a provider rate limit and when the
// provider may be used again.
func rateLimitResume(err error, now time.Time) (time.Time, bool) {
	var hint rateLimitHint
	if !errors.As(err, &hint) {
		return time.Time{}, false
	}
	resume := hint.RateLimitResume(now)
	if !resume.After(now) {
		resume = now.Add(DefaultRateLimitBackoff)
	}
	return resume, true
}

// noteRateLimit records a provider-wide backoff when err is a rate limit.
func (o *Observer) noteRateLimit(err error, now time.Time) bool {
	resume, limited := rateLimitResume(err, now)
	if !limited {
		return false
	}
	o.setProviderBackoff(resume)
	o.logger.Warn("tracker dependency resolver: GitHub rate limited; pausing dependency reconciliation", "until", o.providerBackoffUntil, "err", err)
	return true
}

// candidateMemo deduplicates GitHub reads within ONE candidate's strict
// revalidation.
//
// Freshness: a memo is created for each release attempt and discarded when it
// ends, so every prerequisite, blocker and sub-issue parent consulted for a
// candidate is read from GitHub during that candidate's own attempt. Nothing is
// shared between candidates: a prerequisite that one candidate's revalidation
// saw as DONE is read again for the next candidate, because GitHub may have
// changed between the two attempts (including as a side effect of the previous
// assignment). The memo only collapses repeated reads inside one attempt, such
// as a prerequisite reachable through two blockers. It is never consulted by
// observation, intake, or a later cycle, and failed reads are never memoized.
type candidateMemo struct {
	byIssue map[int]ports.GitHubDependencyObservation
	parents map[int]*ports.GitHubIssueReference
}

func newCandidateMemo() *candidateMemo {
	return &candidateMemo{byIssue: make(map[int]ports.GitHubDependencyObservation), parents: make(map[int]*ports.GitHubIssueReference)}
}

// parentReader is the optional capability used to verify root membership
// from GitHub at release time. Without it releases fail closed.
type parentReader interface {
	GetParentIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (*ports.GitHubIssueReference, error)
}

// maxMembershipChain bounds the fresh parent walk: a candidate sits at most
// MaxTrackerDependencyDepth levels below its root, and the walk continues
// above that root to detect a configured root nested under another one.
const maxMembershipChain = 2*domain.MaxTrackerDependencyDepth + 1

// verifyMembership re-reads the candidate's sub-issue parent chain from
// GitHub and confirms it is still in exactly one configured root's tree, the
// root it was observed under. Observation may use cached child lists of
// completed parents, so membership is never taken from the snapshot alone.
// A non-empty reason means the candidate must not be released.
func (m *candidateMemo) verifyMembership(ctx context.Context, dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, candidate, root int, configured map[int]bool) (string, error) {
	reader, ok := dependencies.(parentReader)
	if !ok {
		return "root membership cannot be verified: GitHub sub-issue parent reads are unavailable", nil
	}
	var roots []int
	current := candidate
	for steps := 0; ; steps++ {
		if steps >= maxMembershipChain {
			return fmt.Sprintf("sub-issue parent chain exceeds %d levels", maxMembershipChain), nil
		}
		parent, cached := m.parents[current]
		if !cached {
			var err error
			parent, err = reader.GetParentIssue(ctx, repo, current)
			if err != nil {
				return "", fmt.Errorf("read sub-issue parent of #%d: %w", current, err)
			}
			m.parents[current] = parent
		}
		if parent == nil {
			break
		}
		if parent.Number <= 0 || !sameRepo(parent.Repository, repo.Native) {
			return fmt.Sprintf("issue #%d has an unsupported parent %s#%d", current, parent.Repository, parent.Number), nil
		}
		if parent.Number == candidate {
			return fmt.Sprintf("sub-issue parent chain of #%d is cyclic", candidate), nil
		}
		if configured[parent.Number] {
			roots = append(roots, parent.Number)
		}
		current = parent.Number
	}
	switch {
	case len(roots) == 0:
		return fmt.Sprintf("root membership changed: issue is no longer under configured root #%d", root), nil
	case len(roots) > 1:
		return "issue belongs to more than one configured root", nil
	case roots[0] != root:
		return fmt.Sprintf("root membership changed: issue moved from configured root #%d to #%d", root, roots[0]), nil
	}
	return "", nil
}

// releaseObserver returns the strict revalidation reader for one candidate.
func (m *candidateMemo) releaseObserver(dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, expectedBase string, candidate int) observeFunc {
	return func(ctx context.Context, issue int) (ports.GitHubDependencyObservation, error) {
		if issue != candidate {
			if observation, ok := m.byIssue[issue]; ok {
				return observation, nil
			}
		}
		observation, err := dependencies.ObserveDependencyIssue(ctx, repo, issue, expectedBase)
		if err != nil {
			return ports.GitHubDependencyObservation{}, err
		}
		m.byIssue[issue] = observation
		return observation, nil
	}
}

func (m *candidateMemo) evict(issue int) { delete(m.byIssue, issue) }

// trackReady records READY candidates for fairness and status, and forgets
// candidates of this project that are no longer READY.
func (o *Observer) trackReady(project string, ready map[int]int, now time.Time) {
	prefix := project + "#"
	for key := range o.candidates {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		issue := 0
		if _, err := fmt.Sscanf(strings.TrimPrefix(key, prefix), "%d", &issue); err != nil || ready[issue] == 0 {
			delete(o.candidates, key)
		}
	}
	for issue, root := range ready {
		key := rootKey(project, issue)
		state := o.candidates[key]
		if state == nil {
			state = &candidateState{readySince: now}
			o.candidates[key] = state
		}
		state.root = root
	}
}

func (o *Observer) candidateState(project string, issue int) *candidateState {
	key := rootKey(project, issue)
	state := o.candidates[key]
	if state == nil {
		state = &candidateState{}
		o.candidates[key] = state
	}
	return state
}

// orderCandidates applies deterministic fairness: candidates in backoff are
// skipped; the rest run least-recently-attempted first, then by issue number.
func (o *Observer) orderCandidates(project string, candidates []releaseCandidate, now time.Time) (eligible []releaseCandidate, deferred int) {
	for _, candidate := range candidates {
		state := o.candidateState(project, candidate.issue)
		if now.Before(state.nextAttemptAt) {
			deferred++
			continue
		}
		eligible = append(eligible, candidate)
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		left := o.candidateState(project, eligible[i].issue).lastAttemptAt
		right := o.candidateState(project, eligible[j].issue).lastAttemptAt
		if !left.Equal(right) {
			return left.Before(right)
		}
		return eligible[i].issue < eligible[j].issue
	})
	return eligible, deferred
}

func (o *Observer) candidateBackoff(failures int) time.Duration {
	delay := o.candidateBackoffInitial
	for i := 1; i < failures && delay < o.candidateBackoffMax; i++ {
		delay *= 2
	}
	if delay > o.candidateBackoffMax {
		delay = o.candidateBackoffMax
	}
	return delay
}

// releaseInputs is the observation-phase output the release phase consumes.
type releaseInputs struct {
	project      domain.ProjectRecord
	repo         domain.TrackerRepo
	dependencies ports.GitHubDependencyTracker
	expectedBase string
	cfg          domain.TrackerIntakeConfig
	active       map[string]bool
	snapshotID   string
	snapshots    []rootSnapshot
	owners       map[int][]rootSnapshot
	rootIDs      map[int]bool
	suppressed   map[int]bool
}

// releasePhaseResult summarizes one project's release phase.
type releasePhaseResult struct {
	ready, attempted, released, failed, deferred int
	// fresh holds this phase's strict GitHub reads for cache write-through.
	fresh map[int]ports.GitHubDependencyObservation
}

// releasePhase attempts bounded, fair, strictly revalidated releases. A
// candidate-scoped failure backs off only that candidate; a write failure
// stops its root; a rate limit stops the phase and pauses the provider.
func (o *Observer) releasePhase(ctx context.Context, in releaseInputs, now time.Time) (releasePhaseResult, error) {
	var result releasePhaseResult
	ready := make(map[int]int)
	var candidates []releaseCandidate
	for _, snapshot := range in.snapshots {
		rootCfg := rootConfig(in.cfg.DependencyRoots, snapshot.root)
		for _, issue := range sortedIssueNumbers(snapshot.children) {
			if in.rootIDs[issue] || len(in.owners[issue]) != 1 {
				continue
			}
			classification := classify(issue, in.repo.Native, in.cfg.NoPRCompletionPolicy, snapshot.graph, in.active, map[int]bool{}, map[int]Result{})
			if classification.State != StateReady {
				continue
			}
			observed := snapshot.graph[issue].Issue
			if len(observed.Assignees) == 0 {
				// Pending READY: unassigned and awaiting release.
				ready[issue] = snapshot.root
			}
			if in.suppressed[snapshot.root] {
				continue
			}
			if len(observed.Assignees) > 0 {
				// Either outcome is a no-op for release, so the observed
				// assignees are sufficient to skip without a strict recheck.
				if containsLogin(observed.Assignees, rootCfg.ReleaseAssignee) {
					o.logger.Info("tracker dependency resolver: release already assigned", "project", in.project.ID, "issue", issue, "assignee", rootCfg.ReleaseAssignee, "snapshot", in.snapshotID)
				} else {
					reason := fmt.Sprintf("ownership conflict: issue is already assigned to %s; release assignee %s was not added", strings.Join(observed.Assignees, ", "), rootCfg.ReleaseAssignee)
					o.logIssueResolution(in.project.ID, in.snapshotID, 0, issue, Result{State: StateError, Reason: reason})
				}
				continue
			}
			candidates = append(candidates, releaseCandidate{root: snapshot.root, issue: issue, body: observed.Body, assignee: rootCfg.ReleaseAssignee})
		}
	}
	result.ready = len(ready)
	o.trackReady(in.project.ID, ready, now)
	eligible, deferred := o.orderCandidates(in.project.ID, candidates, now)
	result.deferred = deferred

	fence, hasFence := o.store.(interface {
		IsTrackerDependencyGraphIssueFenced(context.Context, string, int, string) (bool, error)
	})
	result.fresh = make(map[int]ports.GitHubDependencyObservation)
	stoppedRoots := make(map[int]bool)
	for _, candidate := range eligible {
		if result.attempted >= o.maxReleases {
			result.deferred++
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if stoppedRoots[candidate.root] {
			result.deferred++
			continue
		}
		if hasFence {
			fenced, err := fence.IsTrackerDependencyGraphIssueFenced(ctx, in.project.ID, candidate.issue, candidate.body)
			if err != nil {
				return result, fmt.Errorf("issue #%d publication fence unavailable: %w", candidate.issue, err)
			}
			if fenced {
				o.logger.Info("tracker dependency resolver: issue fenced during graph publication", "project", in.project.ID, "issue", candidate.issue)
				continue
			}
		}
		result.attempted++
		attemptAt := o.clock().UTC()
		state := o.candidateState(in.project.ID, candidate.issue)
		state.lastAttemptAt = attemptAt
		candidateCtx, cancel := o.withTimeout(ctx, o.candidateTimeout)
		memo := newCandidateMemo()
		outcome, err := o.release(candidateCtx, in.project, in.repo, in.dependencies, memo, in.expectedBase, candidate, in.rootIDs, in.cfg.NoPRCompletionPolicy, in.active, in.snapshotID)
		cancel()
		// Each attempt's fresh reads refresh the observation cache. Later
		// attempts never read them back.
		maps.Copy(result.fresh, memo.byIssue)
		if err == nil {
			state.failures = 0
			state.nextAttemptAt = time.Time{}
			state.lastError = ""
			state.lastOutcome = outcome
			if outcome == releaseOutcomeReleased {
				result.released++
			}
			continue
		}
		result.failed++
		state.lastError = safeScanError(err)
		state.lastOutcome = releaseOutcomeFailed
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if o.noteRateLimit(err, attemptAt) {
			o.logger.Error("tracker dependency resolver: release assignment failed", "project", in.project.ID, "root", candidate.root, "issue", candidate.issue, "assignee", candidate.assignee, "scope", "provider", "err", err)
			break
		}
		var writeErr *releaseWriteError
		if errors.As(err, &writeErr) {
			stoppedRoots[candidate.root] = true
			o.backoffUntil[rootKey(in.project.ID, candidate.root)] = attemptAt.Add(o.failureBackoff)
			o.logger.Error("tracker dependency resolver: release assignment failed", "project", in.project.ID, "root", candidate.root, "issue", candidate.issue, "assignee", candidate.assignee, "scope", "root", "err", err)
			continue
		}
		state.failures++
		state.nextAttemptAt = attemptAt.Add(o.candidateBackoff(state.failures))
		o.logger.Error("tracker dependency resolver: release assignment failed", "project", in.project.ID, "root", candidate.root, "issue", candidate.issue, "assignee", candidate.assignee, "scope", "candidate", "failures", state.failures, "retryAt", state.nextAttemptAt, "err", err)
	}
	return result, nil
}

const (
	releaseOutcomeReleased        = "released"
	releaseOutcomeAlreadyAssigned = "already_assigned"
	releaseOutcomeNotReady        = "not_ready"
	releaseOutcomeConflict        = "ownership_conflict"
	releaseOutcomeFenced          = "fenced"
	releaseOutcomeFailed          = "failed"
)
