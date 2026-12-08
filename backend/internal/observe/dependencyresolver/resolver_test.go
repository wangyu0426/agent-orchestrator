package dependencyresolver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestPollReleasesIndependentSiblingsThenChildAfterAllBlockersComplete(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 101}, {Repository: "acme/demo", Number: 102}, {Repository: "acme/demo", Number: 103}}
	tracker.observations[101] = openObservation(101)
	tracker.observations[102] = openObservation(102)
	tracker.observations[103] = openObservation(103, ref(101), ref(102))
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("first Poll: %v", err)
	}
	if got, want := tracker.assignedNumbers(), []int{101, 102}; !equalInts(got, want) {
		t.Fatalf("first assignments = %v, want independent siblings %v", got, want)
	}
	admission, err := CheckAdmission(context.Background(), tracker, testRepo(), 103, "main", nil)
	if err != nil {
		t.Fatalf("CheckAdmission for blocked child: %v", err)
	}
	if admission.State != StateBlocked || len(admission.Blockers) != 2 {
		t.Fatalf("admission = %+v, want BLOCKED by both prerequisites", admission)
	}

	tracker.complete(101, strings.Repeat("a", 40))
	tracker.complete(102, strings.Repeat("b", 40))
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("second Poll: %v", err)
	}
	if got, want := tracker.assignedNumbers(), []int{101, 102, 103}; !equalInts(got, want) {
		t.Fatalf("assignments after prerequisites complete = %v, want %v", got, want)
	}
	admission, err = CheckAdmission(context.Background(), tracker, testRepo(), 103, "main", nil)
	if err != nil {
		t.Fatalf("CheckAdmission for ready child: %v", err)
	}
	if admission.State != StateReady || !containsString(admission.RequiredMergeCommits, strings.Repeat("a", 40)) || !containsString(admission.RequiredMergeCommits, strings.Repeat("b", 40)) {
		t.Fatalf("admission = %+v, want READY with both merged commits", admission)
	}
}

func TestBuildRootSnapshotPreservesSubIssueTreePolicies(t *testing.T) {
	tests := []struct {
		name          string
		setup         func(*resolverFakeTracker)
		wantChildren  int
		wantParents   int
		wantErrorText string
	}{
		{
			name: "ordinary tree counts",
			setup: func(tracker *resolverFakeTracker) {
				tracker.children[100] = []ports.GitHubIssueReference{ref(101), ref(102)}
				tracker.children[101] = []ports.GitHubIssueReference{ref(103)}
				for _, issue := range []int{101, 102, 103} {
					tracker.observations[issue] = openObservation(issue)
				}
			},
			wantChildren: 3,
			wantParents:  3,
		},
		{
			name: "depth eight boundary",
			setup: func(tracker *resolverFakeTracker) {
				for issue := 100; issue < 108; issue++ {
					tracker.children[issue] = []ports.GitHubIssueReference{ref(issue + 1)}
					tracker.observations[issue+1] = openObservation(issue + 1)
				}
			},
			wantChildren: 8,
			wantParents:  8,
		},
		{
			name: "depth nine rejected",
			setup: func(tracker *resolverFakeTracker) {
				for issue := 100; issue < 109; issue++ {
					tracker.children[issue] = []ports.GitHubIssueReference{ref(issue + 1)}
				}
			},
			wantErrorText: "sub-issue tree exceeds maximum depth 8",
		},
		{
			name: "multiple parents rejected",
			setup: func(tracker *resolverFakeTracker) {
				tracker.children[100] = []ports.GitHubIssueReference{ref(101), ref(102)}
				tracker.children[101] = []ports.GitHubIssueReference{ref(103)}
				tracker.children[102] = []ports.GitHubIssueReference{ref(103)}
			},
			wantErrorText: "issue #103 appears under multiple parents #101 and #102",
		},
		{
			name: "foreign repository rejected",
			setup: func(tracker *resolverFakeTracker) {
				tracker.children[100] = []ports.GitHubIssueReference{{Repository: "other/repo", Number: 101}}
			},
			wantErrorText: "unsupported or malformed child reference other/repo#101",
		},
		{
			name: "root cycle rejected before depth",
			setup: func(tracker *resolverFakeTracker) {
				tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
				tracker.children[101] = []ports.GitHubIssueReference{ref(100)}
			},
			wantErrorText: "sub-issue tree contains its own root #100",
		},
		{
			name: "tracker failure keeps parent context",
			setup: func(tracker *resolverFakeTracker) {
				tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
				tracker.subIssueErrors[101] = errors.New("read denied")
			},
			wantErrorText: "list sub-issues under #101: read denied",
		},
		{
			name: "500 issue cap boundary",
			setup: func(tracker *resolverFakeTracker) {
				for issue := 101; issue < 100+domain.MaxTrackerDependencyIssuesPerRoot; issue++ {
					tracker.children[100] = append(tracker.children[100], ref(issue))
					tracker.observations[issue] = openObservation(issue)
				}
			},
			wantChildren: domain.MaxTrackerDependencyIssuesPerRoot - 1,
			wantParents:  domain.MaxTrackerDependencyIssuesPerRoot - 1,
		},
		{
			name: "500 children exceed root-inclusive cap",
			setup: func(tracker *resolverFakeTracker) {
				for issue := 101; issue <= 100+domain.MaxTrackerDependencyIssuesPerRoot; issue++ {
					tracker.children[100] = append(tracker.children[100], ref(issue))
				}
			},
			wantErrorText: "sub-issue tree exceeds maximum of 500 issues",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracker := newResolverFakeTracker()
			test.setup(tracker)
			snapshot, err := buildRootSnapshot(context.Background(), tracker, testRepo(), 100, tracker.issues[100], "main", "snapshot")
			if test.wantErrorText != "" {
				if err == nil || err.Error() != test.wantErrorText {
					t.Fatalf("buildRootSnapshot error = %v, want %q", err, test.wantErrorText)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildRootSnapshot: %v", err)
			}
			if len(snapshot.children) != test.wantChildren || len(snapshot.parentByChild) != test.wantParents || len(snapshot.graph) != test.wantChildren {
				t.Fatalf("snapshot counts: children=%d parents=%d observations=%d, want %d/%d/%d", len(snapshot.children), len(snapshot.parentByChild), len(snapshot.graph), test.wantChildren, test.wantParents, test.wantChildren)
			}
		})
	}
}

type fencedReleaseResolverStore struct {
	*resolverFakeStore
	fencedIssue int
	gateCalls   int
}

func (s *fencedReleaseResolverStore) AcquireTrackerDependencyGraphIssueGate(_ context.Context, _ string, issue int, _ string) (func(), bool, error) {
	s.gateCalls++
	return func() {}, issue != s.fencedIssue, nil
}

func TestResolverSkipsReleaseWhenPublicationGateFencesReadyIssue(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.observations[101] = openObservation(101)
	store := &fencedReleaseResolverStore{
		resolverFakeStore: &resolverFakeStore{projects: []domain.ProjectRecord{dependencyProject()}},
		fencedIssue:       101,
	}
	observer := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if store.gateCalls != 1 || len(tracker.addAttempts) != 0 || len(tracker.assignments) != 0 {
		t.Fatalf("release gate calls=%d add attempts=%v assignments=%v", store.gateCalls, tracker.addAttempts, tracker.assignments)
	}
}

type markerRootFenceResolverStore struct {
	*resolverFakeStore
	rootIssue int
	marker    string
	calls     int
	body      string
}

func (s *markerRootFenceResolverStore) IsTrackerDependencyGraphRootFenced(_ context.Context, _ string, rootIssue int, issueBody string) (bool, error) {
	s.calls++
	s.body = issueBody
	return rootIssue == s.rootIssue && strings.Contains(issueBody, s.marker), nil
}

type issueFenceResolverStore struct {
	*resolverFakeStore
	fencedIssues map[int]bool
}

func (s *issueFenceResolverStore) IsTrackerDependencyGraphIssueFenced(_ context.Context, _ string, issue int, _ string) (bool, error) {
	return s.fencedIssues[issue], nil
}

func TestResolverFencesUnresolvedCreateMarkerRootAndDoesNotPublishItsChildren(t *testing.T) {
	tracker := newResolverFakeTracker()
	marker := domain.TrackerDependencyGraphIssueCreationMarker("legacy-operation", "root")
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, Title: "Root", State: "open", Body: "description\n" + marker}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.observations[101] = openObservation(101)
	store := &markerRootFenceResolverStore{
		resolverFakeStore: &resolverFakeStore{projects: []domain.ProjectRecord{dependencyProject()}},
		rootIssue:         100, marker: marker,
	}
	observer := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if store.calls != 1 || store.body != tracker.issues[100].Body {
		t.Fatalf("root marker fence calls=%d body=%q, want one check with root issue body", store.calls, store.body)
	}
	if tracker.listCalls == 0 || len(tracker.assignments) != 0 || store.observations["demo"].Snapshot != nil || store.observations["demo"].LastScanError == "" {
		t.Fatalf("resolver processed or published fenced root: listCalls=%d assignments=%v observation=%#v", tracker.listCalls, tracker.assignments, store.observations["demo"])
	}
}

func TestPollReleasesIndependentRootWhileKeepingSnapshotIncompleteForFencedRoot(t *testing.T) {
	project := dependencyProject()
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
		{Issue: 100, ReleaseAssignee: "alice"},
		{Issue: 200, ReleaseAssignee: "alice"},
	}
	tracker := newResolverFakeTracker()
	marker := domain.TrackerDependencyGraphIssueCreationMarker("legacy-operation", "root")
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, Title: "Quarantined root", State: "open", Body: "description\n" + marker}
	tracker.issues[101] = ports.GitHubDependencyIssue{Number: 101, Title: "Quarantined child", State: "open"}
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, Title: "Independent root", State: "open"}
	tracker.issues[201] = ports.GitHubDependencyIssue{Number: 201, Title: "Independent task", State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
	tracker.observations[101] = openObservation(101)
	tracker.observations[201] = openObservation(201)
	lastGood := &domain.TrackerDependencyGraphSnapshot{SnapshotID: "last-good"}
	store := &markerRootFenceResolverStore{
		resolverFakeStore: &resolverFakeStore{
			projects: []domain.ProjectRecord{project},
			observations: map[string]domain.TrackerDependencyGraphObservation{
				"demo": {Snapshot: lastGood},
			},
		},
		rootIssue: 100, marker: marker,
	}
	observer := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{201}) {
		t.Fatalf("assignments = %v, want only independent root's ready child #201; observation=%#v listCalls=%d fenceCalls=%d", got, store.observations["demo"], tracker.listCalls, store.calls)
	}
	observation := store.observations["demo"]
	if observation.Snapshot == nil || observation.Snapshot.SnapshotID != "last-good" || observation.LastScanError == "" {
		t.Fatalf("fenced project snapshot = %#v, want last-good snapshot retained and scan marked incomplete", observation)
	}
}

func TestPollKeepsRootBlockedWhenItsDependencyGraphOverlapsFencedRoot(t *testing.T) {
	project := dependencyProject()
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
		{Issue: 100, ReleaseAssignee: "alice"},
		{Issue: 200, ReleaseAssignee: "alice"},
	}
	tracker := newResolverFakeTracker()
	marker := domain.TrackerDependencyGraphIssueCreationMarker("legacy-operation", "root")
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, Title: "Quarantined root", State: "open", Body: "description\n" + marker}
	tracker.issues[101] = ports.GitHubDependencyIssue{Number: 101, Title: "Quarantined prerequisite", State: "closed", StateReason: "completed"}
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, Title: "Dependent root", State: "open"}
	tracker.issues[201] = ports.GitHubDependencyIssue{Number: 201, Title: "Dependent task", State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
	tracker.observations[101] = ports.GitHubDependencyObservation{
		Issue:      tracker.issues[101],
		Completion: ports.GitHubCompletionEvidence{Completed: true, Reason: "closed as completed"},
	}
	tracker.observations[201] = openObservation(201, ref(101))
	store := &markerRootFenceResolverStore{
		resolverFakeStore: &resolverFakeStore{projects: []domain.ProjectRecord{project}},
		rootIssue:         100, marker: marker,
	}
	observer := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(tracker.assignments) != 0 {
		t.Fatalf("assignments = %v, want no release through a dependency graph overlapping fenced issue #101", tracker.assignments)
	}
	observation := store.observations["demo"]
	if observation.Snapshot != nil || observation.LastScanError == "" {
		t.Fatalf("fenced project snapshot = %#v, want no incomplete complete-snapshot publication", observation)
	}
}

func TestPollPropagatesUnsafeRootOverlapToFixedPoint(t *testing.T) {
	project := dependencyProject()
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
		{Issue: 100, ReleaseAssignee: "alice"},
		{Issue: 200, ReleaseAssignee: "alice"},
		{Issue: 300, ReleaseAssignee: "alice"},
	}
	tracker := newResolverFakeTracker()
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, Title: "Unsafe root A", State: "open"}
	tracker.issues[101] = ports.GitHubDependencyIssue{Number: 101, Title: "Fenced child A", State: "open"}
	tracker.issues[102] = ports.GitHubDependencyIssue{Number: 102, Title: "Shared completed prerequisite", State: "closed", StateReason: "completed"}
	tracker.issues[200] = ports.GitHubDependencyIssue{Number: 200, Title: "Overlapping root B", State: "open"}
	tracker.issues[300] = ports.GitHubDependencyIssue{Number: 300, Title: "Independent root C", State: "open"}
	tracker.children[100] = []ports.GitHubIssueReference{ref(101), ref(102)}
	tracker.children[200] = []ports.GitHubIssueReference{ref(201)}
	tracker.children[300] = []ports.GitHubIssueReference{ref(301)}
	tracker.observations[101] = openObservation(101)
	tracker.observations[102] = ports.GitHubDependencyObservation{
		Issue:      tracker.issues[102],
		Completion: ports.GitHubCompletionEvidence{Completed: true, Reason: "closed as completed"},
	}
	tracker.observations[201] = openObservation(201, ref(102))
	tracker.observations[301] = openObservation(301)
	lastGood := &domain.TrackerDependencyGraphSnapshot{SnapshotID: "last-good"}
	store := &issueFenceResolverStore{
		resolverFakeStore: &resolverFakeStore{
			projects: []domain.ProjectRecord{project},
			observations: map[string]domain.TrackerDependencyGraphObservation{
				"demo": {Snapshot: lastGood},
			},
		},
		fencedIssues: map[int]bool{101: true},
	}
	observer := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{301}) {
		t.Fatalf("assignments = %v, want only independent root C child #301; A/B must be unsafe after overlap propagation", got)
	}
	observation := store.observations["demo"]
	if observation.Snapshot == nil || observation.Snapshot.SnapshotID != "last-good" || observation.LastScanError == "" {
		t.Fatalf("overlapping fenced roots replaced the last-good snapshot or were reported complete: %#v", observation)
	}
}

func TestPollPersistsCompleteGraphFromResolverClassificationAndRetainsItOnFailure(t *testing.T) {
	const mergeSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.children[101] = []ports.GitHubIssueReference{ref(102)}
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, Title: "Root", State: "open"}
	tracker.issues[101] = ports.GitHubDependencyIssue{Number: 101, Title: "Completed child", State: "closed", StateReason: "completed"}
	tracker.observations[101] = ports.GitHubDependencyObservation{
		Issue:      ports.GitHubDependencyIssue{Number: 101, Title: "Completed child", State: "closed", StateReason: "completed"},
		Completion: ports.GitHubCompletionEvidence{Completed: true, Reason: "linked pull request merged", PRNumber: 17, MergeCommitSHA: mergeSHA},
	}
	tracker.observations[102] = openObservation(102, ref(103))
	tracker.observations[102] = ports.GitHubDependencyObservation{
		Issue:     ports.GitHubDependencyIssue{Number: 102, Title: "Undispatched child", State: "open"},
		BlockedBy: []ports.GitHubIssueReference{ref(103)},
	}
	tracker.observations[103] = openObservation(103)
	store := &resolverFakeStore{
		projects: []domain.ProjectRecord{dependencyProject()},
		sessions: []domain.SessionRecord{{ID: "prerequisite-session", ProjectID: "demo", IssueID: "github:acme/demo#103"}},
	}
	o := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	o.clock = func() time.Time { return now }

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(tracker.assignments) != 0 {
		t.Fatalf("assigned issues = %v, want none because #102 is blocked", tracker.assignments)
	}
	if store.observations["demo"].Snapshot == nil {
		t.Fatal("complete graph snapshot was not persisted")
	}
	snapshot := store.observations["demo"].Snapshot
	if snapshot.SnapshotID != now.Format(time.RFC3339Nano) || len(snapshot.Issues) != 3 || len(snapshot.Edges) != 3 {
		t.Fatalf("snapshot shape = id:%q issues:%d edges:%d", snapshot.SnapshotID, len(snapshot.Issues), len(snapshot.Edges))
	}
	wantInputs := domain.TrackerDependencyGraphResolverInputs{
		Repository: "acme/demo", DefaultBranch: "main", ExpectedBase: "main",
		NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
	}
	if snapshot.ResolverInputs != wantInputs {
		t.Fatalf("resolver inputs = %#v, want %#v", snapshot.ResolverInputs, wantInputs)
	}
	byNumber := make(map[int]domain.TrackerDependencyGraphIssue, len(snapshot.Issues))
	for _, issue := range snapshot.Issues {
		byNumber[issue.Number] = issue
	}
	if got := byNumber[101].ResolverState; got != domain.TrackerDependencyGraphDone || byNumber[101].Completion.PRNumber != 17 || byNumber[101].Completion.MergeCommitSHA != mergeSHA {
		t.Fatalf("completed issue evidence = %#v", byNumber[101])
	}
	if got := byNumber[102]; got.ResolverState != domain.TrackerDependencyGraphBlocked || len(got.SessionIDs) != 0 || len(got.BlockedBy) != 1 || got.BlockedBy[0] != 103 || got.Reason != "explicit prerequisites are not complete" {
		t.Fatalf("blocked undispatched child = %#v", got)
	}
	if got := byNumber[103]; got.Scope != domain.TrackerDependencyGraphPrerequisite || got.ResolverState != domain.TrackerDependencyGraphRunning || len(got.SessionIDs) != 1 || got.SessionIDs[0] != "prerequisite-session" {
		t.Fatalf("linked running prerequisite = %#v", got)
	}

	previousSnapshotID := snapshot.SnapshotID
	now = now.Add(time.Minute)
	tracker.observationErrors = map[int]error{102: errors.New("observation unavailable")}
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after observation failure: %v", err)
	}
	failed := store.observations["demo"]
	if failed.Snapshot == nil || failed.Snapshot.SnapshotID != previousSnapshotID || failed.LastScanError == "" || !failed.LastAttemptAt.Equal(now) {
		t.Fatalf("failed scan replaced or failed to mark last-good snapshot: %#v", failed)
	}
}

func TestPollRecordsEachProjectGraphAtObservationCompletion(t *testing.T) {
	base := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	current := base
	tracker := newResolverFakeTracker()
	tracker.observations[100] = openObservation(100)
	tracker.afterListSubIssues = func(int) {
		current = current.Add(6 * time.Minute)
	}
	first := dependencyProject()
	second := dependencyProject()
	second.ID = "second"
	store := &resolverFakeStore{projects: []domain.ProjectRecord{first, second}}
	o := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	o.clock = func() time.Time { return current }

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	for i, projectID := range []string{"demo", "second"} {
		wantObservedAt := base.Add(time.Duration(i+1) * 6 * time.Minute)
		observation := store.observations[projectID]
		if observation.Snapshot == nil || !observation.Snapshot.ObservedAt.Equal(wantObservedAt) {
			t.Fatalf("%s snapshot observed_at = %v, want %v", projectID, observation.Snapshot, wantObservedAt)
		}
		if !observation.LastAttemptAt.Equal(wantObservedAt) {
			t.Fatalf("%s last_attempt_at = %s, want snapshot save time %s", projectID, observation.LastAttemptAt, wantObservedAt)
		}
	}
	secondSnapshot := store.observations["second"].Snapshot
	if age := current.Sub(secondSnapshot.ObservedAt); age < 0 || age > 10*time.Minute {
		t.Fatalf("latest project snapshot age = %s at scan completion, want within freshness window", age)
	}
}

func TestPollGraphMarksConfiguredRootPrerequisiteAsNonDispatchable(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.observations[100] = openObservation(100)
	tracker.observations[101] = openObservation(101, ref(100))
	store := &resolverFakeStore{projects: []domain.ProjectRecord{dependencyProject()}}
	o := New(resolverFake{tracker: tracker}, store, Config{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		FailureBackoff: time.Second,
	})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(tracker.assignments) != 0 {
		t.Fatalf("assigned issues = %v, want none while child is blocked by the configured root", tracker.assignments)
	}
	snapshot := store.observations["demo"].Snapshot
	if snapshot == nil {
		t.Fatal("complete graph snapshot was not persisted")
	}
	byNumber := make(map[int]domain.TrackerDependencyGraphIssue, len(snapshot.Issues))
	for _, issue := range snapshot.Issues {
		byNumber[issue.Number] = issue
	}
	root := byNumber[100]
	if root.Scope != domain.TrackerDependencyGraphRootScope || root.ResolverState != domain.TrackerDependencyGraphReady || root.ReleaseEligible {
		t.Fatalf("configured root prerequisite = %#v", root)
	}
	child := byNumber[101]
	if child.ResolverState != domain.TrackerDependencyGraphBlocked || child.ReleaseEligible || child.Reason != "explicit prerequisites are not complete" || !containsString(child.Blockers, "#100:READY") {
		t.Fatalf("child classification differs from resolver result: %#v", child)
	}
}

func TestPollGraphUsesCompletedConfiguredRootAsPrerequisiteAndReleasesChild(t *testing.T) {
	const mergeSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	tracker.issues[100] = ports.GitHubDependencyIssue{Number: 100, Title: "Completed root", State: "closed", StateReason: "completed"}
	tracker.observations[100] = ports.GitHubDependencyObservation{
		Issue:      ports.GitHubDependencyIssue{Number: 100, Title: "Completed root", State: "closed", StateReason: "completed"},
		Completion: ports.GitHubCompletionEvidence{Completed: true, Reason: "linked pull request merged", PRNumber: 17, MergeCommitSHA: mergeSHA},
	}
	tracker.observations[101] = openObservation(101, ref(100))
	store := &resolverFakeStore{projects: []domain.ProjectRecord{dependencyProject()}}
	o := New(resolverFake{tracker: tracker}, store, Config{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		FailureBackoff: time.Second,
	})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101}) {
		t.Fatalf("assigned issues = %v, want completed root to unblock and release #101", got)
	}
	snapshot := store.observations["demo"].Snapshot
	if snapshot == nil {
		t.Fatal("complete graph snapshot was not persisted")
	}
	byNumber := make(map[int]domain.TrackerDependencyGraphIssue, len(snapshot.Issues))
	for _, issue := range snapshot.Issues {
		byNumber[issue.Number] = issue
	}
	root := byNumber[100]
	if root.Scope != domain.TrackerDependencyGraphRootScope || root.ResolverState != domain.TrackerDependencyGraphDone || root.ReleaseEligible || !root.Completion.Completed || root.Completion.PRNumber != 17 || root.Completion.MergeCommitSHA != mergeSHA {
		t.Fatalf("completed configured root prerequisite = %#v", root)
	}
	child := byNumber[101]
	if child.ResolverState != domain.TrackerDependencyGraphReady || !child.ReleaseEligible || child.Reason != "all explicit prerequisites are complete" {
		t.Fatalf("released child classification = %#v", child)
	}
}

func TestSafeScanErrorRedactsCredentials(t *testing.T) {
	got := safeScanError(errors.New(`authorization: Bearer abc.def token=ghp_abcdefghijklmnopqrstuvwxyz123456 response={"access_token":"secret-value","password": "private-value"}; Authorization: Basic dXNlcjpwYXNz`))
	for _, secret := range []string{"abc.def", "ghp_abcdefghijklmnopqrstuvwxyz123456", "secret-value", "private-value", "dXNlcjpwYXNz"} {
		if strings.Contains(got, secret) {
			t.Fatalf("safe scan error = %q, still contains %q", got, secret)
		}
	}
	if !strings.Contains(got, "[redacted]") {
		t.Fatalf("safe scan error = %q, want credential values redacted", got)
	}
	if !strings.Contains(got, "Authorization: [redacted]") {
		t.Fatalf("safe scan error = %q, want the full Basic authorization value redacted", got)
	}
}

func TestPollDoesNotTreatRootMembershipAsDependencyAndFailsClosedOnCycle(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 101}}
	tracker.observations[101] = openObservation(101)
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll independent child: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101}) {
		t.Fatalf("assigned = %v, want child ready despite open root", got)
	}

	cycleTracker := newResolverFakeTracker()
	cycleTracker.children[100] = []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 201}}
	cycleTracker.observations[201] = openObservation(201, ref(202))
	cycleTracker.observations[202] = openObservation(202, ref(201))
	cycleObserver := newTestObserver(cycleTracker, []domain.ProjectRecord{dependencyProject()})
	if err := cycleObserver.Poll(context.Background()); err != nil {
		t.Fatalf("Poll cycle: %v", err)
	}
	if got := cycleTracker.assignedNumbers(); len(got) != 0 {
		t.Fatalf("cycle assignments = %v, want none", got)
	}
}

func TestPollDoesNotReleaseSuccessorAfterMergedBlockerIsReopened(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101), ref(102)}
	tracker.observations[101] = openObservation(101)
	tracker.observations[102] = openObservation(102, ref(101))
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("initial Poll: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101}) {
		t.Fatalf("initial assignments = %v, want only prerequisite #101", got)
	}

	tracker.complete(101, strings.Repeat("a", 40))
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after blocker completion: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101, 102}) {
		t.Fatalf("assignments after completion = %v, want #102 released", got)
	}

	// A new successor appears after #101 was completed, then GitHub reports
	// that #101 has been reopened while its historical merge evidence remains.
	tracker.children[100] = append(tracker.children[100], ref(103))
	blocker := tracker.observations[101]
	blocker.Issue.State = "open"
	blocker.Issue.StateReason = "reopened"
	tracker.observations[101] = blocker
	tracker.observations[103] = openObservation(103, ref(101))
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after blocker reopened: %v", err)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101, 102}) {
		t.Fatalf("assignments after blocker reopened = %v, want no release for #103", got)
	}
}

func TestPollReleasesSuccessorWhenMergedBlockerHasActiveSession(t *testing.T) {
	const mergedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101), ref(102)}
	tracker.observations[101] = openObservation(101)
	tracker.complete(101, mergedSHA)
	blocker := tracker.observations[101]
	blocker.Completion.PRNumber = 99
	tracker.observations[101] = blocker
	tracker.observations[102] = openObservation(102, ref(101))
	store := &resolverFakeStore{
		projects: []domain.ProjectRecord{dependencyProject()},
		sessions: []domain.SessionRecord{{ID: "blocker-session", ProjectID: "demo", IssueID: "github:acme/demo#101"}},
	}
	o := New(resolverFake{tracker: tracker}, store, Config{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		FailureBackoff: time.Second,
	})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got, want := tracker.assignedNumbers(), []int{102}; !equalInts(got, want) {
		t.Fatalf("assignments = %v, want merged blocker #101 skipped and successor #102 released", got)
	}

	admission, err := CheckAdmission(context.Background(), tracker, testRepo(), 102, "main", activeIssues(store.sessions))
	if err != nil {
		t.Fatalf("CheckAdmission: %v", err)
	}
	if admission.State != StateReady || !containsString(admission.RequiredMergeCommits, mergedSHA) {
		t.Fatalf("admission = %+v, want READY with prerequisite merge SHA despite active blocker session", admission)
	}
}

func TestCheckAdmissionKeepsRunningSuccessorAndReportsReopenedBlockerConflict(t *testing.T) {
	tracker := newResolverFakeTracker()
	blocker := openObservation(101)
	blocker.Issue.StateReason = "reopened"
	blocker.Completion = ports.GitHubCompletionEvidence{Completed: true, Reason: "linked PR merged", MergeCommitSHA: strings.Repeat("a", 40)}
	tracker.observations[101] = blocker
	tracker.observations[103] = openObservation(103, ref(101))

	result, err := CheckAdmission(context.Background(), tracker, testRepo(), 103, "main", map[string]bool{"acme/demo#103": true})
	if err != nil {
		t.Fatalf("CheckAdmission: %v", err)
	}
	if result.State != StateRunning || !strings.Contains(result.Reason, "dependency conflict") || !strings.Contains(result.Reason, "reopened") {
		t.Fatalf("admission = %+v, want running successor with reopened-blocker conflict", result)
	}
}

func TestPollSingleFlightSkipsOverlappingScan(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 101}}
	tracker.observations[101] = openObservation(101)
	tracker.entered = make(chan struct{}, 1)
	tracker.unblock = make(chan struct{})
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})

	done := make(chan error, 1)
	go func() { done <- o.Poll(context.Background()) }()
	<-tracker.entered
	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("overlapping Poll: %v", err)
	}
	close(tracker.unblock)
	if err := <-done; err != nil {
		t.Fatalf("first Poll: %v", err)
	}
	if got := tracker.listCalls; got != 2 {
		t.Fatalf("sub-issue calls = %d, want one root scan (root plus child list)", got)
	}
	if got := tracker.assignedNumbers(); !equalInts(got, []int{101}) {
		t.Fatalf("assignments = %v, want one release", got)
	}
}

func TestPollStopsRootReleaseAttemptsAfterAssignmentFailure(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 101}, {Repository: "acme/demo", Number: 102}}
	tracker.observations[101] = openObservation(101)
	tracker.observations[102] = openObservation(102)
	tracker.addErr = errors.New("assignment denied")
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := tracker.addAttempts; len(got) != 1 {
		t.Fatalf("assignment attempts = %v, want one attempt before root backoff", got)
	}
}

func TestPollDefersReleaseWhenAnotherAssigneeOwnsIssue(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	observation := openObservation(101)
	observation.Issue.Assignees = []string{"bob"}
	tracker.observations[101] = observation
	var logs bytes.Buffer
	o := New(resolverFake{tracker: tracker}, &resolverFakeStore{projects: []domain.ProjectRecord{dependencyProject()}}, Config{
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(tracker.addAttempts) != 0 || len(tracker.assignments) != 0 {
		t.Fatalf("assignment attempts=%v assignments=%v, want no release over existing ownership", tracker.addAttempts, tracker.assignments)
	}
	if !strings.Contains(logs.String(), "ownership conflict") || !strings.Contains(logs.String(), "bob") {
		t.Fatalf("logs = %q, want ownership conflict diagnostic naming existing assignee", logs.String())
	}
}

func TestPollLeavesAlreadyAssignedReleaseAssigneeUnchanged(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.children[100] = []ports.GitHubIssueReference{ref(101)}
	observation := openObservation(101)
	observation.Issue.Assignees = []string{"alice", "bob"}
	tracker.observations[101] = observation
	o := newTestObserver(tracker, []domain.ProjectRecord{dependencyProject()})

	if err := o.Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(tracker.addAttempts) != 0 || len(tracker.assignments) != 0 {
		t.Fatalf("assignment attempts=%v assignments=%v, want already-assigned target to be idempotent", tracker.addAttempts, tracker.assignments)
	}
}

func TestCheckAdmissionHonorsNoPRCompletionPolicy(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.observations[101] = ports.GitHubDependencyObservation{
		Issue:      ports.GitHubDependencyIssue{Number: 101, State: "closed", StateReason: "completed"},
		Completion: ports.GitHubCompletionEvidence{Completed: true, Reason: "closed as completed without a PR"},
	}
	result, err := CheckAdmissionWithPolicy(context.Background(), tracker, testRepo(), 101, "main", nil, domain.TrackerNoPRCompletionNever)
	if err != nil {
		t.Fatalf("CheckAdmissionWithPolicy: %v", err)
	}
	if result.State != StateError || !strings.Contains(result.Reason, "no-PR completion is disabled") {
		t.Fatalf("result = %+v, want ERROR under never policy", result)
	}
	result, err = CheckAdmission(context.Background(), tracker, testRepo(), 101, "main", nil)
	if err != nil {
		t.Fatalf("CheckAdmission default policy: %v", err)
	}
	if result.State != StateDone {
		t.Fatalf("default policy result = %+v, want DONE for completed no-PR issue", result)
	}
}

func TestCheckAdmissionReportsChangedBlockersWithoutCancellingRunningWork(t *testing.T) {
	tracker := newResolverFakeTracker()
	tracker.observations[101] = openObservation(101)
	tracker.observations[103] = openObservation(103, ref(101))
	result, err := CheckAdmission(context.Background(), tracker, testRepo(), 103, "main", map[string]bool{"acme/demo#103": true})
	if err != nil {
		t.Fatalf("CheckAdmission: %v", err)
	}
	if result.State != StateRunning || len(result.Blockers) != 1 || !strings.Contains(result.Reason, "active work remains running") {
		t.Fatalf("result = %+v, want RUNNING with a reported dependency conflict", result)
	}
}

type resolverFakeStore struct {
	projects     []domain.ProjectRecord
	sessions     []domain.SessionRecord
	observations map[string]domain.TrackerDependencyGraphObservation
}

func (s *resolverFakeStore) ListProjects(context.Context) ([]domain.ProjectRecord, error) {
	return s.projects, nil
}

func (s *resolverFakeStore) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return s.sessions, nil
}

func (s *resolverFakeStore) SaveTrackerDependencyGraphSnapshot(_ context.Context, projectID string, snapshot domain.TrackerDependencyGraphSnapshot) error {
	if s.observations == nil {
		s.observations = make(map[string]domain.TrackerDependencyGraphObservation)
	}
	s.observations[projectID] = domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: snapshot.ObservedAt}
	return nil
}

func (s *resolverFakeStore) RecordTrackerDependencyGraphFailure(_ context.Context, projectID string, attemptedAt time.Time, safeError string) error {
	if s.observations == nil {
		s.observations = make(map[string]domain.TrackerDependencyGraphObservation)
	}
	observation := s.observations[projectID]
	observation.LastAttemptAt = attemptedAt
	observation.LastScanError = safeError
	s.observations[projectID] = observation
	return nil
}

type resolverFake struct{ tracker ports.Tracker }

func (r resolverFake) Resolve(domain.TrackerProvider) (ports.Tracker, error) { return r.tracker, nil }

type resolverFakeTracker struct {
	ports.Tracker
	children           map[int][]ports.GitHubIssueReference
	issues             map[int]ports.GitHubDependencyIssue
	observations       map[int]ports.GitHubDependencyObservation
	subIssueErrors     map[int]error
	assignments        []int
	addAttempts        []int
	observationErrors  map[int]error
	listCalls          int
	afterListSubIssues func(int)
	entered            chan struct{}
	unblock            chan struct{}
	addErr             error
}

func newResolverFakeTracker() *resolverFakeTracker {
	return &resolverFakeTracker{
		children:       map[int][]ports.GitHubIssueReference{},
		issues:         map[int]ports.GitHubDependencyIssue{100: {Number: 100, State: "open"}},
		observations:   map[int]ports.GitHubDependencyObservation{},
		subIssueErrors: map[int]error{},
	}
}

func (f *resolverFakeTracker) ListSubIssues(_ context.Context, _ domain.TrackerRepo, parent int) ([]ports.GitHubIssueReference, error) {
	f.listCalls++
	if parent == 100 && f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
		<-f.unblock
	}
	if f.afterListSubIssues != nil {
		f.afterListSubIssues(parent)
	}
	if err := f.subIssueErrors[parent]; err != nil {
		return nil, err
	}
	return append([]ports.GitHubIssueReference(nil), f.children[parent]...), nil
}

func (f *resolverFakeTracker) GetParentIssue(_ context.Context, _ domain.TrackerRepo, issue int) (*ports.GitHubIssueReference, error) {
	for parent, children := range f.children {
		for _, child := range children {
			if child.Number == issue {
				return &ports.GitHubIssueReference{Repository: "acme/demo", Number: parent}, nil
			}
		}
	}
	return nil, nil
}

func (f *resolverFakeTracker) GetDependencyIssue(_ context.Context, _ domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, error) {
	value, ok := f.issues[issue]
	if !ok {
		return ports.GitHubDependencyIssue{}, errors.New("missing issue")
	}
	return value, nil
}

func (f *resolverFakeTracker) ObserveDependencyIssue(_ context.Context, _ domain.TrackerRepo, issue int, _ string) (ports.GitHubDependencyObservation, error) {
	if err := f.observationErrors[issue]; err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	value, ok := f.observations[issue]
	if !ok {
		return ports.GitHubDependencyObservation{}, errors.New("missing observation")
	}
	return value, nil
}

func (*resolverFakeTracker) DefaultBranch(context.Context, domain.TrackerRepo) (string, error) {
	return "main", nil
}
func (*resolverFakeTracker) ValidateAssignee(context.Context, domain.TrackerRepo, string) error {
	return nil
}

func (f *resolverFakeTracker) AddAssignee(_ context.Context, _ domain.TrackerRepo, issue int, login string) (ports.GitHubDependencyIssue, error) {
	f.addAttempts = append(f.addAttempts, issue)
	if f.addErr != nil {
		return ports.GitHubDependencyIssue{}, f.addErr
	}
	f.assignments = append(f.assignments, issue)
	observation := f.observations[issue]
	observation.Issue.Assignees = append(observation.Issue.Assignees, login)
	f.observations[issue] = observation
	return observation.Issue, nil
}

func (f *resolverFakeTracker) assignedNumbers() []int {
	return append([]int(nil), f.assignments...)
}

func (f *resolverFakeTracker) complete(issue int, sha string) {
	observation := f.observations[issue]
	observation.Issue.State = "closed"
	observation.Issue.StateReason = "completed"
	observation.Completion = ports.GitHubCompletionEvidence{Completed: true, Reason: "merged", MergeCommitSHA: sha}
	f.observations[issue] = observation
}

func newTestObserver(tracker *resolverFakeTracker, projects []domain.ProjectRecord) *Observer {
	store := &resolverFakeStore{projects: projects}
	return New(resolverFake{tracker: tracker}, store, Config{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		FailureBackoff: time.Second,
	})
}

func dependencyProject() domain.ProjectRecord {
	return domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			DefaultBranch: "main",
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:         true,
				Assignee:        "alice",
				DependencyRoots: []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}},
			},
		},
	}
}

func testRepo() domain.TrackerRepo {
	return domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}
}

func openObservation(issue int, blockers ...ports.GitHubIssueReference) ports.GitHubDependencyObservation {
	return ports.GitHubDependencyObservation{
		Issue:     ports.GitHubDependencyIssue{Number: issue, State: "open"},
		BlockedBy: blockers,
	}
}

func ref(issue int) ports.GitHubIssueReference {
	return ports.GitHubIssueReference{Repository: "acme/demo", Number: issue}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
