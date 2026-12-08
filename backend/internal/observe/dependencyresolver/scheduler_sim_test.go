package dependencyresolver

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// This file is a deterministic, network-free model of the GitHub REST
// request stream issued by the resolver. Every simulated HTTP request advances
// a virtual clock by a fixed latency, and phase contexts expire against that
// clock, so budgets, deadlines, and request counts are exactly reproducible.

// vclock is a manually advanced clock shared by the simulator and resolver.
type vclock struct {
	mu   sync.Mutex
	now  time.Time
	ctxs []*vctx
	// releaseBudget identifies per-candidate release contexts.
	releaseBudget time.Duration
}

func newVClock(start time.Time) *vclock { return &vclock{now: start} }

func (c *vclock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *vclock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	live := c.ctxs[:0]
	var expired []*vctx
	for _, ctx := range c.ctxs {
		if !now.Before(ctx.deadline) {
			expired = append(expired, ctx)
			continue
		}
		live = append(live, ctx)
	}
	c.ctxs = live
	c.mu.Unlock()
	for _, ctx := range expired {
		ctx.close()
	}
}

func (c *vclock) Set(t time.Time) {
	if d := t.Sub(c.Now()); d > 0 {
		c.Advance(d)
	}
}

// WithTimeout matches context.WithTimeout but expires on virtual time.
func (c *vclock) WithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx := &vctx{parent: parent, clock: c, budget: d, done: make(chan struct{})}
	c.mu.Lock()
	ctx.deadline = c.now.Add(d)
	if parentDeadline, ok := parent.Deadline(); ok && parentDeadline.Before(ctx.deadline) {
		ctx.deadline = parentDeadline
	}
	c.ctxs = append(c.ctxs, ctx)
	c.mu.Unlock()
	return ctx, func() {
		ctx.mu.Lock()
		ctx.canceled = true
		ctx.mu.Unlock()
		ctx.close()
	}
}

type vctx struct {
	parent   context.Context
	clock    *vclock
	deadline time.Time
	budget   time.Duration
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	canceled bool
}

func (c *vctx) close()                      { c.once.Do(func() { close(c.done) }) }
func (c *vctx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *vctx) Done() <-chan struct{}       { return c.done }
func (c *vctx) Value(key any) any           { return c.parent.Value(key) }
func (c *vctx) String() string              { return "vctx" }
func (c *vctx) expired() bool               { return !c.clock.Now().Before(c.deadline) }
func (c *vctx) parentErr() error            { return c.parent.Err() }
func (c *vctx) isCanceled() bool            { c.mu.Lock(); defer c.mu.Unlock(); return c.canceled }
func (c *vctx) Err() error {
	if err := c.parentErr(); err != nil {
		return err
	}
	if c.isCanceled() {
		return context.Canceled
	}
	if c.expired() {
		return context.DeadlineExceeded
	}
	return nil
}

// inRelease reports whether ctx is (derived from) a candidate release context.
func inRelease(ctx context.Context) bool {
	for {
		v, ok := ctx.(*vctx)
		if !ok {
			return false
		}
		if v.budget == v.clock.releaseBudget {
			return true
		}
		ctx = v.parent
	}
}

// simRateLimit implements the resolver's rate-limit hint contract.
type simRateLimit struct{ resume time.Time }

func (e simRateLimit) Error() string                       { return "github tracker: rate limited" }
func (e simRateLimit) RateLimitResume(time.Time) time.Time { return e.resume }

// simPR is one pull request cross-referenced from an issue timeline.
type simPR struct {
	number int
	merged bool
	open   bool
	base   string
	sha    string
}

type simIssue struct {
	number      int
	state       string
	stateReason string
	blockedBy   []int
	children    []int
	prs         []simPR
	assignees   []string
	updatedAt   time.Time
}

// simTracker implements ports.GitHubDependencyTracker against an in-memory
// GitHub model. Request accounting mirrors the REST adapter: an issue
// observation is issue GET + blocked-by page + timeline page + one GET per
// referenced pull request.
type simTracker struct {
	ports.Tracker
	mu        sync.Mutex
	clock     *vclock
	latency   time.Duration
	repo      string
	issues    map[int]*simIssue
	requests  int
	byKind    map[string]int
	fail      func(ctx context.Context, kind string, issue int) error
	slow      func(ctx context.Context, kind string, issue int) time.Duration
	onRelease func()
	released  bool
	invalid   map[string]bool
	// feedOff disables the change feed (ErrIssueChangeFeedUnsupported);
	// feedOverflow reports ErrIssueChangeFeedOverflow.
	feedOff      bool
	feedOverflow bool
	prChanges    []ports.GitHubIssueChange
	observed     map[int]int
	addCalls     map[int]int
	assignErr    func(issue int) error
}

func newSimTracker(clock *vclock, latency time.Duration) *simTracker {
	return &simTracker{clock: clock, latency: latency, repo: "acme/demo", issues: map[int]*simIssue{}, byKind: map[string]int{}, addCalls: map[int]int{}, invalid: map[string]bool{}, observed: map[int]int{}}
}

func (s *simTracker) request(ctx context.Context, kind string, issue int) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("github tracker: %s #%d: %w", kind, issue, err)
	}
	if s.onRelease != nil && !s.released && inRelease(ctx) {
		// Mutate GitHub after observation, before strict revalidation.
		s.released = true
		s.onRelease()
	}
	ports.CountTrackerRequest(ctx) // as the GitHub adapter's roundTrip does
	s.mu.Lock()
	s.requests++
	s.byKind[kind]++
	fail, slow := s.fail, s.slow
	s.mu.Unlock()
	latency := s.latency
	if slow != nil {
		if d := slow(ctx, kind, issue); d > 0 {
			latency = d
		}
	}
	s.clock.Advance(latency)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("github tracker: %s #%d: %w", kind, issue, err)
	}
	if fail != nil {
		if err := fail(ctx, kind, issue); err != nil {
			return err
		}
	}
	return nil
}

func (s *simTracker) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func (s *simTracker) ref(issue int) ports.GitHubIssueReference {
	return ports.GitHubIssueReference{Repository: s.repo, Number: issue}
}

func (s *simTracker) issue(number int) (*simIssue, error) {
	issue, ok := s.issues[number]
	if !ok {
		return nil, fmt.Errorf("github tracker: issue #%d not found", number)
	}
	return issue, nil
}

func (s *simTracker) dependencyIssue(issue *simIssue) ports.GitHubDependencyIssue {
	return ports.GitHubDependencyIssue{
		Number: issue.number, DatabaseID: int64(issue.number) * 10, Title: fmt.Sprintf("issue %d", issue.number),
		State: issue.state, StateReason: issue.stateReason, Assignees: append([]string(nil), issue.assignees...),
		UpdatedAt: issue.updatedAt,
	}
}

func (s *simTracker) ListSubIssues(ctx context.Context, _ domain.TrackerRepo, parent int) ([]ports.GitHubIssueReference, error) {
	if err := s.request(ctx, "sub_issues", parent); err != nil {
		return nil, err
	}
	issue, err := s.issue(parent)
	if err != nil {
		return nil, err
	}
	out := make([]ports.GitHubIssueReference, 0, len(issue.children))
	for _, child := range issue.children {
		out = append(out, s.ref(child))
	}
	return out, nil
}

func (s *simTracker) GetParentIssue(ctx context.Context, _ domain.TrackerRepo, number int) (*ports.GitHubIssueReference, error) {
	if err := s.request(ctx, "parent", number); err != nil {
		return nil, err
	}
	for parent, issue := range s.issues {
		for _, child := range issue.children {
			if child == number {
				ref := s.ref(parent)
				return &ref, nil
			}
		}
	}
	return nil, nil
}

func (s *simTracker) GetDependencyIssue(ctx context.Context, _ domain.TrackerRepo, number int) (ports.GitHubDependencyIssue, error) {
	if err := s.request(ctx, "issue", number); err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	issue, err := s.issue(number)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return s.dependencyIssue(issue), nil
}

func (s *simTracker) ObserveDependencyIssue(ctx context.Context, _ domain.TrackerRepo, number int, expectedBase string) (ports.GitHubDependencyObservation, error) {
	for _, kind := range []string{"issue", "blocked_by", "timeline"} {
		if err := s.request(ctx, kind, number); err != nil {
			return ports.GitHubDependencyObservation{}, err
		}
	}
	issue, err := s.issue(number)
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	s.observed[number]++
	for range issue.prs {
		if err := s.request(ctx, "pull", number); err != nil {
			return ports.GitHubDependencyObservation{}, err
		}
	}
	blockers := make([]ports.GitHubIssueReference, 0, len(issue.blockedBy))
	for _, blocker := range issue.blockedBy {
		blockers = append(blockers, s.ref(blocker))
	}
	return ports.GitHubDependencyObservation{Issue: s.dependencyIssue(issue), BlockedBy: blockers, Completion: simCompletion(issue, expectedBase)}, nil
}

// simCompletion mirrors the adapter's completionEvidence decision table.
func simCompletion(issue *simIssue, expectedBase string) ports.GitHubCompletionEvidence {
	closedCompleted := strings.EqualFold(issue.state, "closed") && (issue.stateReason == "" || strings.EqualFold(issue.stateReason, "completed"))
	switch len(issue.prs) {
	case 0:
		switch {
		case strings.EqualFold(issue.state, "open"):
			return ports.GitHubCompletionEvidence{Reason: "issue is open with no linked implementation PR"}
		case closedCompleted && issue.stateReason != "":
			return ports.GitHubCompletionEvidence{Completed: true, Reason: "issue closed as completed without a linked PR"}
		default:
			return ports.GitHubCompletionEvidence{Error: "issue has an unknown state or completion reason"}
		}
	case 1:
	default:
		return ports.GitHubCompletionEvidence{Error: "multiple pull requests claim to close this issue"}
	}
	pr := issue.prs[0]
	if pr.base != expectedBase {
		return ports.GitHubCompletionEvidence{Error: fmt.Sprintf("linked pull request targets %q, expected %q", pr.base, expectedBase), PRNumber: pr.number}
	}
	if pr.merged {
		if !validCommitSHA(pr.sha) {
			return ports.GitHubCompletionEvidence{Error: "merged linked pull request has no valid merge commit SHA", PRNumber: pr.number}
		}
		if !closedCompleted {
			return ports.GitHubCompletionEvidence{Error: "issue is currently open after its linked pull request merged; completion was invalidated or the evidence is inconsistent", PRNumber: pr.number}
		}
		return ports.GitHubCompletionEvidence{Completed: true, Reason: "linked pull request merged into expected base", PRNumber: pr.number, MergeCommitSHA: pr.sha}
	}
	if pr.open {
		return ports.GitHubCompletionEvidence{Running: true, Reason: "linked pull request is still open", PRNumber: pr.number}
	}
	return ports.GitHubCompletionEvidence{Error: "linked pull request closed without merging", PRNumber: pr.number}
}

// ListIssueChangesSince models GitHub's issue list feed: one request per page
// of 100 issues or pull requests updated at or after since.
func (s *simTracker) ListIssueChangesSince(ctx context.Context, _ domain.TrackerRepo, since time.Time) ([]ports.GitHubIssueChange, error) {
	if s.feedOff {
		return nil, ports.ErrIssueChangeFeedUnsupported
	}
	if err := s.request(ctx, "feed", 0); err != nil {
		return nil, err
	}
	if s.feedOverflow {
		return nil, ports.ErrIssueChangeFeedOverflow
	}
	var out []ports.GitHubIssueChange
	for number, issue := range s.issues {
		if !issue.updatedAt.Before(since) {
			out = append(out, ports.GitHubIssueChange{Number: number, UpdatedAt: issue.updatedAt})
		}
	}
	for _, change := range s.prChanges {
		if !change.UpdatedAt.Before(since) {
			out = append(out, change)
		}
	}
	for page := 100; page < len(out); page += 100 {
		if err := s.request(ctx, "feed", 0); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// touch records a GitHub-visible update so the change feed reports it.
func (s *simTracker) touch(number int) { s.issues[number].updatedAt = s.clock.Now() }

func (s *simTracker) DefaultBranch(ctx context.Context, _ domain.TrackerRepo) (string, error) {
	if err := s.request(ctx, "repo", 0); err != nil {
		return "", err
	}
	return "main", nil
}

func (s *simTracker) ValidateAssignee(ctx context.Context, _ domain.TrackerRepo, login string) error {
	if err := s.request(ctx, "assignee", 0); err != nil {
		return err
	}
	if s.invalid[login] {
		return fmt.Errorf("github tracker: release assignee %q is not assignable", login)
	}
	return nil
}

func (s *simTracker) AddAssignee(ctx context.Context, _ domain.TrackerRepo, number int, login string) (ports.GitHubDependencyIssue, error) {
	if err := s.request(ctx, "add_assignee", number); err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	s.mu.Lock()
	s.addCalls[number]++
	assignErr := s.assignErr
	s.mu.Unlock()
	if assignErr != nil {
		if err := assignErr(number); err != nil {
			return ports.GitHubDependencyIssue{}, err
		}
	}
	issue, err := s.issue(number)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	if !containsLogin(issue.assignees, login) {
		issue.assignees = append(issue.assignees, login)
	}
	issue.updatedAt = s.clock.Now()
	return s.dependencyIssue(issue), nil
}

func (s *simTracker) assigned() []int {
	var out []int
	for number, issue := range s.issues {
		if len(issue.assignees) > 0 {
			out = append(out, number)
		}
	}
	sort.Ints(out)
	return out
}

// simDone marks an issue closed as completed by one merged pull request.
func (s *simTracker) simDone(number int, blockedBy ...int) {
	s.issues[number] = &simIssue{
		number: number, state: "closed", stateReason: "completed", blockedBy: blockedBy,
		prs: []simPR{{number: number + 5000, merged: true, base: "main", sha: fmt.Sprintf("%040x", number)}},
	}
}

func (s *simTracker) simOpen(number int, blockedBy ...int) {
	s.issues[number] = &simIssue{number: number, state: "open", blockedBy: blockedBy}
}

// incidentRoots are the four configured PoR dependency roots.
var incidentRoots = []int{213, 341, 363, 394}

// Lane prerequisites of the three independent READY issues under root #394,
// shaped like production #410/#411/#419 (overlapping DONE closures).
var (
	incidentDoneUnder394 = []int{395, 396, 397, 398, 399, 400, 401}
	incidentReady        = []int{410, 411, 419}
)

// newIncidentSim builds the production incident baseline: four roots, 66
// children, historicalDone DONE nodes in total (45 in production), three
// independent READY lanes, and 18 BLOCKED descendants of those lanes. Every
// DONE node carries one merged pull request into main, and historical nodes
// form short per-root blocker chains as PoR's milestones do.
func newIncidentSim(clock *vclock, latency time.Duration, historicalDone int) *simTracker {
	s := newSimTracker(clock, latency)
	for _, root := range incidentRoots {
		s.issues[root] = &simIssue{number: root, state: "open"}
	}
	// Root #394: 7 DONE, 3 READY, 18 BLOCKED = 28 children.
	s.simDone(395)
	for _, number := range incidentDoneUnder394[1:] {
		s.simDone(number)
	}
	s.issues[401].blockedBy = []int{395}
	s.simOpen(410, 395, 396, 397, 398, 399, 400, 401)
	s.simOpen(411, 395, 396, 397, 398, 399, 400)
	s.simOpen(419, 396, 397, 398, 399, 400, 401)
	children394 := append(append([]int{}, incidentDoneUnder394...), incidentReady...)
	for i := 0; i < 18; i++ {
		number := 420 + i
		s.simOpen(number, incidentReady[i%len(incidentReady)])
		children394 = append(children394, number)
	}
	s.issues[394].children = children394

	// Historical, fully DONE roots: 213 gets the remainder, 341 has 14 and 363 has 7.
	sizes := map[int]int{213: historicalDone - len(incidentDoneUnder394) - 14 - 7, 341: 14, 363: 7}
	next := 1000
	for _, root := range []int{213, 341, 363} {
		previous := 0
		for i := 0; i < sizes[root]; i++ {
			// Milestone chains stay short: restart every MaxTrackerDependencyDepth
			// nodes. Request cost per node does not depend on chain shape.
			if previous == 0 || i%domain.MaxTrackerDependencyDepth == 0 {
				s.simDone(next)
			} else {
				s.simDone(next, previous)
			}
			s.issues[root].children = append(s.issues[root].children, next)
			previous = next
			next++
		}
	}
	return s
}

func incidentProject() domain.ProjectRecord {
	roots := make([]domain.TrackerDependencyRoot, 0, len(incidentRoots))
	for _, root := range incidentRoots {
		roots = append(roots, domain.TrackerDependencyRoot{Issue: root, ReleaseAssignee: "alice"})
	}
	return domain.ProjectRecord{
		ID:            "path-of-reasoning",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			DefaultBranch: "main",
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:              true,
				Assignee:             "alice",
				DependencyRoots:      roots,
				NoPRCompletionPolicy: domain.TrackerNoPRCompletionNever,
			},
		},
	}
}

// logCounter counts slog records by message for assertions.
type logCounter struct {
	mu     sync.Mutex
	counts map[string]int
	lines  []string
}

func newLogCounter() *logCounter { return &logCounter{counts: map[string]int{}} }

func (l *logCounter) Enabled(context.Context, slog.Level) bool { return true }
func (l *logCounter) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logCounter) WithGroup(string) slog.Handler            { return l }
func (l *logCounter) Handle(_ context.Context, record slog.Record) error {
	var b strings.Builder
	b.WriteString(record.Message)
	record.Attrs(func(attr slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", attr.Key, attr.Value)
		return true
	})
	l.mu.Lock()
	l.counts[record.Message]++
	l.lines = append(l.lines, b.String())
	l.mu.Unlock()
	return nil
}

func (l *logCounter) count(message string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[message]
}

type simHarness struct {
	clock    *vclock
	tracker  *simTracker
	store    *resolverFakeStore
	observer *Observer
	logs     *logCounter
}

// simLatency approximates the measured production mean of ~0.68-0.7 s per
// serial GitHub REST request (229 s for >= 337 observation requests).
const simLatency = 700 * time.Millisecond

func newSimHarness(t *testing.T, historicalDone int, cfg Config) *simHarness {
	t.Helper()
	clock := newVClock(time.Date(2026, 12, 8, 12, 27, 28, 0, time.UTC))
	tracker := newIncidentSim(clock, simLatency, historicalDone)
	store := &resolverFakeStore{projects: []domain.ProjectRecord{incidentProject()}}
	logs := newLogCounter()
	cfg.Clock = clock.Now
	cfg.Logger = slog.New(logs)
	observer := New(resolverFake{tracker: tracker}, store, cfg)
	observer.withTimeout = clock.WithTimeout
	clock.releaseBudget = observer.candidateTimeout
	return &simHarness{clock: clock, tracker: tracker, store: store, observer: observer, logs: logs}
}

type simCycle struct {
	requests int
	duration time.Duration
}

// runCycles polls on the default five-minute cadence and records the request
// count and virtual wall time of each cycle.
func (h *simHarness) runCycles(t *testing.T, cycles int) []simCycle {
	t.Helper()
	out := make([]simCycle, 0, cycles)
	for i := 0; i < cycles; i++ {
		start := h.clock.Now()
		before := h.tracker.requestCount()
		if err := h.observer.Poll(context.Background()); err != nil {
			t.Fatalf("Poll cycle %d: %v", i, err)
		}
		out = append(out, simCycle{requests: h.tracker.requestCount() - before, duration: h.clock.Now().Sub(start)})
		h.clock.Set(start.Add(DefaultTickInterval))
	}
	return out
}

func TestSimulatorReproducesProductionObservationCost(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	snapshot := newIncidentSim(newVClock(time.Time{}), 0, 45)
	children, done := 0, 0
	for _, root := range incidentRoots {
		children += len(snapshot.issues[root].children)
		for _, child := range snapshot.issues[root].children {
			if snapshot.issues[child].state == "closed" {
				done++
			}
		}
	}
	if children != 66 || done != 45 {
		t.Fatalf("fixture children=%d done=%d, want production baseline 66/45", children, done)
	}
	cycles := h.runCycles(t, 1)
	t.Logf("cycle requests=%d virtual=%s byKind=%v", cycles[0].requests, cycles[0].duration, h.tracker.byKind)
	if h.logs.count("tracker dependency resolver: root snapshot") != len(incidentRoots) {
		t.Fatalf("root snapshots = %d, want one per configured root", h.logs.count("tracker dependency resolver: root snapshot"))
	}
}

// TestIncidentReleasesEveryIndependentReadyLane is the #167 regression on the
// production baseline (66 children, 45 DONE, three independent READY lanes,
// 0.7 s/request). Before the repair the shared 240 s budget expired while
// revalidating #410 in every cycle (343 requests, 0 releases, #411/#419 never
// attempted). Now observation and release have separate budgets, so every
// lane is strictly revalidated and released in the first cycle, exactly once.
func TestIncidentReleasesEveryIndependentReadyLane(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	cycles := h.runCycles(t, 6)
	for i, cycle := range cycles {
		t.Logf("after-repair cycle %d: requests=%d virtual=%s", i, cycle.requests, cycle.duration)
	}
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want every independent READY lane %v", got, incidentReady)
	}
	for _, issue := range incidentReady {
		if calls := h.tracker.addCalls[issue]; calls != 1 {
			t.Fatalf("AddAssignee(#%d) calls = %d, want exactly one release", issue, calls)
		}
	}
	if got := h.logs.count("tracker dependency resolver: release assignment failed"); got != 0 {
		t.Fatalf("release failures = %d, want none", got)
	}
	bound := DefaultScanTimeout + DefaultMaxReleasesPerCycle*DefaultCandidateTimeout
	for i, cycle := range cycles {
		if cycle.duration >= bound {
			t.Fatalf("cycle %d virtual duration = %s, want below the %s project bound", i, cycle.duration, bound)
		}
	}
}

// TestObservationCostIsBoundedAsCompletedHistoryGrows is the scalability
// regression. Before the repair, steady-state cycles re-read all history:
// 410 / 635 / 1085 requests (4m47s / 7m24.5s / 12m39.5s simulated) at
// 45 / 90 / 180 DONE. Verified DONE observations are now served from the
// observation cache, refreshed by a constant number of rolling rechecks, so
// the steady-state cost no longer depends on completed history.
func TestObservationCostIsBoundedAsCompletedHistoryGrows(t *testing.T) {
	var baseline simCycle
	for _, done := range []int{45, 90, 180} {
		// Root retirement is exercised in frontier_test.go; disabled here so
		// this test keeps measuring the observation cache alone.
		h := newSimHarness(t, done, Config{RootRetireAfter: -1})
		cycles := h.runCycles(t, 6)
		steady := cycles[len(cycles)-1]
		t.Logf("after-repair history done=%d cold=%d requests/%s steady=%d requests/%s", done, cycles[0].requests, cycles[0].duration, steady.requests, steady.duration)
		if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
			t.Fatalf("done=%d assigned = %v, want every READY lane released", done, got)
		}
		if baseline.requests == 0 {
			baseline = steady
			continue
		}
		if steady.requests != baseline.requests {
			t.Fatalf("done=%d steady requests = %d, want history-independent %d", done, steady.requests, baseline.requests)
		}
	}
	if baseline.duration >= DefaultScanTimeout/2 {
		t.Fatalf("steady cycle = %s, want well inside the %s observation budget", baseline.duration, DefaultScanTimeout)
	}
}
