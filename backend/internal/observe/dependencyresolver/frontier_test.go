package dependencyresolver

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func (h *simHarness) frontier(t *testing.T) *domain.TrackerDependencySchedulerFrontier {
	t.Helper()
	status, ok := h.observer.TrackerDependencySchedulerStatus("path-of-reasoning")
	if !ok || status.LastCycle == nil || status.LastCycle.Frontier == nil {
		t.Fatalf("no frontier in status: %+v", status)
	}
	return status.LastCycle.Frontier
}

func rootEntry(t *testing.T, f *domain.TrackerDependencySchedulerFrontier, root int) domain.TrackerDependencyRootFrontier {
	t.Helper()
	for _, entry := range f.Roots {
		if entry.Root == root {
			return entry
		}
	}
	t.Fatalf("root #%d missing from frontier %+v", root, f)
	return domain.TrackerDependencyRootFrontier{}
}

// holdAndRetire warms the sim until the three completed PoR roots retire.
func holdAndRetire(t *testing.T, h *simHarness) {
	t.Helper()
	holdLanes(h.tracker) // keep #394's lanes BLOCKED so nothing is released
	h.runCycles(t, 5)
	f := h.frontier(t)
	if f.RootsRetired != 3 || f.RetainedRoots != 3 {
		t.Fatalf("frontier = %+v, want the three completed roots retired and retained", f)
	}
}

func TestCompletedRootsRetireAndLeaveTheFrontier(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	holdAndRetire(t, h)
	f := h.frontier(t)
	if f.TotalNodes != 66 || f.Done != 45 {
		t.Fatalf("frontier totals = %+v, want 66 total / 45 done (history preserved)", f)
	}
	if f.FrontierNodes != 21 || f.RootsActive != 1 {
		t.Fatalf("frontier = %+v, want only #394's 21 unresolved nodes active", f)
	}
	for _, root := range []int{213, 341, 363} {
		if entry := rootEntry(t, f, root); entry.Lifecycle != domain.TrackerDependencyRootRetired || entry.NextAuditAt == nil {
			t.Fatalf("root #%d = %+v, want retired with a next audit", root, entry)
		}
	}
	if rootEntry(t, f, 394).Lifecycle != domain.TrackerDependencyRootActive {
		t.Fatal("root #394 must stay active while work is unresolved")
	}
	// The published graph still contains every historical node.
	if got := len(h.store.observations["path-of-reasoning"].Snapshot.Issues); got < 66 {
		t.Fatalf("published snapshot has %d issues, want full history retained", got)
	}
}

func TestRetiredRootsCostFewerRequestsThanFullObservation(t *testing.T) {
	steady := func(cfg Config) int {
		h := newSimHarness(t, 45, cfg)
		holdLanes(h.tracker)
		cycles := h.runCycles(t, 5)
		return cycles[4].requests
	}
	off, on := steady(Config{RootRetireAfter: -1}), steady(Config{})
	t.Logf("steady requests: retirement off=%d on=%d", off, on)
	if on >= off {
		t.Fatalf("retired steady cycle = %d requests, want fewer than %d without retirement", on, off)
	}
}

func TestRetirementDoesNotBlockIndependentLaneRelease(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 6)
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want every READY lane released exactly once", got)
	}
	for _, issue := range incidentReady {
		if h.tracker.addCalls[issue] != 1 {
			t.Fatalf("AddAssignee(#%d) = %d, want 1", issue, h.tracker.addCalls[issue])
		}
	}
}

func TestChangeFeedReactivatesRetiredRootOnReopen(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	holdAndRetire(t, h)
	h.tracker.issues[1005].state, h.tracker.issues[1005].stateReason = "open", "reopened"
	h.tracker.touch(1005)
	h.runCycles(t, 1)
	f := h.frontier(t)
	entry := rootEntry(t, f, 213)
	if entry.Lifecycle == domain.TrackerDependencyRootRetired || entry.ReactivationReason != "change_feed" || entry.ReactivatedAt == nil {
		t.Fatalf("root #213 = %+v, want reactivated by change_feed", entry)
	}
	if entry.Done == entry.Children {
		t.Fatalf("root #213 = %+v, want the reopened node visible as unresolved", entry)
	}
}

func TestSilentReopenIsCaughtByRollingRefreshWithoutFeed(t *testing.T) {
	// A long audit interval isolates the rolling re-verification path.
	h := newSimHarness(t, 45, Config{RootAuditInterval: 24 * time.Hour})
	h.tracker.feedOff = true
	holdAndRetire(t, h)
	h.tracker.issues[1005].state, h.tracker.issues[1005].stateReason = "open", "reopened"
	bound := (len(h.cache().nodes) + DefaultRollingRechecks - 1) / DefaultRollingRechecks
	h.runCycles(t, bound)
	entry := rootEntry(t, h.frontier(t), 213)
	if entry.Lifecycle == domain.TrackerDependencyRootRetired {
		t.Fatalf("root #213 still retired after %d cycles: %+v", bound, entry)
	}
	if entry.ReactivationReason != "evidence_invalidated" && entry.ReactivationReason != "child_not_done" {
		t.Fatalf("reactivation reason = %q, want invalidated evidence", entry.ReactivationReason)
	}
	if entry.Error+entry.Blocked+entry.Ready+entry.Running == 0 {
		t.Fatalf("root #213 = %+v, want the reopened node visible as unresolved", entry)
	}
}

func TestRootAppendAfterRetirementIsFoundByAudit(t *testing.T) {
	h := newSimHarness(t, 45, Config{RootAuditInterval: 20 * time.Minute})
	h.tracker.feedOff = true
	holdAndRetire(t, h)
	h.tracker.simOpen(5000)
	h.tracker.issues[341].children = append(h.tracker.issues[341].children, 5000)
	// Detection latency is bounded by the audit interval (20m = 4 cycles).
	h.runCycles(t, 5)
	entry := rootEntry(t, h.frontier(t), 341)
	if entry.ReactivationReason != "audit_due" || entry.Children != 15 || entry.Done != 14 {
		t.Fatalf("root #341 = %+v, want audit to find the appended child", entry)
	}
	if h.frontier(t).Ready < 1 {
		t.Fatalf("frontier = %+v, want the appended READY node visible", h.frontier(t))
	}
}

func TestRetirementDisabledKeepsEveryRootObserved(t *testing.T) {
	h := newSimHarness(t, 45, Config{RootRetireAfter: -1})
	h.runCycles(t, 5)
	f := h.frontier(t)
	if f.RootsRetired != 0 || f.RootsQuiescent != 3 || f.RetainedRoots != 0 {
		t.Fatalf("frontier = %+v, want completed roots quiescent only", f)
	}
}

func TestRestartRebuildsLifecycleFromAuthoritativeState(t *testing.T) {
	h := newSimHarness(t, 45, Config{})
	holdAndRetire(t, h)
	h.observer.caches = map[string]*projectObservationCache{} // daemon restart
	h.runCycles(t, 1)
	f := h.frontier(t)
	if f.RootsRetired != 0 || f.TotalNodes != 66 {
		t.Fatalf("frontier after restart = %+v, want every root re-observed as active/quiescent", f)
	}
}

// Completed history is bounded by the supported 500 issues per root. Steady
// cycles scale with the fixed active frontier plus a constant rolling refresh;
// the cold start and the periodic audit still read full history and are
// accounted for separately (see docs/dependency-graph-api.md).
func TestRetiredHistorySteadyCostIsIndependentOfHistorySize(t *testing.T) {
	var base int
	for _, done := range []int{100, 300, 480} {
		h := newSimHarness(t, done, Config{RootAuditInterval: 24 * time.Hour})
		h.tracker.feedOff = true
		holdLanes(h.tracker)
		cold := h.runCycles(t, 1)[0].requests
		// Cold-cache cycles shrink as the cache warms; retirement then holds.
		h.runCycles(t, 12)
		steady := h.runCycles(t, 1)[0].requests
		status, _ := h.observer.TrackerDependencySchedulerStatus("path-of-reasoning")
		if status.LastCycle.Outcome != domain.TrackerDependencySchedulerCycleOK || status.LastCycle.Frontier.RootsRetired != 3 {
			t.Fatalf("history=%d cycle = %+v, want a healthy cycle with retired roots", done, status.LastCycle)
		}
		t.Logf("history=%d cold=%d steady=%d frontier=%d/%d", done, cold, steady, status.LastCycle.Frontier.FrontierNodes, status.LastCycle.Frontier.TotalNodes)
		if base == 0 {
			base = steady
		} else if steady > base+DefaultRollingRechecks {
			t.Fatalf("history=%d steady requests = %d, want near %d: only the constant rolling refresh may scale", done, steady, base)
		}
	}
}

// A completed parent nested inside a retired root gains a sub-issue with no
// feed signal. The parent is the last node the rolling recheck would reach, so
// only the audit's live topology walk can find the new task.
func TestSilentNestedAppendIsFoundByAuditAndRootDoesNotReRetire(t *testing.T) {
	// Retirement lands at 15m and the audit at 25m, before the rolling recheck
	// (5 nodes/cycle, lowest issue number first) has reached the parent.
	h := newSimHarness(t, 45, Config{RootAuditInterval: 10 * time.Minute})
	h.tracker.feedOff = true
	holdAndRetire(t, h)
	last := h.tracker.issues[213].children
	parent := last[len(last)-1]
	// The parent's cached child list survived (it was last listed before
	// retirement and is not yet due for a rolling recheck).
	h.cache().setChildren(parent, nil)
	if node := h.cache().nodes[parent]; node == nil || !node.hasChildren {
		t.Fatalf("fixture: parent #%d has no cached child list", parent)
	}
	h.tracker.simOpen(6000)
	h.tracker.issues[parent].children = append(h.tracker.issues[parent].children, 6000)

	h.runCycles(t, 2) // the audit comes due on the first of these cycles
	entry := rootEntry(t, h.frontier(t), 213)
	if entry.Lifecycle == domain.TrackerDependencyRootRetired || entry.Children != 18 || entry.Done != 17 {
		t.Fatalf("root #213 = %+v, want audit to find the nested append (18 children, 17 done)", entry)
	}
	if entry.Ready < 1 {
		t.Fatalf("root #213 = %+v, want the nested READY task visible", entry)
	}
	// Past the retire window the root must still not retire without the task.
	h.runCycles(t, 5)
	if entry := rootEntry(t, h.frontier(t), 213); entry.Lifecycle == domain.TrackerDependencyRootRetired {
		t.Fatalf("root #213 re-retired with the nested task unresolved: %+v", entry)
	}
}

// A DONE child silently moves from a retired root to the active root. The
// retained snapshot cannot reconcile ownership, so the overlap reactivates the
// retired root and rebuilds it live, while independent lanes keep releasing.
func TestSilentMoveFromRetiredRootReactivatesAndLanesContinue(t *testing.T) {
	h := newSimHarness(t, 45, Config{RootAuditInterval: 24 * time.Hour})
	h.tracker.feedOff = true
	holdAndRetire(t, h)
	moved := h.tracker.issues[213].children[3]
	h.tracker.issues[213].children = append(append([]int{}, h.tracker.issues[213].children[:3]...), h.tracker.issues[213].children[4:]...)
	h.tracker.issues[394].children = append(h.tracker.issues[394].children, moved)
	h.tracker.simDone(900) // frees the lanes at the same time

	h.runCycles(t, 2)
	f := h.frontier(t)
	entry := rootEntry(t, f, 213)
	if entry.Lifecycle == domain.TrackerDependencyRootRetired || entry.ReactivationReason != "ownership_overlap" {
		t.Fatalf("root #213 = %+v, want reactivated by ownership_overlap", entry)
	}
	if entry.Children != 16 || entry.Error != 0 || f.Error != 0 {
		t.Fatalf("frontier = %+v, want ownership reconciled live with no ambiguous-owner errors", f)
	}
	if got := h.tracker.assigned(); !equalInts(got, incidentReady) {
		t.Fatalf("assigned = %v, want every unaffected READY lane released", got)
	}
}
