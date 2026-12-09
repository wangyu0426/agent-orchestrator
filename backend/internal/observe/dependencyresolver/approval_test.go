package dependencyresolver

import (
	"context"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// The root issue body can be edited by anyone with write access, so a
// syntactically valid manifest is not authority: a root schedules only the
// manifest revision its owner approved (TrackerDependencyRoot.ApprovedManifestHash).

func approvedManifest100() dagmanifest.Manifest {
	return dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}}
}

func approvedManifest200() dagmanifest.Manifest {
	return dagmanifest.Manifest{Nodes: map[int][]int{201: {}}}
}

func manifestBodyOf(t *testing.T, m dagmanifest.Manifest) string {
	t.Helper()
	body, err := dagmanifest.Embed("# Pipeline root\n\nHuman prose.\n", m)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// approvalFixture serves roots #100 and #200 with the given bodies and
// configures the given approved hashes ("" leaves a root without approval).
func approvalFixture(t *testing.T, served100 dagmanifest.Manifest, approved100, approved200 string) (*resolverFakeTracker, *resolverFakeStore, *Observer) {
	t.Helper()
	tracker := newResolverFakeTracker()
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, State: "open"}
	tracker.rootBodies[100] = manifestBodyOf(t, served100)
	tracker.rootBodies[200] = manifestBodyOf(t, approvedManifest200())
	for _, issue := range []int{101, 102, 103, 201} {
		tracker.observations[issue] = openObservation(issue)
	}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101), ref(102)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
	project := twoRootProject()
	project.Config.TrackerIntake.DependencyRoots[0].ApprovedManifestHash = approved100
	project.Config.TrackerIntake.DependencyRoots[1].ApprovedManifestHash = approved200
	store := &resolverFakeStore{projects: []domain.ProjectRecord{project}, forbidApproval: true}
	return tracker, store, New(resolverFake{tracker: tracker}, store, Config{Logger: discardLogger()})
}

func requireRootRefused(t *testing.T, o *Observer, store *resolverFakeStore, tracker *resolverFakeTracker, wantReleased []int, wantObserved string) {
	t.Helper()
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, wantReleased) {
		t.Fatalf("released = %v, want %v (root #100 unauthorized, independent root #200 continues)", got, wantReleased)
	}
	if observation := store.observations["demo"]; observation.Snapshot != nil || observation.LastScanError == "" {
		t.Fatalf("observation = %#v, want no new snapshot while a root is unapproved", observation)
	}
	status, ok := o.TrackerDependencySchedulerStatus("demo")
	if !ok || status.LastCycle == nil {
		t.Fatalf("no scheduler status: %+v", status)
	}
	reported := false
	for _, reason := range status.Reasons {
		reported = reported || reason.Code == domain.TrackerDependencySchedulerManifestInvalid && reason.Issue == 100
	}
	if !reported {
		t.Fatalf("reasons = %+v, want manifest_invalid for root #100", status.Reasons)
	}
	for _, m := range status.LastCycle.Manifests {
		if m.Root != 100 {
			continue
		}
		if !strings.Contains(m.Error, wantObserved) || m.Hash == "" || m.Hash == m.ApprovedHash {
			t.Fatalf("manifest report = %+v, want the observed unapproved revision shown with %q", m, wantObserved)
		}
	}
}

func TestUnauthorizedMemberAdditionIsNotScheduled(t *testing.T) {
	served := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}, 103: {}}}
	tracker, store, o := approvalFixture(t, served, approvedManifest100().Hash(), approvedManifest200().Hash())
	requireRootRefused(t, o, store, tracker, []int{201}, "not the owner-approved revision")
	for _, issue := range tracker.assignedNumbers() {
		if issue == 103 || issue == 101 {
			t.Fatalf("#%d dispatched from an unapproved manifest", issue)
		}
	}
}

func TestUnauthorizedPrerequisiteRemovalIsNotScheduled(t *testing.T) {
	// Dropping #102's prerequisite would release it while #101 is still open.
	served := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {}}}
	tracker, store, o := approvalFixture(t, served, approvedManifest100().Hash(), approvedManifest200().Hash())
	requireRootRefused(t, o, store, tracker, []int{201}, "not the owner-approved revision")
}

func TestStaleApprovalDoesNotAuthorizeALaterRevision(t *testing.T) {
	older := dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}
	served := approvedManifest100() // edited after the owner approved the older revision
	tracker, store, o := approvalFixture(t, served, older.Hash(), approvedManifest200().Hash())
	requireRootRefused(t, o, store, tracker, []int{201}, "not the owner-approved revision")
}

func TestRootWithoutAnApprovedRevisionSchedulesNothing(t *testing.T) {
	tracker, store, o := approvalFixture(t, approvedManifest100(), "", approvedManifest200().Hash())
	requireRootRefused(t, o, store, tracker, []int{201}, "no approved revision is configured")
}

func TestApprovedRevisionSchedulesAndAnApprovedChangeTakesEffect(t *testing.T) {
	tracker, store, o := approvalFixture(t, approvedManifest100(), approvedManifest100().Hash(), approvedManifest200().Hash())
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101, 201}) {
		t.Fatalf("released = %v, want the approved revisions' ready #101 and #201 (#102 is blocked by #101)", got)
	}
	status, _ := o.TrackerDependencySchedulerStatus("demo")
	for _, m := range status.LastCycle.Manifests {
		if m.Error != "" || m.Hash != m.ApprovedHash {
			t.Fatalf("manifest report %+v, want approved and valid", m)
		}
	}

	// The owner reviews an edit that adds #103 and approves exactly that hash:
	// the change is now authorized and #103 is scheduled.
	next := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}, 103: {}}}
	tracker.rootBodies[100] = manifestBodyOf(t, next)
	tracker.children[100] = append(tracker.children[100], ref(103))
	project := store.projects[0]
	project.Config.TrackerIntake.DependencyRoots[0].ApprovedManifestHash = next.Hash()
	store.projects[0] = project
	tracker.assignments = nil
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after approval: %v", err)
	}
	released := false
	for _, issue := range tracker.assignedNumbers() {
		released = released || issue == 103
	}
	if !released {
		t.Fatalf("released = %v, want #103 scheduled once its revision is approved", tracker.assignedNumbers())
	}
}

// Ordinary intake must not admit work the unapproved manifest would add, or
// bypass a prerequisite it would drop, but independent roots still admit.
func TestIntakeAdmissionFailsClosedForAnUnapprovedRootOnly(t *testing.T) {
	tracker, _, _ := approvalFixture(t, dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {}, 103: {}}}, "", "")
	roots := []domain.TrackerDependencyRoot{
		{Issue: 100, ApprovedManifestHash: approvedManifest100().Hash()}, // body differs: unauthorized
		{Issue: 200, ApprovedManifestHash: approvedManifest200().Hash()},
	}
	manifests, err := ReadManifests(context.Background(), tracker, testRepo(), roots)
	if err != nil {
		t.Fatal(err)
	}
	for _, issue := range []int{102, 103, 999} {
		result, err := CheckAdmission(context.Background(), tracker, testRepo(), manifests, issue, "main", nil)
		if err != nil || result.State != StateError || !strings.Contains(result.Reason, "not the owner-approved revision") {
			t.Fatalf("#%d admission = %+v, err=%v; want fail closed while root #100 is unapproved", issue, result, err)
		}
	}
	// A member of the independent, approved root is still admitted.
	if result, err := CheckAdmission(context.Background(), tracker, testRepo(), manifests, 201, "main", nil); err != nil || result.State != StateReady {
		t.Fatalf("#201 admission = %+v, err=%v; want READY for the approved independent root", result, err)
	}
}
