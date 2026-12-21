package dependencyresolver

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A root with a missing, malformed, duplicate or cyclic manifest releases
// nothing and withholds the project snapshot, while an independent healthy
// root keeps releasing. The failure is reported, never papered over by a
// fallback graph.
func TestInvalidRootManifestFailsOnlyThatRoot(t *testing.T) {
	const block = "<!-- ao-dag:begin -->\n```yaml\n%s```\n<!-- ao-dag:end -->\n"
	cases := map[string]string{
		"missing":     "# Pipeline\n\nNo manifest here. Depends on #101\n",
		"malformed":   "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  101: [oops]\n```\n<!-- ao-dag:end -->\n",
		"duplicate":   strings.Replace(block, "%s", "schema: ao-dag/v1\nnodes:\n  101: []\n", 1) + strings.Replace(block, "%s", "schema: ao-dag/v1\nnodes:\n  101: []\n", 1),
		"cycle":       strings.Replace(block, "%s", "schema: ao-dag/v1\nnodes:\n  101: [102]\n  102: [101]\n", 1),
		"unknown ref": strings.Replace(block, "%s", "schema: ao-dag/v1\nnodes:\n  101: [999]\n", 1),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			tracker := newResolverFakeTracker()
			tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
			tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
			tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
			tracker.rootBodies[100] = body
			tracker.observations[101] = openObservation(101)
			tracker.observations[201] = openObservation(201)
			store := &resolverFakeStore{projects: []domain.ProjectRecord{twoRootProject()}}
			o := New(resolverFake{tracker: tracker}, store, Config{Logger: discardLogger()})

			if err := o.Poll(context.Background()); err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if got := tracker.assignedNumbers(); !equalInts(got, []int{201}) {
				t.Fatalf("assignments = %v, want only the healthy root's #201", got)
			}
			if observation := store.observations["demo"]; observation.Snapshot != nil || observation.LastScanError == "" {
				t.Fatalf("observation = %#v, want no snapshot and a recorded scan error", observation)
			}
			status, ok := o.TrackerDependencySchedulerStatus("demo")
			if !ok || status.Health != domain.TrackerDependencySchedulerDegraded {
				t.Fatalf("status = %+v, want degraded", status)
			}
			found := false
			for _, reason := range status.Reasons {
				found = found || reason.Code == domain.TrackerDependencySchedulerManifestInvalid && reason.Issue == 100
			}
			if !found || status.LastCycle == nil || len(status.LastCycle.Manifests) != 2 {
				t.Fatalf("reasons=%+v manifests=%+v, want manifest_invalid for root #100 and both manifests reported", status.Reasons, status.LastCycle)
			}
			for _, m := range status.LastCycle.Manifests {
				if (m.Root == 100) != (m.Error != "") || (m.Root == 200 && m.Hash == "") {
					t.Fatalf("manifest report %+v inconsistent", m)
				}
			}
			if !strings.Contains(store.observations["demo"].LastScanError, "root #100") {
				t.Fatalf("lastScanError = %q, want blocking root #100 named", store.observations["demo"].LastScanError)
			}
		})
	}
}

func TestPullRequestRootIsReportedAndNamedInLastScanError(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, State: "merged", IsPullRequest: true}
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
	tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
	tracker.observations[201] = openObservation(201)
	store := &resolverFakeStore{projects: []domain.ProjectRecord{twoRootProject()}}
	o := New(resolverFake{tracker: tracker}, store, Config{Logger: discardLogger()})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{201}) {
		t.Fatalf("assignments = %v, want healthy root #201 still released", got)
	}
	scanErr := store.observations["demo"].LastScanError
	if !strings.Contains(scanErr, "root #100") || !strings.Contains(scanErr, "pull request") {
		t.Fatalf("lastScanError = %q, want root #100 pull request reason", scanErr)
	}
	status, ok := o.TrackerDependencySchedulerStatus("demo")
	if !ok {
		t.Fatalf("missing scheduler status")
	}
	found := false
	for _, reason := range status.Reasons {
		if reason.Code == domain.TrackerDependencySchedulerManifestInvalid && reason.Issue == 100 {
			found = true
		}
	}
	if !found {
		t.Fatalf("reasons = %+v, want manifest_invalid for root #100", status.Reasons)
	}
}

// Native relationships and prose are never scheduling input: the issue body of
// a child says it depends on #999 and the fake would report a native blocker,
// but only the manifest edges count.
func TestProseAndNativeLookingMetadataDoNotAffectScheduling(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	obs := openObservation(101)
	obs.Issue.Body = "Depends on #999\nBlocked by #998\n"
	obs.BlockedBy = nil
	tracker.observations[101] = obs
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101}) {
		t.Fatalf("assignments = %v, want #101 released: prose is not metadata", got)
	}
}

// An unauthorized or racing root edit between observation and release must not
// release: the candidate is revalidated against freshly read manifests.
func TestRootEditDuringReleaseFailsClosed(t *testing.T) {
	cases := map[string]func(*resolverFakeTracker){
		"member removed": func(f *resolverFakeTracker) { f.children[100] = nil },
		"new prerequisite added": func(f *resolverFakeTracker) {
			f.observations[102] = openObservation(102)
			f.children[100] = append(f.children[100], ref(102))
			f.observations[101] = openObservation(101, ref(102))
		},
		"root manifest destroyed": func(f *resolverFakeTracker) { f.rootBodies[100] = "manifest deleted by an edit" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			tracker := newResolverFakeTracker()
			tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
			tracker.observations[101] = openObservation(101)
			reads := 0
			// The second read of root #100 is the release recheck.
			tracker.afterListSubIssues = func(issue int) {
				if issue != 100 {
					return
				}
				reads++
				if reads == 2 {
					mutate(tracker)
				}
			}
			o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})
			if err := o.Poll(context.Background()); err != nil && name != "root manifest destroyed" {
				t.Fatalf("Poll: %v", err)
			}
			if len(tracker.addAttempts) != 0 {
				t.Fatalf("assignment attempts = %v, want none after the root changed", tracker.addAttempts)
			}
		})
	}
}

// A member claimed by two valid roots is ambiguous ownership: neither releases
// it, even though each manifest is individually valid.
func TestMemberClaimedByTwoRootsIsNeverReleased(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(101)}
	tracker.observations[101] = openObservation(101)
	o := New(resolverFake{tracker: tracker}, &resolverFakeStore{projects: []domain.ProjectRecord{twoRootProject()}}, Config{Logger: discardLogger()})
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(tracker.addAttempts) != 0 {
		t.Fatalf("assignment attempts = %v, want none for an issue under two roots", tracker.addAttempts)
	}
}

// Cross-root cycles through declared external prerequisites classify the
// involved nodes ERROR instead of releasing either.
func TestCrossRootCycleIsNeverReleased(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
	tracker.observations[101] = openObservation(101, ref(201))
	tracker.observations[201] = openObservation(201, ref(101))
	o := New(resolverFake{tracker: tracker}, &resolverFakeStore{projects: []domain.ProjectRecord{twoRootProject()}}, Config{Logger: discardLogger()})
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(tracker.addAttempts) != 0 {
		t.Fatalf("assignment attempts = %v, want none through a cross-root cycle", tracker.addAttempts)
	}
}

// An external prerequisite (an issue of another root) gates a member only as
// completion evidence and is never assigned by this root.
func TestExternalPrerequisiteIsEvidenceOnlyAndNeverAssigned(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(350)}
	tracker.observations[350] = openObservation(350)
	tracker.observations[101] = openObservation(101, ref(350))
	o := New(resolverFake{tracker: tracker}, &resolverFakeStore{projects: []domain.ProjectRecord{twoRootProject()}}, Config{Logger: discardLogger()})
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, issue := range tracker.addAttempts {
		if issue == 101 {
			t.Fatalf("#101 released while its external prerequisite #350 is open; attempts %v", tracker.addAttempts)
		}
	}
	tracker.complete(350, strings.Repeat("c", 40))
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := tracker.assignedNumbers(); !containsInt(got, 101) {
		t.Fatalf("assignments = %v, want #101 released after #350 completed", got)
	}
}

// Topology requests scale with the root count: one GET per root per
// observation, none per child or edge, and never a native sub-issue,
// blocked-by or parent request.
func TestSteadyStateTopologyRequestsScaleWithRootsNotChildren(t *testing.T) {
	for _, history := range []int{45, 400} {
		h := newSimHarness(t, history, Config{})
		h.runCycles(t, 3)
		for _, kind := range []string{"sub_issues", "parent", "blocked_by"} {
			if n := h.tracker.byKind[kind]; n != 0 {
				t.Fatalf("history=%d: %d native %q requests, want none", history, n, kind)
			}
		}
	}
	h := newSimHarness(t, 45, Config{})
	h.runCycles(t, 2) // warm
	rootReads := map[int]int{}
	h.tracker.fail = func(ctx context.Context, kind string, issue int) error {
		if kind == "issue" && !inRelease(ctx) {
			for _, root := range incidentRoots {
				if issue == root {
					rootReads[root]++
				}
			}
		}
		return nil
	}
	h.clock.Advance(time.Minute)
	h.runCycles(t, 1)
	for _, root := range incidentRoots {
		if rootReads[root] != 1 {
			t.Fatalf("root #%d read %d times during one warm observation, want exactly one; %v", root, rootReads[root], rootReads)
		}
	}
}

func containsInt(values []int, want int) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A prerequisite listed by two other valid roots has ambiguous edges. Choosing
// the lowest-numbered root's manifest could mark it DONE while the other owner
// still blocks it, so every dependent is ERROR and nothing is released.
func TestPrerequisiteOwnedByTwoRootsBlocksItsDependents(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
	tracker.issues[300] = ports.GitHubDependencyIssue{Number: 300, State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(250)}
	tracker.children[300] = []ports.GitHubIssueReference{ref(250), ref(301)}
	tracker.observations[101] = openObservation(101, ref(250))
	tracker.observations[250] = openObservation(250)
	tracker.observations[301] = openObservation(301, ref(250))
	tracker.complete(250, strings.Repeat("d", 40))
	project := twoRootProject()
	project.Config.TrackerIntake.DependencyRoots = append(project.Config.TrackerIntake.DependencyRoots, domain.TrackerDependencyRoot{Issue: 300, ReleaseAssignee: "alice"})
	o := New(resolverFake{tracker: tracker}, &resolverFakeStore{projects: []domain.ProjectRecord{project}}, Config{Logger: discardLogger()})
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, issue := range tracker.addAttempts {
		if issue == 101 || issue == 301 || issue == 250 {
			t.Fatalf("#%d released against an ambiguously owned prerequisite; attempts %v", issue, tracker.addAttempts)
		}
	}
}
