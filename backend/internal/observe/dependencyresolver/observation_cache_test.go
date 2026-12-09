package dependencyresolver

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// holdLanes blocks every READY lane behind open issue #900 so the cache can
// warm up without releasing anything.
func holdLanes(s *simTracker) {
	s.simOpen(900) // an out-of-tree prerequisite, never itself a candidate
	for _, lane := range incidentReady {
		s.issues[lane].blockedBy = append(s.issues[lane].blockedBy, 900)
	}
}

func (h *simHarness) cache() *projectObservationCache {
	return h.observer.caches["path-of-reasoning"]
}

func TestCachedDoneObservationCannotAuthorizeReleaseAfterSilentReopen(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.feedOff = true // no hint: only strict revalidation can catch it
	holdLanes(h.tracker)
	h.runCycles(t, 2)
	if _, cached := h.cache().nodes[397]; !cached {
		t.Fatal("#397 not cached after warm-up")
	}

	// The lanes' last open blocker completes, and cached DONE prerequisite
	// #397 is reopened without any change-feed signal.
	h.tracker.simDone(900)
	h.tracker.issues[397].state, h.tracker.issues[397].stateReason = "open", "reopened"
	h.runCycles(t, 1)

	if len(h.tracker.addCalls) != 0 {
		t.Fatalf("addCalls = %v, want strict revalidation to refuse lanes whose cached prerequisite reopened", h.tracker.addCalls)
	}
	if _, cached := h.cache().nodes[397]; cached {
		t.Fatal("#397 still cached after strict release read it open; want write-through eviction")
	}
	h.runCycles(t, 1)
	if len(h.tracker.addCalls) != 0 {
		t.Fatalf("addCalls = %v after re-observation, want lanes BLOCKED", h.tracker.addCalls)
	}
	snapshot := h.store.observations["path-of-reasoning"].Snapshot
	for _, issue := range snapshot.Issues {
		// A reopened issue whose merged PR is still linked is inconsistent
		// evidence (ERROR); its dependents fail closed behind it.
		if issue.Number == 410 && (string(issue.ResolverState) == string(StateReady) || !strings.Contains(issue.Reason, "#397")) {
			t.Fatalf("#410 = %s (%s), want it held behind re-observed #397", issue.ResolverState, issue.Reason)
		}
	}
}

func TestChangeFeedEvictsUpdatedHistoryWithinOneCycle(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 2)
	before := h.tracker.observed[1005]
	h.tracker.issues[1005].state, h.tracker.issues[1005].stateReason = "open", "reopened"
	h.tracker.touch(1005)
	h.runCycles(t, 1)
	if h.tracker.observed[1005] != before+1 {
		t.Fatalf("#1005 observations = %d, want one live re-read after the feed reported it", h.tracker.observed[1005]-before)
	}
	if h.cache().stats.feedEvicted == 0 || h.cache().stats.feedStatus != feedStatusOK {
		t.Fatalf("cache stats = %+v, want a feed eviction", h.cache().stats)
	}
}

func TestChangedPullRequestEvictsIssuesItClaimsOrEvidences(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 2)
	h.tracker.prChanges = []ports.GitHubIssueChange{
		{Number: 1003 + 5000, IsPullRequest: true, UpdatedAt: h.clock.Now()},
		{Number: 7777, IsPullRequest: true, UpdatedAt: h.clock.Now(), ClosesIssues: []int{1010}},
	}
	before3, before10 := h.tracker.observed[1003], h.tracker.observed[1010]
	h.runCycles(t, 1)
	if h.tracker.observed[1003] != before3+1 || h.tracker.observed[1010] != before10+1 {
		t.Fatalf("re-reads #1003=%d #1010=%d, want each re-observed once", h.tracker.observed[1003]-before3, h.tracker.observed[1010]-before10)
	}
}

func TestRollingRecheckReverifiesEveryCachedEntryWithinBound(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.feedOff = true
	h.runCycles(t, 1)
	entries := len(h.cache().nodes)
	baseline := make(map[int]int, entries)
	for issue := range h.cache().nodes {
		baseline[issue] = h.tracker.observed[issue]
	}
	bound := (entries + DefaultRollingRechecks - 1) / DefaultRollingRechecks
	h.runCycles(t, bound)
	for issue, count := range baseline {
		if h.tracker.observed[issue] <= count {
			t.Fatalf("#%d not re-observed within %d cycles (%d cached entries, %d rechecks/cycle)", issue, bound, entries, DefaultRollingRechecks)
		}
	}
}

func TestChangeFeedOverflowFlushesCache(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	cycles := h.runCycles(t, 2)
	warm := cycles[1].requests
	h.tracker.feedOverflow = true
	cycles = h.runCycles(t, 1)
	if cycles[0].requests <= warm*2 {
		t.Fatalf("requests after overflow = %d, want a full re-observation (warm cycle %d)", cycles[0].requests, warm)
	}
	if h.cache().stats.feedStatus != feedStatusOverflow {
		t.Fatalf("feed status = %q, want overflow", h.cache().stats.feedStatus)
	}
}

// Topology is never cached: a member moved between roots is seen from the next
// root GETs, with no stale structure to retry and a single owner afterwards.
func TestMemberMovedBetweenRootsIsSeenLiveWithoutCachedTopology(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.tracker.feedOff = true
	h.tracker.simDone(1500)
	h.tracker.issues[341].children = append(h.tracker.issues[341].children, 1500)
	h.runCycles(t, 2)

	h.tracker.issues[341].children = h.tracker.issues[341].children[:len(h.tracker.issues[341].children)-1]
	h.tracker.issues[394].children = append(h.tracker.issues[394].children, 1500)
	h.runCycles(t, 1)
	observation := h.store.observations["path-of-reasoning"]
	if observation.LastScanError != "" {
		t.Fatalf("scan error = %q, want the move observed live from the root manifests", observation.LastScanError)
	}
	found := false
	for _, issue := range observation.Snapshot.Issues {
		if issue.Number == 1500 {
			found = true
			if issue.ParentIssue != 394 || string(issue.ResolverState) == string(StateError) {
				t.Fatalf("#1500 = %+v, want a single owner (root #394) after the move", issue)
			}
		}
	}
	if !found {
		t.Fatal("#1500 missing from the snapshot")
	}
}

func TestResolverInputChangeFlushesCache(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 2)
	project := incidentProject()
	project.Config.TrackerIntake.NoPRCompletionPolicy = domain.TrackerNoPRCompletionClosedCompleted
	h.store.projects = []domain.ProjectRecord{project}
	cycles := h.runCycles(t, 1)
	if !h.cache().stats.flushedByChange || cycles[0].requests < 150 {
		t.Fatalf("flushed=%v requests=%d, want a policy change to discard cached evidence", h.cache().stats.flushedByChange, cycles[0].requests)
	}
}

func TestColdStartConvergesWhenHistoryExceedsOneObservationBudget(t *testing.T) {
	h := newSimHarness(t, 400, Config{})
	cycles := h.runCycles(t, 12)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v after 12 cycles, want convergence despite a 400-issue history", got)
	}
	last := cycles[len(cycles)-1]
	for i, cycle := range cycles {
		t.Logf("done=400 cycle %d requests=%d virtual=%s", i, cycle.requests, cycle.duration)
	}
	if last.duration >= DefaultScanTimeout/2 {
		t.Fatalf("steady cycle = %s, want a warm cache well inside the budget", last.duration)
	}
}

func TestTerminalObservationEligibility(t *testing.T) {
	merged := ports.GitHubCompletionEvidence{Completed: true, PRNumber: 5, MergeCommitSHA: strings.Repeat("a", 40)}
	closed := ports.GitHubDependencyIssue{Number: 1, State: "closed", StateReason: "completed"}
	tests := []struct {
		name   string
		obs    ports.GitHubDependencyObservation
		policy domain.TrackerNoPRCompletionPolicy
		want   bool
	}{
		{"merged PR into base", ports.GitHubDependencyObservation{Issue: closed, Completion: merged}, domain.TrackerNoPRCompletionNever, true},
		{"merged PR without SHA", ports.GitHubDependencyObservation{Issue: closed, Completion: ports.GitHubCompletionEvidence{Completed: true, PRNumber: 5}}, "", false},
		{"open issue", ports.GitHubDependencyObservation{Issue: ports.GitHubDependencyIssue{State: "open"}, Completion: merged}, "", false},
		{"closed not planned", ports.GitHubDependencyObservation{Issue: ports.GitHubDependencyIssue{State: "closed", StateReason: "not_planned"}, Completion: merged}, "", false},
		{"evidence conflict", ports.GitHubDependencyObservation{Issue: closed, Completion: ports.GitHubCompletionEvidence{Completed: true, Error: "multiple pull requests claim to close this issue"}}, "", false},
		{"running", ports.GitHubDependencyObservation{Issue: closed, Completion: ports.GitHubCompletionEvidence{Running: true}}, "", false},
		{"no-PR under never", ports.GitHubDependencyObservation{Issue: closed, Completion: ports.GitHubCompletionEvidence{Completed: true}}, domain.TrackerNoPRCompletionNever, false},
		{"no-PR under closed-completed", ports.GitHubDependencyObservation{Issue: closed, Completion: ports.GitHubCompletionEvidence{Completed: true}}, domain.TrackerNoPRCompletionClosedCompleted, true},
		{"pull request", ports.GitHubDependencyObservation{Issue: ports.GitHubDependencyIssue{State: "closed", IsPullRequest: true}, Completion: merged}, "", false},
	}
	for _, tt := range tests {
		if got := terminalObservation(tt.obs, tt.policy); got != tt.want {
			t.Errorf("%s: terminal = %v, want %v", tt.name, got, tt.want)
		}
	}
}
