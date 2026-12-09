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

// --- cross-root prerequisites behind an untrusted root --------------------

// crossRootFixture models the reviewer's sequence: approved root A (#100) holds
// #101 (open) and #102 (closed, merged PR into the base) with #102 blocked by
// #101; approved root B (#200) holds #201 depending on the external #102; root
// C (#300) is independent. The policy is "never", so completion needs merge
// evidence.
type crossRootFixture struct {
	tracker *resolverFakeTracker
	store   *resolverFakeStore
	a, b, c dagmanifest.Manifest
}

func newCrossRootFixture(t *testing.T) *crossRootFixture {
	t.Helper()
	f := &crossRootFixture{
		a: dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}},
		b: dagmanifest.Manifest{Nodes: map[int][]int{201: {102}}, External: []int{102}},
		c: dagmanifest.Manifest{Nodes: map[int][]int{301: {}}},
	}
	tracker := newResolverFakeTracker()
	for _, root := range []int{200, 300} {
		tracker.issues[root] = ports.GitHubDependencyIssue{Number: root, State: "open"}
	}
	for _, issue := range []int{101, 201, 301} {
		tracker.observations[issue] = openObservation(issue)
	}
	tracker.observations[102] = ports.GitHubDependencyObservation{
		Issue:      ports.GitHubDependencyIssue{Number: 102, State: "closed", StateReason: "completed"},
		Completion: ports.GitHubCompletionEvidence{Completed: true, PRNumber: 7, MergeCommitSHA: strings.Repeat("a", 40), Reason: "linked PR merged into main"},
	}
	f.tracker = tracker
	f.serve(t, 100, f.a)
	f.serve(t, 200, f.b)
	f.serve(t, 300, f.c)
	project := dependencyProject()
	project.Config.TrackerIntake.NoPRCompletionPolicy = domain.TrackerNoPRCompletionNever
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
		{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: f.a.Hash()},
		{Issue: 200, ReleaseAssignee: "alice", ApprovedManifestHash: f.b.Hash()},
		{Issue: 300, ReleaseAssignee: "alice", ApprovedManifestHash: f.c.Hash()},
	}
	f.store = &resolverFakeStore{projects: []domain.ProjectRecord{project}, forbidApproval: true}
	return f
}

func (f *crossRootFixture) serve(t *testing.T, root int, m dagmanifest.Manifest) {
	t.Helper()
	f.tracker.rootBodies[root] = manifestBodyOf(t, m)
}

func (f *crossRootFixture) approve(root int, m dagmanifest.Manifest) {
	project := f.store.projects[0]
	roots := append([]domain.TrackerDependencyRoot(nil), project.Config.TrackerIntake.DependencyRoots...)
	for i := range roots {
		if roots[i].Issue == root {
			roots[i].ApprovedManifestHash = m.Hash()
		}
	}
	project.Config.TrackerIntake.DependencyRoots = roots
	f.store.projects[0] = project
}

// observer is a freshly started daemon: no warm cache or retained state.
func (f *crossRootFixture) observer() *Observer {
	return New(resolverFake{tracker: f.tracker}, f.store, Config{Logger: discardLogger()})
}

func (f *crossRootFixture) admit(t *testing.T, issue int) Result {
	t.Helper()
	roots := f.store.projects[0].Config.TrackerIntake.DependencyRoots
	manifests, err := ReadManifests(context.Background(), f.tracker, testRepo(), roots)
	if err != nil {
		t.Fatal(err)
	}
	result, err := CheckAdmissionWithPolicy(context.Background(), f.tracker, testRepo(), manifests, issue, "main", nil, domain.TrackerNoPRCompletionNever)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func assignedHas(t *testing.T, tracker *resolverFakeTracker, issue int) bool {
	t.Helper()
	for _, got := range tracker.assignedNumbers() {
		if got == issue {
			return true
		}
	}
	return false
}

func TestUnapprovedRootCannotUnblockADependentRootThroughACrossRootPrerequisite(t *testing.T) {
	// The approved graph: #102 waits for #101, so #201 is BLOCKED.
	base := newCrossRootFixture(t)
	if result := base.admit(t, 201); result.State != StateBlocked {
		t.Fatalf("baseline #201 admission = %+v, want BLOCKED behind #102 <- #101", result)
	}
	o := base.observer()
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if assignedHas(t, base.tracker, 201) || !assignedHas(t, base.tracker, 301) {
		t.Fatalf("baseline released = %v, want #301 only among #201/#301", base.tracker.assignedNumbers())
	}

	cases := map[string]struct {
		body func(*testing.T, *crossRootFixture)
	}{
		"unauthorized edit dropping the #102 edge": {func(t *testing.T, f *crossRootFixture) {
			f.serve(t, 100, dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {}}})
		}},
		"unauthorized edit removing #102 from the root": {func(t *testing.T, f *crossRootFixture) {
			f.serve(t, 100, dagmanifest.Manifest{Nodes: map[int][]int{101: {}}})
		}},
		"manifest missing": {func(t *testing.T, f *crossRootFixture) { f.tracker.rootBodies[100] = "prose only, no manifest" }},
		"manifest malformed": {func(t *testing.T, f *crossRootFixture) {
			f.tracker.rootBodies[100] = "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  102: [oops]\n```\n<!-- ao-dag:end -->\n"
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newCrossRootFixture(t)
			tc.body(t, f)

			// Ordinary managed intake admission.
			if result := f.admit(t, 201); result.State == StateReady || result.State == StateDone {
				t.Fatalf("#201 admitted while root A is untrusted: %+v", result)
			}

			// Observation and release from a freshly started daemon (no warm cache).
			o := f.observer()
			if err := o.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if assignedHas(t, f.tracker, 201) {
				t.Fatalf("#201 assigned while root A is untrusted: %v", f.tracker.assignedNumbers())
			}
			// Genuinely independent root C keeps progressing.
			if !assignedHas(t, f.tracker, 301) {
				t.Fatalf("independent root C stalled: released %v", f.tracker.assignedNumbers())
			}
			// A second cycle on the same (now warm) observer stays safe.
			if err := o.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if assignedHas(t, f.tracker, 201) {
				t.Fatalf("#201 assigned on a later cycle: %v", f.tracker.assignedNumbers())
			}

			// Recovery: restoring the approved graph returns #201 to BLOCKED
			// behind #101 (not released, not an error).
			f.serve(t, 100, f.a)
			if result := f.admit(t, 201); result.State != StateBlocked {
				t.Fatalf("after restoring the approved graph #201 = %+v, want BLOCKED", result)
			}
		})
	}

	t.Run("authorized revision becomes the trusted graph", func(t *testing.T) {
		f := newCrossRootFixture(t)
		revised := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {}}}
		f.serve(t, 100, revised)
		if result := f.admit(t, 201); result.State == StateReady {
			t.Fatalf("unapproved revision released #201: %+v", result)
		}
		f.approve(100, revised) // the owner reviews and approves the exact revision
		if result := f.admit(t, 201); result.State != StateReady {
			t.Fatalf("approved revision: #201 = %+v, want READY (#102 verified merged and now independent)", result)
		}
		o := f.observer()
		if err := o.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !assignedHas(t, f.tracker, 201) {
			t.Fatalf("approved revision did not release #201: %v", f.tracker.assignedNumbers())
		}
	})
}

// Fresh pre-assignment revalidation: root A is edited after observation and
// before #201's release, so the candidate must be refused at revalidation.
func TestReleaseRevalidationRefusesACrossRootPrerequisiteBehindAnEditedRoot(t *testing.T) {
	f := newCrossRootFixture(t)
	// Start from an approved graph where #201 would be READY (A's #102 is
	// independent), then let A be edited without approval before release.
	ready := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {}}}
	f.serve(t, 100, ready)
	f.approve(100, ready)
	f.tracker.afterListSubIssues = func(issue int) {
		if issue == 200 { // first read of root B in the release phase onward
			f.tracker.rootBodies[100] = manifestBodyOf(t, dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}, 103: {}}})
		}
	}
	o := f.observer()
	if err := o.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if assignedHas(t, f.tracker, 201) {
		t.Fatalf("#201 released after root A was edited: %v", f.tracker.assignedNumbers())
	}
}
