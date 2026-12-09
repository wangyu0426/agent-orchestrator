package dependencyresolver

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// failIssueInRelease fails every release-phase read of one issue.
func failIssueInRelease(issue int, err error) func(context.Context, string, int) error {
	return func(ctx context.Context, _ string, got int) error {
		if got == issue && inRelease(ctx) {
			return err
		}
		return nil
	}
}

func TestFailingFirstCandidateDoesNotStarveIndependentLanes(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.fail = failIssueInRelease(410, errors.New("github tracker: 503 upstream connect error"))

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, []int{411, 419}) {
		t.Fatalf("assigned after first cycle = %v, want independent lanes #411 and #419 despite #410 failing", got)
	}
	state := h.observer.candidates[rootKey("path-of-reasoning", 410)]
	if state == nil || state.failures != 1 || state.nextAttemptAt.Sub(state.lastAttemptAt) != DefaultCandidateBackoffInitial {
		t.Fatalf("#410 state = %+v, want one failure with the 1m minimum backoff", state)
	}

	// The 1m backoff has expired by the next 5m tick; failures keep doubling
	// to the 15m cap and #410 is only retried when its backoff expires.
	h.runCycles(t, 7)
	if state.failures < 4 || state.nextAttemptAt.Sub(state.lastAttemptAt) > DefaultCandidateBackoffMax {
		t.Fatalf("#410 state = %+v, want growing backoff capped at %s", state, DefaultCandidateBackoffMax)
	}
	if got := h.logs.count("tracker dependency resolver: release assignment failed"); got >= 8 {
		t.Fatalf("failures over 8 cycles = %d, want backoff to skip some cycles", got)
	}

	h.tracker.fail = nil
	h.clock.Advance(DefaultCandidateBackoffMax)
	h.runCycles(t, 3)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned after recovery = %v, want %v", got, incidentReady)
	}
	for _, issue := range incidentReady {
		if calls := h.tracker.addCalls[issue]; calls != 1 {
			t.Fatalf("AddAssignee(#%d) calls = %d, want no duplicate release", issue, calls)
		}
	}
	if _, ok := h.observer.candidates[rootKey("path-of-reasoning", 410)]; ok {
		t.Fatal("#410 candidate state retained after release; want it forgotten once no longer an unassigned READY issue")
	}
}

func TestSlowFirstCandidateTimesOutWithoutStarvingIndependentLanes(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.slow = func(ctx context.Context, _ string, issue int) time.Duration {
		if issue == 410 && inRelease(ctx) {
			return 25 * time.Second
		}
		return 0
	}

	cycles := h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, []int{411, 419}) {
		t.Fatalf("assigned = %v, want #411 and #419 after #410 exhausts only its own budget", got)
	}
	if h.tracker.addCalls[410] != 0 {
		t.Fatal("#410 was assigned after its revalidation budget expired")
	}
	bound := DefaultScanTimeout + DefaultMaxReleasesPerCycle*DefaultCandidateTimeout
	if cycles[0].duration >= bound {
		t.Fatalf("cycle duration = %s, want below %s", cycles[0].duration, bound)
	}
	found := false
	for _, line := range h.logs.lines {
		if strings.HasPrefix(line, "tracker dependency resolver: release assignment failed") && strings.Contains(line, "issue=410") && strings.Contains(line, "scope=candidate") && strings.Contains(line, context.DeadlineExceeded.Error()) {
			found = true
		}
	}
	if !found {
		t.Fatalf("logs = %v, want a candidate-scoped deadline failure for #410", h.logs.lines)
	}
}

func TestReleaseCapRotatesCandidatesFairly(t *testing.T) {
	h := newSimHarness(t, 45, Config{MaxReleasesPerCycle: 1})
	h.tracker.fail = failIssueInRelease(410, errors.New("github tracker: 502 bad gateway"))

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); len(got) != 0 {
		t.Fatalf("assigned = %v, want the cap to spend the only slot on #410", got)
	}
	h.runCycles(t, 2)
	if got := h.tracker.assigned(); !equalInts(got, []int{411, 419}) {
		t.Fatalf("assigned = %v, want never-attempted lanes to run before #410 retries", got)
	}
}

func TestRootWriteFailureStopsOnlyThatRootAndOtherLanesRunNextCycle(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.assignErr = func(issue int) error {
		if issue == 410 {
			return errors.New("github tracker: assignment denied")
		}
		return nil
	}

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); len(got) != 0 || h.tracker.addCalls[410] != 1 {
		t.Fatalf("assigned=%v addCalls=%v, want a write failure to stop root #394 for this cycle", got, h.tracker.addCalls)
	}
	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, []int{411, 419}) {
		t.Fatalf("assigned = %v, want unattempted lanes first once the root backoff expires", got)
	}
}

func TestRootAssigneeValidationFailureIsolatesOnlyThatRoot(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	validations := 0
	h.tracker.fail = func(_ context.Context, kind string, _ int) error {
		if kind != "assignee" {
			return nil
		}
		validations++
		if validations == 1 { // roots are validated in configured order: #213 first
			return errors.New("github tracker: release assignee is not assignable")
		}
		return nil
	}

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want root #394 to release while root #213 is suppressed", got)
	}
	if until := h.observer.backoffUntil[rootKey("path-of-reasoning", 213)]; until.IsZero() {
		t.Fatal("root #213 not placed in release backoff after assignee validation failed")
	}
	if observation := h.store.observations["path-of-reasoning"]; observation.Snapshot == nil || observation.LastScanError != "" {
		t.Fatalf("observation = %+v, want a complete snapshot without a scan failure", observation)
	}
}

func TestRootInBackoffDoesNotSkipOtherRootsOrSnapshot(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.observer.backoffUntil[rootKey("path-of-reasoning", 213)] = h.clock.Now().Add(time.Hour)

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want other roots to release while #213 is in backoff", got)
	}
	if observation := h.store.observations["path-of-reasoning"]; observation.Snapshot == nil {
		t.Fatal("snapshot not persisted while one root was in backoff")
	}
}

func TestRootBackoffSuppressesThatRootsReleases(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.observer.backoffUntil[rootKey("path-of-reasoning", 394)] = h.clock.Now().Add(time.Hour)

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); len(got) != 0 {
		t.Fatalf("assigned = %v, want no releases from a root in failure backoff", got)
	}
}

func TestProjectObservationFailureDoesNotBlockOtherProjects(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	broken := incidentProject()
	broken.ID = "broken"
	broken.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 9999, ReleaseAssignee: "alice"}}
	h.store.projects = []domain.ProjectRecord{broken, incidentProject()}

	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want the healthy project to release despite the broken one", got)
	}
	if observation := h.store.observations["broken"]; observation.LastScanError == "" {
		t.Fatalf("broken project observation = %+v, want a recorded scan failure", observation)
	}
}

func TestTransientObservationFailureFailsProjectClosedAndRecovers(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.fail = func(ctx context.Context, kind string, issue int) error {
		if issue == 1003 && kind == "pull" && !inRelease(ctx) {
			return errors.New("github tracker: 503 upstream connect error")
		}
		return nil
	}
	h.runCycles(t, 1)
	if got := h.tracker.assigned(); len(got) != 0 {
		t.Fatalf("assigned = %v, want an incomplete observation to fail closed", got)
	}
	h.tracker.fail = nil
	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned after recovery = %v, want %v", got, incidentReady)
	}
}

func TestRateLimitPausesProviderUntilReset(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	resume := h.clock.Now().Add(12 * time.Minute)
	h.tracker.fail = func(ctx context.Context, _ string, issue int) error {
		if issue == 410 && inRelease(ctx) {
			return simRateLimit{resume: resume}
		}
		return nil
	}

	h.runCycles(t, 1)
	if got := h.tracker.addCalls; len(got) != 0 {
		t.Fatalf("addCalls = %v, want the release phase to stop at the rate limit", got)
	}
	if !h.observer.providerBackoffUntil.Equal(resume) {
		t.Fatalf("provider backoff = %s, want GitHub's reset %s", h.observer.providerBackoffUntil, resume)
	}
	before := h.tracker.requestCount()
	h.runCycles(t, 2)
	if h.tracker.requestCount() != before {
		t.Fatalf("requests during rate-limit backoff = %d, want none", h.tracker.requestCount()-before)
	}
	h.tracker.fail = nil
	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned after reset = %v, want %v", got, incidentReady)
	}
}

func TestCancellationDuringRevalidationNeverAssigns(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	h.tracker.onRelease = cancel
	if err := h.observer.Poll(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Poll: %v", err)
	}
	if len(h.tracker.addCalls) != 0 {
		t.Fatalf("addCalls = %v, want no assignment after cancellation", h.tracker.addCalls)
	}
}

func TestPollIsSingleFlight(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.observer.pollMu.Lock()
	if err := h.observer.Poll(context.Background()); err != nil {
		t.Fatalf("overlapping Poll: %v", err)
	}
	h.observer.pollMu.Unlock()
	if h.tracker.requestCount() != 0 {
		t.Fatalf("overlapping Poll issued %d requests, want none", h.tracker.requestCount())
	}
}

// TestStrictRevalidationRejectsChangesAfterObservation mutates GitHub after
// the observation snapshot classified the lanes READY and before strict
// release revalidation. Every change must be caught by the fresh recheck.
func TestStrictRevalidationRejectsChangesAfterObservation(t *testing.T) {
	tests := []struct {
		name   string
		policy domain.TrackerNoPRCompletionPolicy
		mutate func(*simTracker)
		want   []int
	}{
		{name: "prerequisite reopened", mutate: func(s *simTracker) { s.issues[397].state = "open"; s.issues[397].stateReason = "reopened" }, want: nil},
		{name: "blocker edge added", mutate: func(s *simTracker) { s.simOpen(999); s.issues[410].blockedBy = append(s.issues[410].blockedBy, 999) }, want: nil}, // an unapproved manifest edit stops the whole root
		{name: "linked PR closed without merge", mutate: func(s *simTracker) { s.issues[401].prs[0].merged = false }, want: []int{411}},
		{name: "linked PR targets wrong base", mutate: func(s *simTracker) { s.issues[398].prs[0].base = "develop" }, want: nil},
		{name: "merge commit evidence missing", mutate: func(s *simTracker) { s.issues[399].prs[0].sha = "" }, want: nil},
		{name: "second PR claims closure", mutate: func(s *simTracker) {
			s.issues[396].prs = append(s.issues[396].prs, simPR{number: 9396, merged: true, base: "main", sha: strings.Repeat("c", 40)})
		}, want: nil},
		{name: "no-PR completion under never policy", policy: domain.TrackerNoPRCompletionNever, mutate: func(s *simTracker) { s.issues[400].prs = nil }, want: nil},
		{name: "no-PR completion under closed-completed policy", policy: domain.TrackerNoPRCompletionClosedCompleted, mutate: func(s *simTracker) { s.issues[400].prs = nil }, want: incidentReady},
		{name: "candidate assigned to someone else", mutate: func(s *simTracker) { s.issues[411].assignees = []string{"bob"} }, want: []int{410, 419}},
		{name: "candidate removed from its root", mutate: func(s *simTracker) { s.issues[394].children = removeInt(s.issues[394].children, 411) }, want: nil},
		{name: "candidate moved under another root", mutate: func(s *simTracker) {
			s.issues[394].children = removeInt(s.issues[394].children, 411)
			s.issues[213].children = append(s.issues[213].children, 411)
		}, want: nil},
		{name: "candidate closed", mutate: func(s *simTracker) { s.issues[419].state = "closed"; s.issues[419].stateReason = "not_planned" }, want: []int{410, 411}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSimHarness(t, 45, Config{})
			if tt.policy != "" {
				project := incidentProject()
				project.Config.TrackerIntake.NoPRCompletionPolicy = tt.policy
				h.store.projects = []domain.ProjectRecord{project}
			}
			h.tracker.onRelease = func() { tt.mutate(h.tracker) }
			h.runCycles(t, 1)
			got := []int{}
			for issue, calls := range h.tracker.addCalls {
				if calls > 0 {
					got = append(got, issue)
				}
			}
			sortInts(got)
			want := tt.want
			if want == nil {
				want = []int{}
			}
			if !equalInts(got, want) {
				t.Fatalf("released = %v, want %v", got, want)
			}
		})
	}
}

func sortInts(values []int) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func removeInt(values []int, drop int) []int {
	out := values[:0:0]
	for _, value := range values {
		if value != drop {
			out = append(out, value)
		}
	}
	return out
}

// Candidates are released in order #410, #411, #419 and share prerequisites
// (#397 is in every closure; #394 is every candidate's parent). GitHub can
// change between two candidates' attempts, so each attempt must read its own
// evidence. These tests mutate GitHub inside #410's assignment, after #410 was
// validated and before #411 and #419 are revalidated.
func TestRevalidationIsFreshForEveryCandidateWithinOnePhase(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(s *simTracker)
		// blocked lists the candidates that must not be assigned afterwards.
		blocked []int
	}{
		{"shared prerequisite reopened", func(s *simTracker) {
			s.issues[397].state, s.issues[397].stateReason = "open", "reopened"
		}, []int{411, 419}},
		{"shared prerequisite PR unmerged", func(s *simTracker) {
			s.issues[397].prs[0].merged = false
		}, []int{411, 419}},
		{"shared prerequisite PR retargeted to another base", func(s *simTracker) {
			s.issues[397].prs[0].base = "release"
		}, []int{411, 419}},
		{"shared prerequisite gains an open blocker", func(s *simTracker) {
			s.simOpen(900)
			s.issues[397].blockedBy = append(s.issues[397].blockedBy, 900)
			s.issues[397].state, s.issues[397].stateReason = "open", ""
		}, []int{411, 419}},
		{"later candidate gains an open blocker", func(s *simTracker) {
			s.simOpen(901)
			s.issues[411].blockedBy = append(s.issues[411].blockedBy, 901)
		}, []int{411, 419}}, // the unapproved edit to root #394 stops the whole root
		// An unapproved edit to another root claims nothing, so it cannot nest #394.
		{"unapproved edit nesting root #394 under another configured root is ignored", func(s *simTracker) {
			s.issues[213].children = append(s.issues[213].children, 394)
		}, nil},
		{"later candidate moved under another root", func(s *simTracker) {
			s.issues[394].children = removeInt(s.issues[394].children, 419)
			s.issues[341].children = append(s.issues[341].children, 419)
		}, []int{411, 419}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSimHarness(t, 45, Config{})
			mutated := false
			h.tracker.assignErr = func(issue int) error {
				if issue == 410 && !mutated {
					mutated = true
					tt.mutate(h.tracker)
				}
				return nil
			}
			h.runCycles(t, 1)
			if !mutated {
				t.Fatal("the between-candidate mutation never ran: #410 was not released first")
			}
			if got := h.tracker.addCalls[410]; got != 1 {
				t.Fatalf("addCalls[410] = %d, want #410 validated and released before the mutation", got)
			}
			for _, candidate := range tt.blocked {
				if h.tracker.addCalls[candidate] != 0 {
					t.Fatalf("addCalls = %v, want #%d refused: GitHub changed after the earlier candidate and before its own revalidation", h.tracker.addCalls, candidate)
				}
			}
			for _, candidate := range []int{411, 419} {
				if !slices.Contains(tt.blocked, candidate) && h.tracker.addCalls[candidate] != 1 {
					t.Fatalf("addCalls = %v, want unaffected #%d still released", h.tracker.addCalls, candidate)
				}
			}
		})
	}
}

func TestEveryCandidateRereadsSharedPrerequisitesAndParentChain(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 1) // warm the cache; releases the three lanes
	for _, lane := range incidentReady {
		h.tracker.issues[lane].assignees = nil // pending again, same graph
	}
	h.tracker.addCalls = map[int]int{}
	reads := map[string]int{}
	h.tracker.fail = func(ctx context.Context, kind string, issue int) error {
		if inRelease(ctx) {
			reads[kind+"#"+strconv.Itoa(issue)]++
		}
		return nil
	}
	h.clock.Advance(DefaultCandidateBackoffMax)
	h.runCycles(t, 1)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want all three lanes", got)
	}
	// #397 belongs to all three closures, and every candidate re-reads its
	// root #394 manifest (the only topology source) fresh.
	for _, key := range []string{"issue#397", "issue#394"} {
		if reads[key] != len(incidentReady) {
			t.Fatalf("release-phase reads of %s = %d, want one fresh read per candidate (%d); all reads: %v", key, reads[key], len(incidentReady), reads)
		}
	}
	for _, lane := range incidentReady {
		if reads["issue#"+strconv.Itoa(lane)] != 1 {
			t.Fatalf("lane #%d reads: issue=%d, want exactly one", lane, reads["issue#"+strconv.Itoa(lane)])
		}
	}
	for kind := range reads {
		if strings.HasPrefix(kind, "parent#") || strings.HasPrefix(kind, "sub_issues#") || strings.HasPrefix(kind, "blocked_by#") {
			t.Fatalf("release made a native topology read %q; reads: %v", kind, reads)
		}
	}
}
