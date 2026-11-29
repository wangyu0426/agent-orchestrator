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
	projects []domain.ProjectRecord
	sessions []domain.SessionRecord
}

func (s *resolverFakeStore) ListProjects(context.Context) ([]domain.ProjectRecord, error) {
	return s.projects, nil
}

func (s *resolverFakeStore) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return s.sessions, nil
}

type resolverFake struct{ tracker ports.Tracker }

func (r resolverFake) Resolve(domain.TrackerProvider) (ports.Tracker, error) { return r.tracker, nil }

type resolverFakeTracker struct {
	ports.Tracker
	children     map[int][]ports.GitHubIssueReference
	issues       map[int]ports.GitHubDependencyIssue
	observations map[int]ports.GitHubDependencyObservation
	assignments  []int
	addAttempts  []int
	listCalls    int
	entered      chan struct{}
	unblock      chan struct{}
	addErr       error
}

func newResolverFakeTracker() *resolverFakeTracker {
	return &resolverFakeTracker{
		children:     map[int][]ports.GitHubIssueReference{},
		issues:       map[int]ports.GitHubDependencyIssue{100: {Number: 100, State: "open"}},
		observations: map[int]ports.GitHubDependencyObservation{},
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
	return append([]ports.GitHubIssueReference(nil), f.children[parent]...), nil
}

func (f *resolverFakeTracker) GetDependencyIssue(_ context.Context, _ domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, error) {
	value, ok := f.issues[issue]
	if !ok {
		return ports.GitHubDependencyIssue{}, errors.New("missing issue")
	}
	return value, nil
}

func (f *resolverFakeTracker) ObserveDependencyIssue(_ context.Context, _ domain.TrackerRepo, issue int, _ string) (ports.GitHubDependencyObservation, error) {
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
