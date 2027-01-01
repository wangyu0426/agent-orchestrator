package dependencyresolver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func (s *resolverFakeStore) GetTrackerDependencyGraphObservation(_ context.Context, projectID string) (domain.TrackerDependencyGraphObservation, bool, error) {
	observation, ok := s.observations[projectID]
	return observation, ok, nil
}

// A dismantled DAG (manifest removed from the root body) gates the members the
// last complete snapshot recorded, not the rest of the project.
func TestAdmissionWithDismantledRootGatesOnlyItsMembers(t *testing.T) {
	f := newCrossRootFixture(t)
	if err := f.observer().Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	snapshot := f.store.observations[dependencyProject().ID].Snapshot
	f.tracker.rootBodies[100] = "dismantled"
	f.tracker.observations[999] = openObservation(999)
	roots := f.store.projects[0].Config.TrackerIntake.DependencyRoots

	admit := func(issue int, last *domain.TrackerDependencyGraphSnapshot) Result {
		t.Helper()
		manifests, err := ReadManifests(context.Background(), f.tracker, testRepo(), roots)
		if err != nil {
			t.Fatal(err)
		}
		manifests.RecallMembership(testRepo(), last)
		result, err := CheckAdmission(context.Background(), f.tracker, testRepo(), manifests, issue, "main", nil)
		if err != nil {
			t.Fatalf("#%d: %v", issue, err)
		}
		return result
	}

	if got := admit(999, snapshot); got.State != StateReady {
		t.Fatalf("unrelated issue = %+v, want READY", got)
	}
	want := "dependency membership cannot be verified: root #100 manifest"
	for _, member := range []int{101, 102} {
		if got := admit(member, snapshot); got.State != StateError || !strings.HasPrefix(got.Reason, want) {
			t.Fatalf("member #%d = %+v, want gated naming root #100", member, got)
		}
	}
	// Without a record of the approved membership nothing can be ruled out.
	if got := admit(999, nil); got.State != StateError {
		t.Fatalf("no snapshot: %+v, want fail closed", got)
	}
	// A record of another revision is no evidence about the approved one.
	roots = append([]domain.TrackerDependencyRoot(nil), roots...)
	roots[0].ApprovedManifestHash = dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 999: {}}}.Hash()
	if got := admit(999, snapshot); got.State != StateError {
		t.Fatalf("stale snapshot revision: %+v, want fail closed", got)
	}
	// A root that was never approved has no members beyond its body.
	roots[0].ApprovedManifestHash = ""
	if got := admit(999, nil); got.State != StateReady {
		t.Fatalf("never-approved root: %+v, want READY", got)
	}
}

// A member of a healthy root that a broken root also lists, in its body or in
// its recorded membership, is not admitted on the healthy graph alone.
func TestAdmissionGatesAHealthyMemberABrokenRootAlsoLists(t *testing.T) {
	f := newCrossRootFixture(t)
	roots := f.store.projects[0].Config.TrackerIntake.DependencyRoots
	recorded := &domain.TrackerDependencyGraphSnapshot{
		ResolverInputs: domain.TrackerDependencyGraphResolverInputs{Repository: testRepo().Native},
		Roots:          []domain.TrackerDependencyGraphRoot{{Issue: 100, ManifestHash: roots[0].ApprovedManifestHash}},
		Edges:          []domain.TrackerDependencyGraphEdge{{FromIssue: 100, ToIssue: 301, Kind: domain.TrackerDependencyGraphParentEdge}},
	}
	unapproved := manifestBodyOf(t, dagmanifest.Manifest{Nodes: map[int][]int{301: {}}})
	for name, tc := range map[string]struct {
		body string
		last *domain.TrackerDependencyGraphSnapshot
	}{
		"recorded membership": {body: "dismantled", last: recorded},
		"unapproved body":     {body: unapproved},
	} {
		t.Run(name, func(t *testing.T) {
			f.tracker.rootBodies[100] = tc.body
			manifests, err := ReadManifests(context.Background(), f.tracker, testRepo(), roots)
			if err != nil {
				t.Fatal(err)
			}
			manifests.RecallMembership(testRepo(), tc.last)
			got, err := CheckAdmission(context.Background(), f.tracker, testRepo(), manifests, 301, "main", nil)
			if err != nil || got.State != StateError || !strings.Contains(got.Reason, "root #100 manifest") {
				t.Fatalf("#301 = %+v, err=%v; want gated by root #100", got, err)
			}
		})
	}
}

func TestRemovingTheLastRootPublishesAFreshEmptySnapshot(t *testing.T) {
	f := newCrossRootFixture(t)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	o := New(resolverFake{tracker: f.tracker}, f.store, Config{Logger: discardLogger(), Clock: func() time.Time { return now }})
	id := dependencyProject().ID
	poll := func() domain.TrackerDependencyGraphObservation {
		t.Helper()
		now = now.Add(time.Minute)
		if err := o.Poll(context.Background()); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		return f.store.observations[id]
	}
	poll()
	f.tracker.rootBodies[100] = "dismantled"
	if got := poll(); got.LastScanError == "" {
		t.Fatal("broken root recorded no scan error")
	}

	f.store.projects[0].Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{}
	// Later cycles keep it current, so it does not expire into a false alarm.
	for range 2 {
		got := poll()
		if got.LastScanError != "" || !got.LastAttemptAt.Equal(now) || got.Snapshot == nil || !got.Snapshot.ObservedAt.Equal(now) {
			t.Fatalf("observation = %+v, want a fresh one at %s", got, now)
		}
		if len(got.Snapshot.Roots) != 0 || len(got.Snapshot.Issues) != 0 {
			t.Fatalf("snapshot = %+v, want empty", got.Snapshot)
		}
		if got.Snapshot.ResolverInputs.Repository == "" || got.Snapshot.ResolverInputs.ExpectedBase == "" {
			t.Fatalf("resolver inputs = %+v", got.Snapshot.ResolverInputs)
		}
	}
}

func TestProjectThatNeverHadRootsGetsNoSnapshot(t *testing.T) {
	f := newCrossRootFixture(t)
	f.store.projects[0].Config.TrackerIntake.DependencyRoots = nil
	if err := f.observer().Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(f.store.observations) != 0 {
		t.Fatalf("observations = %+v, want none", f.store.observations)
	}
}

// Exempting an unrelated candidate must not lift the guard on any other issue
// that no trusted manifest owns.
func TestNonMemberExemptionCoversOnlyTheCandidate(t *testing.T) {
	set := newManifestSet()
	set.invalid[100] = "broken"
	set.nonMember = 999
	if got := set.unverifiedExternal(999); got != "" {
		t.Fatalf("candidate = %q, want exempt", got)
	}
	if got := set.unverifiedExternal(998); !strings.HasPrefix(got, unverifiedExternalReason) {
		t.Fatalf("other unowned issue = %q, want guarded", got)
	}
}
