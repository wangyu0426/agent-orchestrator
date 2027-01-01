package trackerintake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

func TestPollSpawnsWorkerForEligibleIssue(t *testing.T) {
	store := &fakeStore{
		projects: []domain.ProjectRecord{{
			ID:            "demo",
			RepoOriginURL: "https://github.com/acme/demo.git",
			Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Assignee: "alice",
			}},
		}},
	}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#12"},
		Title:     "Fix login",
		Body:      "The login form submits twice.",
		State:     domain.IssueOpen,
		URL:       "https://github.com/acme/demo/issues/12",
		Labels:    []string{"agent-ready"},
		Assignees: []string{"alice"},
	}}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(spawner.calls) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(spawner.calls))
	}
	call := spawner.calls[0]
	if call.ProjectID != "demo" || call.Kind != domain.KindWorker {
		t.Fatalf("spawn config = %+v", call)
	}
	if call.IssueID != "github:acme/demo#12" {
		t.Fatalf("IssueID = %q, want canonical github id", call.IssueID)
	}
	// Intake spawns have no parent and no schedule, so only an explicit
	// creator keeps telemetry from counting them as user-started.
	if call.CreatedBy != domain.SessionCreatedByAutomation {
		t.Fatalf("CreatedBy = %q, want automation", call.CreatedBy)
	}
	if !strings.Contains(call.Prompt, "Fix login") || !strings.Contains(call.Prompt, "The login form submits twice.") {
		t.Fatalf("prompt missing issue context:\n%s", call.Prompt)
	}
	if len(tracker.filters) != 1 {
		t.Fatalf("tracker filters = %d, want 1", len(tracker.filters))
	}
	if got := tracker.filters[0]; got.State != domain.ListOpen || got.Assignee != "alice" || len(got.Labels) != 0 {
		t.Fatalf("tracker filter = %+v", got)
	}
}

type fencedIntakeStore struct {
	*fakeStore
	marker      string
	fenceCalls  int
	fenceBodies []string
	gateCalls   int
	gateBodies  []string
}

func (s *fencedIntakeStore) IsTrackerDependencyGraphIssueFenced(_ context.Context, _ string, _ int, issueBody string) (bool, error) {
	s.fenceCalls++
	s.fenceBodies = append(s.fenceBodies, issueBody)
	return strings.Contains(issueBody, s.marker), nil
}

func (s *fencedIntakeStore) AcquireTrackerDependencyGraphIssueGate(_ context.Context, _ string, _ int, issueBody string) (func(), bool, error) {
	s.gateCalls++
	s.gateBodies = append(s.gateBodies, issueBody)
	return func() {}, !strings.Contains(issueBody, s.marker), nil
}

type intakePublicationRaceStore struct {
	*fakeStore
	onGate    func()
	gateCalls int
}

func (s *intakePublicationRaceStore) AcquireTrackerDependencyGraphIssueGate(context.Context, string, int, string) (func(), bool, error) {
	s.gateCalls++
	if s.onGate != nil {
		onGate := s.onGate
		s.onGate = nil
		onGate()
	}
	return func() {}, true, nil
}

func TestPollDefersStaleSnapshotAfterDependencyRootPublication(t *testing.T) {
	store := &intakePublicationRaceStore{fakeStore: &fakeStore{projects: []domain.ProjectRecord{{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}}
	store.onGate = func() {
		project := store.projects[0]
		project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}}
		store.projects[0] = project
	}
	tracker := &fakeTracker{issues: []domain.Issue{
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#100"}, Title: "Plan root", State: domain.IssueOpen, Assignees: []string{"alice"}},
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#101"}, Title: "Blocked task", State: domain.IssueOpen, Assignees: []string{"alice"}},
	}}
	spawner := &fakeSpawner{}
	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("stale poll spawned after graph publication: %+v", spawner.calls)
	}
	if store.gateCalls != 2 {
		t.Fatalf("publication gates acquired = %d, want one for each listed issue", store.gateCalls)
	}
}

func TestPollFencesAmbiguousCreatedIssueByMarkerAndKeepsOtherIntake(t *testing.T) {
	marker := domain.TrackerDependencyGraphIssueCreationMarker("active-operation", "new-task")
	store := &fencedIntakeStore{marker: marker, fakeStore: &fakeStore{projects: []domain.ProjectRecord{{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}}
	tracker := &fakeTracker{issues: []domain.Issue{
		{
			ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#12"},
			Title: "Ambiguous create", Body: "new issue\n\n" + marker, State: domain.IssueOpen, Assignees: []string{"alice"},
		},
		{
			ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#13"},
			Title: "Unrelated task", Body: "ordinary issue", State: domain.IssueOpen, Assignees: []string{"alice"},
		},
	}}
	spawner := &fakeSpawner{}
	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if store.fenceCalls != 2 || len(store.fenceBodies) != 2 || store.fenceBodies[0] != "new issue\n\n"+marker || store.fenceBodies[1] != "ordinary issue" {
		t.Fatalf("fence calls=%d bodies=%q, want both issue bodies checked", store.fenceCalls, store.fenceBodies)
	}
	if store.gateCalls != 1 || len(store.gateBodies) != 1 || store.gateBodies[0] != "ordinary issue" {
		t.Fatalf("gate calls=%d bodies=%q, want only unrelated issue to reach spawn gate", store.gateCalls, store.gateBodies)
	}
	if len(spawner.calls) != 1 || spawner.calls[0].IssueID != "github:acme/demo#13" {
		t.Fatalf("spawn calls=%+v, want only unrelated issue #13", spawner.calls)
	}
}

func TestPollDependencyGateRejectsManualAssignmentUntilBlockerCompletes(t *testing.T) {
	const mergedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := newScheduledFakeStore([]domain.ProjectRecord{{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{DefaultBranch: "main", TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Assignee: "alice",
			DependencyRoots: []domain.TrackerDependencyRoot{approvedRoot100()},
		}},
	}}, domain.TrackerScheduledIntake{
		ID: "sched_dependency", ProjectID: "demo", IssueID: "github:acme/demo#101",
		NotBefore: time.Now().Add(-time.Hour), Status: domain.TrackerScheduledIntakeScheduled,
		AssignmentAssignee: "alice", AssignmentConfirmed: true, Harness: domain.HarnessCodex,
	})
	tracker := &dependencyAdmissionTracker{
		fakeTracker: &fakeTracker{issues: []domain.Issue{
			{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#100"}, State: domain.IssueOpen, Assignees: []string{"alice"}},
			{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#101"}, State: domain.IssueOpen, Assignees: []string{"alice"}},
		}},
		observations: map[int]ports.GitHubDependencyObservation{
			101: {Issue: ports.GitHubDependencyIssue{Number: 101, State: "open", Assignees: []string{"alice"}}, BlockedBy: []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 99}}},
			99:  {Issue: ports.GitHubDependencyIssue{Number: 99, State: "open"}},
		},
	}
	spawner := &fakeSpawner{}
	observer := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()})

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll while blocker is open: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("spawn calls while manually assigned issue is blocked = %d, want 0", len(spawner.calls))
	}

	if got := store.getSchedule("sched_dependency"); !strings.Contains(got.StatusReason, "dependency gate") {
		t.Fatalf("schedule did not record dependency block: %+v", got)
	}
	blocker := tracker.observations[99]
	blocker.Issue.State = "closed"
	blocker.Issue.StateReason = "completed"
	blocker.Completion = ports.GitHubCompletionEvidence{Completed: true, PRNumber: 1001, MergeCommitSHA: mergedSHA}
	tracker.observations[99] = blocker
	// A verified merge is authoritative completion even if its AO session row
	// has not yet been terminated. The successor remains independently eligible.
	store.sessions = []domain.SessionRecord{{ID: "blocker-session", ProjectID: "demo", IssueID: "github:acme/demo#99"}}
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after blocker merge with active session: %v", err)
	}
	if len(spawner.calls) != 1 {
		t.Fatalf("spawn calls after blocker merge = %d, want 1", len(spawner.calls))
	}
	call := spawner.calls[0]
	if !call.RequireFreshDefaultBranch || call.RequiredBaseBranch != "main" || len(call.RequiredBaseCommits) != 1 || call.RequiredBaseCommits[0] != mergedSHA {
		t.Fatalf("spawn base verification = fresh:%v branch:%q commits:%v, want expected branch and merged prerequisite pinned", call.RequireFreshDefaultBranch, call.RequiredBaseBranch, call.RequiredBaseCommits)
	}
}

func TestPollDependencyGateRejectsReopenedPreviouslyCompletedBlocker(t *testing.T) {
	const mergedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := &fakeStore{projects: []domain.ProjectRecord{{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{DefaultBranch: "main", TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Assignee: "alice",
			DependencyRoots: []domain.TrackerDependencyRoot{approvedRoot100()},
		}},
	}}}
	tracker := &dependencyAdmissionTracker{
		fakeTracker: &fakeTracker{issues: []domain.Issue{
			{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#100"}, State: domain.IssueOpen, Assignees: []string{"alice"}},
			{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#101"}, State: domain.IssueOpen, Assignees: []string{"alice"}},
		}},
		observations: map[int]ports.GitHubDependencyObservation{
			101: {Issue: ports.GitHubDependencyIssue{Number: 101, State: "open", Assignees: []string{"alice"}}, BlockedBy: []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 99}}},
			99: {
				Issue:      ports.GitHubDependencyIssue{Number: 99, State: "closed", StateReason: "completed"},
				Completion: ports.GitHubCompletionEvidence{Completed: true, Reason: "linked PR merged", MergeCommitSHA: mergedSHA},
			},
		},
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}
	manifests, err := dependencyresolver.ReadManifests(context.Background(), tracker, repo, []domain.TrackerDependencyRoot{approvedRoot100()})
	if err != nil {
		t.Fatalf("ReadManifests: %v", err)
	}
	initial, err := dependencyresolver.CheckAdmission(context.Background(), tracker, repo, manifests, 101, "main", nil)
	if err != nil || initial.State != dependencyresolver.StateReady {
		t.Fatalf("admission before reopening = %+v, err=%v; want READY", initial, err)
	}

	// GitHub now reports the previously completed blocker as open while its
	// historical merged-PR evidence remains present.
	blocker := tracker.observations[99]
	blocker.Issue.State = "open"
	blocker.Issue.StateReason = "reopened"
	tracker.observations[99] = blocker
	spawner := &fakeSpawner{}
	observer := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()})
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("Poll after blocker reopened: %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("spawn calls after blocker reopened = %d, want no admission", len(spawner.calls))
	}
}

func TestPollSkipsExistingIssueSessionsAfterRestart(t *testing.T) {
	store := &fakeStore{
		projects: []domain.ProjectRecord{{
			ID:            "demo",
			RepoOriginURL: "https://github.com/acme/demo.git",
			Config:        domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
		}},
		sessions: []domain.SessionRecord{{ID: "demo-1", ProjectID: "demo", IssueID: "github:acme/demo#12"}},
	}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#12"},
		Title:     "Already running",
		State:     domain.IssueOpen,
		Assignees: []string{"alice"},
	}}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("spawn calls = %d, want 0", len(spawner.calls))
	}
}

func TestPollRespawnsIssueAfterTerminatedSession(t *testing.T) {
	store := &fakeStore{
		projects: []domain.ProjectRecord{{
			ID:            "demo",
			RepoOriginURL: "https://github.com/acme/demo.git",
			Config:        domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
		}},
		sessions: []domain.SessionRecord{{ID: "demo-1", ProjectID: "demo", IssueID: "github:acme/demo#12", IsTerminated: true}},
	}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:        domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#12"},
		Title:     "Killed session should respawn",
		State:     domain.IssueOpen,
		Assignees: []string{"alice"},
	}}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(spawner.calls) != 1 || spawner.calls[0].IssueID != "github:acme/demo#12" {
		t.Fatalf("spawn calls = %+v, want one spawn for issue #12 (terminated session should not block respawn)", spawner.calls)
	}
}

func TestSeenIssueIDsExcludesTerminatedSessions(t *testing.T) {
	sessions := []domain.SessionRecord{
		{ID: "demo-1", IssueID: "github:acme/demo#12", IsTerminated: true},
		{ID: "demo-2", IssueID: "github:acme/demo#12", IsTerminated: false},
	}
	seen := seenIssueIDs(sessions)
	if !seen["github:acme/demo#12"] {
		t.Fatal("issue with a live session alongside a terminated one should still be seen")
	}
	if len(seen) != 1 {
		t.Fatalf("seen = %+v, want exactly one issue", seen)
	}
}

func TestSeenIssueIDsIgnoresOnlyTerminatedSession(t *testing.T) {
	sessions := []domain.SessionRecord{
		{ID: "demo-1", IssueID: "github:acme/demo#12", IsTerminated: true},
	}
	seen := seenIssueIDs(sessions)
	if seen["github:acme/demo#12"] {
		t.Fatal("issue with only a terminated session should not be marked as seen")
	}
}

func TestPollSkipsSessionScanWhenIntakeDisabled(t *testing.T) {
	store := &fakeStore{
		projects:    []domain.ProjectRecord{{ID: "demo"}},
		sessionsErr: errors.New("session scan should not run"),
	}

	if err := New(singleResolver(&fakeTracker{}), store, &fakeSpawner{}, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v, want nil", err)
	}
}

func TestPollSkipsIneligibleAndInvalidProjects(t *testing.T) {
	store := &fakeStore{
		projects: []domain.ProjectRecord{
			{ID: "off", RepoOriginURL: "https://github.com/acme/off.git"},
			{ID: "broad", RepoOriginURL: "https://github.com/acme/broad.git", Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true}}},
			{ID: "missing-origin", Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}}},
		},
	}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/off#1"},
		Title: "ignored",
		State: domain.IssueOpen,
	}}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(tracker.repos) != 0 {
		t.Fatalf("tracker was called for invalid/off projects: %+v", tracker.repos)
	}
	if len(spawner.calls) != 0 {
		t.Fatalf("spawn calls = %d, want 0", len(spawner.calls))
	}
}

func TestPollContinuesAfterTrackerAndSpawnFailures(t *testing.T) {
	store := &fakeStore{projects: []domain.ProjectRecord{
		{ID: "bad", RepoOriginURL: "https://github.com/acme/bad.git", Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}}},
		{ID: "good", RepoOriginURL: "https://github.com/acme/good.git", Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}}},
	}}
	tracker := &fakeTracker{
		failRepos: map[string]error{"acme/bad": errors.New("rate limited")},
		issuesByRepo: map[string][]domain.Issue{
			"acme/good": {
				{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/good#1"}, Title: "first", State: domain.IssueOpen, Assignees: []string{"alice"}},
				{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/good#2"}, Title: "second", State: domain.IssueOpen, Assignees: []string{"alice"}},
			},
		},
	}
	spawner := &fakeSpawner{failIssue: domain.IssueID("github:acme/good#1")}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(spawner.calls) != 2 {
		t.Fatalf("spawn attempts = %d, want 2", len(spawner.calls))
	}
	if spawner.calls[1].IssueID != "github:acme/good#2" {
		t.Fatalf("second spawn issue = %q", spawner.calls[1].IssueID)
	}
}

func TestPollBacksOffProjectAfterFailure(t *testing.T) {
	now := time.Date(2026, 6, 27, 10, 0, 0, 0, time.UTC)
	store := &fakeStore{projects: []domain.ProjectRecord{{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config:        domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}
	tracker := &fakeTracker{failRepos: map[string]error{"acme/demo": errors.New("rate limited")}}
	observer := New(singleResolver(tracker), store, &fakeSpawner{}, Config{
		Clock:          func() time.Time { return now },
		FailureBackoff: time.Minute,
		Logger:         discardLogger(),
	})

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("first Poll() error = %v", err)
	}
	if len(tracker.repos) != 1 {
		t.Fatalf("tracker calls after first poll = %d, want 1", len(tracker.repos))
	}

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("second Poll() error = %v", err)
	}
	if len(tracker.repos) != 1 {
		t.Fatalf("tracker calls during backoff = %d, want still 1", len(tracker.repos))
	}

	now = now.Add(time.Minute + time.Nanosecond)
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("third Poll() error = %v", err)
	}
	if len(tracker.repos) != 2 {
		t.Fatalf("tracker calls after backoff = %d, want 2", len(tracker.repos))
	}
}

func TestPollSkipsNonOpenIssueStates(t *testing.T) {
	store := &fakeStore{projects: []domain.ProjectRecord{{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config:        domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}
	tracker := &fakeTracker{issues: []domain.Issue{
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#1"}, Title: "already active", State: domain.IssueInProgress, Assignees: []string{"alice"}},
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#2"}, Title: "ready", State: domain.IssueOpen, Assignees: []string{"alice"}},
	}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(spawner.calls) != 1 || spawner.calls[0].IssueID != "github:acme/demo#2" {
		t.Fatalf("spawn calls = %+v, want only open issue #2", spawner.calls)
	}
}

func TestPollAppliesLocalEligibilityFilter(t *testing.T) {
	store := &fakeStore{projects: []domain.ProjectRecord{{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config:        domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}
	tracker := &fakeTracker{issues: []domain.Issue{
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#1"}, Title: "unassigned", State: domain.IssueOpen},
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#2"}, Title: "wrong assignee", State: domain.IssueOpen, Assignees: []string{"bob"}},
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#3"}, Title: "eligible", State: domain.IssueOpen, Labels: []string{"Agent-Ready"}, Assignees: []string{"Alice"}},
	}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if len(spawner.calls) != 1 || spawner.calls[0].IssueID != "github:acme/demo#3" {
		t.Fatalf("spawn calls = %+v, want only eligible issue #3", spawner.calls)
	}
}

func TestIssueMatchesConfigAssigneeSpecialValues(t *testing.T) {
	assigned := domain.Issue{Assignees: []string{"alice"}}
	unassigned := domain.Issue{}
	if !issueMatchesConfig(assigned, domain.TrackerIntakeConfig{Assignee: "*"}) {
		t.Fatal("assigned issue should match assignee=*")
	}
	if issueMatchesConfig(unassigned, domain.TrackerIntakeConfig{Assignee: "*"}) {
		t.Fatal("unassigned issue should not match assignee=*")
	}
	if !issueMatchesConfig(unassigned, domain.TrackerIntakeConfig{Assignee: "none"}) {
		t.Fatal("unassigned issue should match assignee=none")
	}
	if issueMatchesConfig(assigned, domain.TrackerIntakeConfig{Assignee: "none"}) {
		t.Fatal("assigned issue should not match assignee=none")
	}
}

func TestBuildIssuePromptCapsLargeIssueBody(t *testing.T) {
	prompt := BuildIssuePrompt(domain.Issue{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#99"},
		Title: "Large issue",
		URL:   "https://github.com/acme/demo/issues/99",
		Body:  strings.Repeat("body ", 4000),
	})
	if len(prompt) > maxIntakePromptLen {
		t.Fatalf("prompt length = %d, want <= %d", len(prompt), maxIntakePromptLen)
	}
	if !strings.Contains(prompt, "Issue content truncated") {
		t.Fatalf("prompt missing truncation notice:\n%s", prompt)
	}
	if !strings.Contains(prompt, "https://github.com/acme/demo/issues/99") {
		t.Fatalf("prompt missing issue URL:\n%s", prompt)
	}
	if !strings.HasSuffix(prompt, intakePromptFooter) {
		t.Fatalf("prompt missing footer:\n%s", prompt)
	}
}

func TestCapIntakePromptBoundaries(t *testing.T) {
	tests := []struct {
		name          string
		promptLen     int
		wantTruncated bool
	}{
		{name: "above old limit", promptLen: 4097},
		{name: "at current limit", promptLen: 16 << 10},
		{name: "above current limit", promptLen: (16 << 10) + 1, wantTruncated: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prompt := strings.Repeat("x", tt.promptLen-len(intakePromptFooter)) + intakePromptFooter
			got := capIntakePrompt(prompt)

			if len(got) > maxIntakePromptLen {
				t.Fatalf("capIntakePrompt() length = %d, want <= %d", len(got), maxIntakePromptLen)
			}
			if gotTruncated := strings.Contains(got, intakePromptTruncationNotice); gotTruncated != tt.wantTruncated {
				t.Fatalf("capIntakePrompt() truncated = %t, want %t", gotTruncated, tt.wantTruncated)
			}
			if !tt.wantTruncated && got != prompt {
				t.Fatal("capIntakePrompt() changed a prompt within the limit")
			}
			if !strings.HasSuffix(got, intakePromptFooter) {
				t.Fatal("capIntakePrompt() removed the intake footer")
			}
		})
	}
}

func TestTrackerRepoUsesConfiguredRepo(t *testing.T) {
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/wrong/repo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled:  true,
			Repo:     "acme/demo",
			Assignee: "alice",
		}},
	}
	repo, ok := trackerRepo(project, project.Config.TrackerIntake.WithDefaults())
	if !ok {
		t.Fatal("trackerRepo ok = false")
	}
	if repo.Native != "acme/demo" {
		t.Fatalf("repo.Native = %q, want acme/demo", repo.Native)
	}
}

func singleResolver(tracker ports.Tracker) TrackerResolver {
	return SingleTrackerResolver{Provider: domain.TrackerProviderGitHub, Adapter: tracker}
}

type fakeStore struct {
	projects    []domain.ProjectRecord
	sessions    []domain.SessionRecord
	deferrals   map[string]domain.TrackerIntakeQuotaDeferral
	sessionsErr error
}

func (f *fakeStore) ListProjects(context.Context) ([]domain.ProjectRecord, error) {
	return append([]domain.ProjectRecord(nil), f.projects...), nil
}

func (f *fakeStore) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return append([]domain.SessionRecord(nil), f.sessions...), f.sessionsErr
}

func (f *fakeStore) GetProject(_ context.Context, projectID string) (domain.ProjectRecord, bool, error) {
	for _, project := range f.projects {
		if project.ID == projectID {
			return project, true, nil
		}
	}
	return domain.ProjectRecord{}, false, nil
}

func trackerDeferralKey(projectID string, issueID domain.IssueID) string {
	return projectID + "\x00" + string(issueID)
}

func (f *fakeStore) ListTrackerIntakeQuotaDeferrals(_ context.Context, projectID string) ([]domain.TrackerIntakeQuotaDeferral, error) {
	var result []domain.TrackerIntakeQuotaDeferral
	for _, deferral := range f.deferrals {
		if string(deferral.ProjectID) == projectID {
			result = append(result, deferral)
		}
	}
	return result, nil
}

func (f *fakeStore) UpsertTrackerIntakeQuotaDeferral(_ context.Context, deferral domain.TrackerIntakeQuotaDeferral) error {
	if f.deferrals == nil {
		f.deferrals = make(map[string]domain.TrackerIntakeQuotaDeferral)
	}
	f.deferrals[trackerDeferralKey(string(deferral.ProjectID), deferral.IssueID)] = deferral
	return nil
}

func (f *fakeStore) DeleteTrackerIntakeQuotaDeferral(_ context.Context, projectID string, issueID domain.IssueID) error {
	delete(f.deferrals, trackerDeferralKey(projectID, issueID))
	return nil
}

func (f *fakeStore) DeleteTrackerIntakeQuotaDeferralsForProject(_ context.Context, projectID string) error {
	for key, deferral := range f.deferrals {
		if string(deferral.ProjectID) == projectID {
			delete(f.deferrals, key)
		}
	}
	return nil
}

func (*fakeStore) AcquireTrackerDependencyGraphIssueGate(context.Context, string, int, string) (func(), bool, error) {
	return func() {}, true, nil
}

type fakeTracker struct {
	issues       []domain.Issue
	issuesByRepo map[string][]domain.Issue
	failRepos    map[string]error
	repos        []domain.TrackerRepo
	filters      []domain.ListFilter
}

type dependencyAdmissionTracker struct {
	*fakeTracker
	observations map[int]ports.GitHubDependencyObservation
}

// approvedRoot100 is root #100 with the owner-approved revision of the manifest
// dependencyAdmissionTracker serves: member #101 blocked by the external #99.
func approvedRoot100() domain.TrackerDependencyRoot {
	manifest := dagmanifest.Manifest{Nodes: map[int][]int{101: {99}}, External: []int{99}}
	return domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: manifest.Hash()}
}

// GetDependencyIssue serves root #100 with an ao-dag manifest listing member
// #101 and its prerequisites from the test's observations; trackers never
// report prerequisites themselves.
func (f *dependencyAdmissionTracker) GetDependencyIssue(_ context.Context, _ domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, error) {
	if issue != 100 {
		return ports.GitHubDependencyIssue{Number: issue}, nil
	}
	manifest := dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}
	for _, blocker := range f.observations[101].BlockedBy {
		manifest.Nodes[101] = append(manifest.Nodes[101], blocker.Number)
		manifest.External = append(manifest.External, blocker.Number)
	}
	body, err := dagmanifest.Embed("root prose\n", manifest)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return ports.GitHubDependencyIssue{Number: 100, State: "open", Body: body}, nil
}

func (f *dependencyAdmissionTracker) ObserveDependencyIssue(_ context.Context, _ domain.TrackerRepo, issue int, _ string) (ports.GitHubDependencyObservation, error) {
	observation, ok := f.observations[issue]
	if !ok {
		return ports.GitHubDependencyObservation{}, errors.New("missing dependency observation")
	}
	observation.BlockedBy = nil
	return observation, nil
}

func (*dependencyAdmissionTracker) DefaultBranch(context.Context, domain.TrackerRepo) (string, error) {
	return "main", nil
}
func (*dependencyAdmissionTracker) ValidateAssignee(context.Context, domain.TrackerRepo, string) error {
	return nil
}

func (*dependencyAdmissionTracker) AddAssignee(context.Context, domain.TrackerRepo, int, string) (ports.GitHubDependencyIssue, error) {
	return ports.GitHubDependencyIssue{}, errors.New("assignment is not used by intake")
}

func (f *fakeTracker) Get(context.Context, domain.TrackerID) (domain.Issue, error) {
	return domain.Issue{}, nil
}

func (f *fakeTracker) List(_ context.Context, repo domain.TrackerRepo, filter domain.ListFilter) ([]domain.Issue, error) {
	f.repos = append(f.repos, repo)
	f.filters = append(f.filters, filter)
	if err := f.failRepos[repo.Native]; err != nil {
		return nil, err
	}
	if f.issuesByRepo != nil {
		return append([]domain.Issue(nil), f.issuesByRepo[repo.Native]...), nil
	}
	return append([]domain.Issue(nil), f.issues...), nil
}

func (f *fakeTracker) Preflight(context.Context) error { return nil }

type fakeSpawner struct {
	calls     []ports.SpawnConfig
	failIssue domain.IssueID
}

func (f *fakeSpawner) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	f.calls = append(f.calls, cfg)
	if cfg.IssueID == f.failIssue {
		return domain.Session{}, 0, 0, errors.New("spawn failed")
	}
	return domain.Session{SessionRecord: domain.SessionRecord{ID: domain.SessionID(string(cfg.ProjectID) + "-1"), ProjectID: cfg.ProjectID, IssueID: cfg.IssueID, Kind: cfg.Kind}}, len(cfg.Prompt), 0, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestTrackerRepoGitLabSelfManagedHost(t *testing.T) {
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://gitlab.internal/group/project.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled:  true,
			Provider: domain.TrackerProviderGitLab,
			Assignee: "alice",
		}},
	}
	repo, ok := trackerRepo(project, project.Config.TrackerIntake.WithDefaults())
	if !ok {
		t.Fatal("trackerRepo ok = false")
	}
	if repo.Provider != domain.TrackerProviderGitLab {
		t.Errorf("Provider = %q, want gitlab", repo.Provider)
	}
	if repo.Host != "gitlab.internal" {
		t.Errorf("Host = %q, want gitlab.internal", repo.Host)
	}
	if repo.Native != "group/project" {
		t.Errorf("Native = %q, want group/project", repo.Native)
	}
}

func TestTrackerRepoGitLabDotComHostEmpty(t *testing.T) {
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://gitlab.com/group/project.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled:  true,
			Provider: domain.TrackerProviderGitLab,
			Assignee: "alice",
		}},
	}
	repo, ok := trackerRepo(project, project.Config.TrackerIntake.WithDefaults())
	if !ok {
		t.Fatal("trackerRepo ok = false")
	}
	if repo.Host != "" {
		t.Errorf("Host = %q, want \"\" (gitlab.com zero value)", repo.Host)
	}
}

func TestTrackerRepoGitHubHostEmpty(t *testing.T) {
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled:  true,
			Provider: domain.TrackerProviderGitHub,
			Assignee: "alice",
		}},
	}
	repo, ok := trackerRepo(project, project.Config.TrackerIntake.WithDefaults())
	if !ok {
		t.Fatal("trackerRepo ok = false")
	}
	if repo.Host != "" {
		t.Errorf("Host = %q, want \"\" (GitHub never uses Host)", repo.Host)
	}
}

func TestTrackerRepoGitLabSelfManagedWithPort(t *testing.T) {
	project := domain.ProjectRecord{
		ID:            "demo",
		RepoOriginURL: "https://gitlab.local:8443/group/project.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
			Enabled:  true,
			Provider: domain.TrackerProviderGitLab,
			Assignee: "alice",
		}},
	}
	repo, ok := trackerRepo(project, project.Config.TrackerIntake.WithDefaults())
	if !ok {
		t.Fatal("trackerRepo ok = false")
	}
	if repo.Host != "gitlab.local:8443" {
		t.Errorf("Host = %q, want gitlab.local:8443", repo.Host)
	}
}

func TestParseRepoNativeGitLabNestedGroup(t *testing.T) {
	// GitLab nested group: full namespace path must be preserved.
	tests := []struct {
		name   string
		remote string
		want   string
	}{
		{
			name:   "https nested group",
			remote: "https://gitlab.com/group/subgroup/repo.git",
			want:   "group/subgroup/repo",
		},
		{
			name:   "ssh nested group",
			remote: "git@gitlab.com:group/subgroup/repo.git",
			want:   "group/subgroup/repo",
		},
		{
			name:   "deeply nested",
			remote: "https://gitlab.internal/org/team/sub/repo.git",
			want:   "org/team/sub/repo",
		},
		{
			name:   "simple two-segment",
			remote: "https://gitlab.com/group/project.git",
			want:   "group/project",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRepoNative(tt.remote, domain.TrackerProviderGitLab)
			if !ok {
				t.Fatalf("parseRepoNative ok = false, want true")
			}
			if got != tt.want {
				t.Errorf("parseRepoNative(%q, gitlab) = %q, want %q", tt.remote, got, tt.want)
			}
		})
	}
}

func TestParseRepoNativeGitHubKeepsLastTwo(t *testing.T) {
	tests := []struct {
		name   string
		remote string
		want   string
	}{
		{
			name:   "https owner/repo",
			remote: "https://github.com/acme/demo.git",
			want:   "acme/demo",
		},
		{
			name:   "ssh owner/repo",
			remote: "git@github.com:acme/demo.git",
			want:   "acme/demo",
		},
		{
			name:   "ghe host",
			remote: "https://ghe.corp.ghe.io/acme/demo.git",
			want:   "acme/demo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRepoNative(tt.remote, domain.TrackerProviderGitHub)
			if !ok {
				t.Fatalf("parseRepoNative ok = false, want true")
			}
			if got != tt.want {
				t.Errorf("parseRepoNative(%q, github) = %q, want %q", tt.remote, got, tt.want)
			}
		})
	}
}

func TestCleanRepoPathGitLabPreservesFullPath(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"group/subgroup/repo", "group/subgroup/repo"},
		{"group/subgroup/repo.git", "group/subgroup/repo"},
		{"/group/subgroup/repo/", "group/subgroup/repo"},
		{"group/project", "group/project"},
		{"single", ""},
		{"", ""},
		{"a/b/c/d/e", "a/b/c/d/e"},
	}
	for _, tt := range tests {
		got := cleanRepoPath(tt.path, domain.TrackerProviderGitLab)
		if got != tt.want {
			t.Errorf("cleanRepoPath(%q, gitlab) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestCleanRepoPathGitHubLastTwoSegments(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"owner/repo", "owner/repo"},
		{"owner/repo.git", "owner/repo"},
		{"/owner/repo/", "owner/repo"},
		{"a/b/c/d", "c/d"},
		{"single", ""},
		{"", ""},
	}
	for _, tt := range tests {
		got := cleanRepoPath(tt.path, domain.TrackerProviderGitHub)
		if got != tt.want {
			t.Errorf("cleanRepoPath(%q, github) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestCanonicalIssueIDGitLabHostDisambiguates(t *testing.T) {
	tests := []struct {
		name string
		id   domain.TrackerID
		want domain.IssueID
	}{
		{
			name: "gitlab.com zero host",
			id:   domain.TrackerID{Provider: domain.TrackerProviderGitLab, Native: "group/repo#7"},
			want: "gitlab:group/repo#7",
		},
		{
			name: "self-managed host",
			id:   domain.TrackerID{Provider: domain.TrackerProviderGitLab, Native: "group/repo#7", Host: "gitlab.internal"},
			want: "gitlab:group/repo#7@gitlab.internal",
		},
		{
			name: "self-managed with port",
			id:   domain.TrackerID{Provider: domain.TrackerProviderGitLab, Native: "group/repo#7", Host: "gitlab.local:8443"},
			want: "gitlab:group/repo#7@gitlab.local:8443",
		},
		{
			name: "github no host",
			id:   domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#12"},
			want: "github:acme/demo#12",
		},
		{
			name: "empty native",
			id:   domain.TrackerID{Provider: domain.TrackerProviderGitLab, Native: ""},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CanonicalIssueID(tt.id)
			if got != tt.want {
				t.Errorf("CanonicalIssueID(%+v) = %q, want %q", tt.id, got, tt.want)
			}
		})
	}

	// The core assertion: same native, different hosts → different IDs.
	dotCom := CanonicalIssueID(domain.TrackerID{Provider: domain.TrackerProviderGitLab, Native: "group/repo#7"})
	internal := CanonicalIssueID(domain.TrackerID{Provider: domain.TrackerProviderGitLab, Native: "group/repo#7", Host: "gitlab.internal"})
	if dotCom == internal {
		t.Fatalf("gitlab.com and self-managed with same native produced identical IssueID %q", dotCom)
	}
}

type quotaIntakeSpawner struct {
	store    *fakeStore
	blocked  bool
	attempts int
	started  chan struct{}
	release  chan struct{}
}

type quotaBatchSpawner struct {
	store     *fakeStore
	clock     func() time.Time
	targets   []workerquota.Target
	windows   map[workerquota.Target][]workerquota.Window
	calls     map[domain.IssueID]int
	active    int
	maxActive int
}

func (s *quotaBatchSpawner) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	if s.calls == nil {
		s.calls = make(map[domain.IssueID]int)
	}
	s.calls[cfg.IssueID]++
	now := s.clock()
	var target workerquota.Target
	var ready, reserved, exhausted, unknown bool
	decisionWindows := make(map[workerquota.Target][]workerquota.Window, len(s.targets))
	for _, route := range s.targets {
		assessment := workerquota.Assess(s.windows[route], now, false)
		decisionWindows[route] = assessment.Windows
		switch assessment.Decision {
		case workerquota.DecisionAllowed:
			target, ready = route, true
		case workerquota.DecisionQuotaReserved:
			reserved = true
		case workerquota.DecisionQuotaExhausted:
			exhausted = true
		case workerquota.DecisionEvidenceUnknown:
			unknown = true
		}
		if ready {
			break
		}
	}
	if !ready {
		retryAt, _ := workerquota.NextResetAt(s.targets, decisionWindows, now)
		var observedAt time.Time
		for _, targetWindows := range decisionWindows {
			for _, window := range targetWindows {
				if window.ObservedAt.After(observedAt) {
					observedAt = window.ObservedAt
				}
			}
		}
		decision := workerquota.DecisionQuotaExhausted
		reason := "all configured worker routes are quota-exhausted"
		switch {
		case reserved:
			decision, reason = workerquota.DecisionQuotaReserved, "no otherwise-compatible worker route is admissible; at least one route is at or below its configured quota reserve floor"
		case unknown && !exhausted:
			decision, reason = workerquota.DecisionEvidenceUnknown, "quota observation is stale or unavailable"
		}
		deferred := &workerquota.DeferredError{
			Role: workerquota.RoleWorker, Decision: decision, RetryAt: retryAt, Reason: reason,
			RouteConstraints: append([]workerquota.Target(nil), s.targets...), Windows: decisionWindows, ObservedAt: observedAt,
		}
		apiErr := apierr.Unavailable("WORKER_QUOTA_DEFERRED", deferred.Error())
		apiErr.Cause = deferred
		return domain.Session{}, 0, 0, apiErr
	}
	if s.maxActive > 0 && s.active >= s.maxActive {
		return domain.Session{}, 0, 0, apierr.TooManyRequests("SESSION_LIMIT", "session concurrency limit reached")
	}
	record := domain.SessionRecord{
		ID: domain.SessionID(fmt.Sprintf("demo-%d", len(s.store.sessions)+1)), ProjectID: cfg.ProjectID,
		IssueID: cfg.IssueID, Kind: cfg.Kind, Harness: target.Harness,
		Metadata: domain.SessionMetadata{Model: target.Model, Effort: target.Effort},
	}
	s.store.sessions = append(s.store.sessions, record)
	s.active++
	return domain.Session{SessionRecord: record}, len(cfg.Prompt), 0, nil
}

func quotaWindowsAt(now time.Time, fiveHourExhausted, weeklyExhausted bool, fiveHourReset, weeklyReset time.Time) map[workerquota.Target][]workerquota.Window {
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}
	return map[workerquota.Target][]workerquota.Window{target: {
		{ObservedAt: now, ValidUntil: fiveHourReset, ResetAt: fiveHourReset, Exhausted: fiveHourExhausted},
		{ObservedAt: now, ValidUntil: weeklyReset, ResetAt: weeklyReset, Exhausted: weeklyExhausted},
	}}
}

func quotaIssue(number int) domain.Issue {
	return domain.Issue{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: fmt.Sprintf("acme/demo#%d", number)},
		State: domain.IssueOpen, Assignees: []string{"alice"},
	}
}

func quotaIntakeProject() domain.ProjectRecord {
	return domain.ProjectRecord{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}
}

func quotaIntakeConfig(now *time.Time) Config {
	return Config{Logger: discardLogger(), Clock: func() time.Time { return *now }, QuotaDeferralRecheckInterval: time.Minute}
}

func (s *quotaIntakeSpawner) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	s.attempts++
	if s.blocked {
		return domain.Session{}, 0, 0, apierr.Unavailable("WORKER_QUOTA_DEFERRED", "all providers exhausted")
	}
	close(s.started)
	<-s.release
	record := domain.SessionRecord{ID: "demo-1", ProjectID: cfg.ProjectID, IssueID: cfg.IssueID, Kind: cfg.Kind}
	s.store.sessions = append(s.store.sessions, record)
	return domain.Session{SessionRecord: record}, len(cfg.Prompt), 0, nil
}

func TestWorkerQuotaIntakeDefersAndSpawnsOnceAfterRecovery(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	store := &fakeStore{projects: []domain.ProjectRecord{{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}
	tracker := &fakeTracker{issues: []domain.Issue{{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#1"},
		State: domain.IssueOpen, Assignees: []string{"alice"}, Labels: []string{"agent-ready"},
	}}}
	spawner := &quotaIntakeSpawner{store: store, blocked: true, started: make(chan struct{}), release: make(chan struct{})}
	cfg := Config{Logger: discardLogger(), Clock: func() time.Time { return now }, QuotaDeferralRecheckInterval: time.Minute}
	observer := New(singleResolver(tracker), store, spawner, cfg)
	for range 2 {
		if err := observer.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if spawner.attempts != 1 || len(store.sessions) != 0 {
		t.Fatalf("deferred attempts = %d, sessions = %d", spawner.attempts, len(store.sessions))
	}
	spawner.blocked = false
	now = now.Add(time.Minute)
	done := make(chan error, 1)
	go func() { done <- observer.Poll(ctx) }()
	select {
	case <-spawner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("intake did not retry after its quota recheck deadline")
	}
	err := observer.Poll(ctx)
	close(spawner.release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := New(singleResolver(tracker), store, spawner, cfg).Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if spawner.attempts != 2 || len(store.sessions) != 1 {
		t.Fatalf("recovery attempts = %d, sessions = %d", spawner.attempts, len(store.sessions))
	}
}

func TestTrackerIntakeDeferralSurvivesRestartAndReleasesBatchAfterFreshManualReset(t *testing.T) {
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	fiveHourReset, weeklyReset := now.Add(5*time.Hour), now.Add(6*24*time.Hour)
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(1), quotaIssue(2), quotaIssue(3)}}
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}
	spawner := &quotaBatchSpawner{
		store: store, clock: func() time.Time { return now }, targets: []workerquota.Target{target},
		windows: quotaWindowsAt(now, true, false, fiveHourReset, weeklyReset),
	}
	var logs strings.Builder
	cfg := quotaIntakeConfig(&now)
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	observer := New(singleResolver(tracker), store, spawner, cfg)
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("initial Poll: %v", err)
	}
	if len(store.deferrals) != 3 || len(store.sessions) != 0 {
		t.Fatalf("after exhaustion: deferrals=%d sessions=%d, want 3 and 0", len(store.deferrals), len(store.sessions))
	}
	for _, issue := range tracker.issues {
		id := CanonicalIssueID(issue.ID)
		deferral, ok := store.deferrals[trackerDeferralKey("demo", id)]
		if !ok || len(deferral.RouteConstraints) != 1 || deferral.RouteConstraints[0] != target || len(deferral.QuotaWindows) != 2 {
			t.Fatalf("deferral for %s = %+v, want ordered route and both quota windows", id, deferral)
		}
		if !deferral.NextCheckAt.Equal(now.Add(time.Minute)) || !deferral.ResetHintAt.Equal(fiveHourReset) || !deferral.LastQuotaObservationAt.Equal(now) {
			t.Fatalf("deferral timing for %s = %+v, want bounded check, reset hint, and last observation", id, deferral)
		}
	}
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("repeated Poll while waiting: %v", err)
	}
	if len(spawner.calls) != 3 {
		t.Fatalf("calls before deadline = %+v, want one admission attempt per issue", spawner.calls)
	}

	// The 5-hour window recovers, but the weekly pool is still exhausted. A
	// bounded fresh observation must keep every task pending.
	now = now.Add(time.Minute)
	spawner.windows = quotaWindowsAt(now, false, true, fiveHourReset, weeklyReset)
	restarted := New(singleResolver(tracker), store, spawner, cfg)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- restarted.Poll(t.Context())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("simultaneous recovery Poll: %v", err)
		}
	}
	if len(store.sessions) != 0 || len(store.deferrals) != 3 {
		t.Fatalf("while weekly quota remains exhausted: sessions=%d deferrals=%d, want 0 and 3", len(store.sessions), len(store.deferrals))
	}
	for _, issue := range tracker.issues {
		id := CanonicalIssueID(issue.ID)
		if spawner.calls[id] != 2 {
			t.Fatalf("spawn attempts for %s = %d, want two quota-window evaluations", id, spawner.calls[id])
		}
		deferral := store.deferrals[trackerDeferralKey("demo", id)]
		if !deferral.ResetHintAt.Equal(weeklyReset) || !deferral.LastQuotaObservationAt.Equal(now) {
			t.Fatalf("weekly deferral for %s = %+v, want fresh weekly evidence", id, deferral)
		}
	}

	// A manual reset arrives before the weekly forecast. Only the next fresh
	// observation releases the batch through normal route admission.
	now = now.Add(time.Minute)
	spawner.windows = quotaWindowsAt(now, false, false, fiveHourReset, weeklyReset)
	restarted = New(singleResolver(tracker), store, spawner, cfg)
	var recoveryWG sync.WaitGroup
	recoveryErrors := make(chan error, 2)
	for range 2 {
		recoveryWG.Add(1)
		go func() {
			defer recoveryWG.Done()
			recoveryErrors <- restarted.Poll(t.Context())
		}()
	}
	recoveryWG.Wait()
	close(recoveryErrors)
	for err := range recoveryErrors {
		if err != nil {
			t.Fatalf("simultaneous recovered Poll: %v", err)
		}
	}
	if len(store.sessions) != 3 || len(store.deferrals) != 0 {
		t.Fatalf("after weekly recovery: sessions=%d deferrals=%d, want 3 and 0", len(store.sessions), len(store.deferrals))
	}
	for _, issue := range tracker.issues {
		id := CanonicalIssueID(issue.ID)
		if spawner.calls[id] != 3 {
			t.Fatalf("spawn attempts for %s = %d, want two quota deferrals and one dispatch", id, spawner.calls[id])
		}
	}
	for _, session := range store.sessions {
		if session.Harness != target.Harness || session.Metadata.Model != target.Model || session.Metadata.Effort != target.Effort {
			t.Fatalf("session route = %s/%s/%s, want configured route %s/%s/%s", session.Harness, session.Metadata.Model, session.Metadata.Effort, target.Harness, target.Model, target.Effort)
		}
	}
	if err := New(singleResolver(tracker), store, spawner, cfg).Poll(t.Context()); err != nil {
		t.Fatalf("post-recovery Poll: %v", err)
	}
	totalCalls := 0
	for _, calls := range spawner.calls {
		totalCalls += calls
	}
	if len(store.sessions) != 3 || totalCalls != 9 {
		t.Fatalf("post-recovery duplicate: sessions=%d calls=%d, want 3 and 9", len(store.sessions), totalCalls)
	}
	for _, field := range []string{"issue deferred for quota", "next_check_at=", "reset_hint_at=", "last_quota_observation_at=", "route_constraints=", "issue dispatched", "harness=codex", "model=luna-max"} {
		if !strings.Contains(logs.String(), field) {
			t.Fatalf("intake logs missing %q: %s", field, logs.String())
		}
	}
}

func TestTrackerIntakeWaitsWhenWeeklyQuotaRemainsExhausted(t *testing.T) {
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	fiveHourReset, weeklyReset := now.Add(time.Hour), now.Add(6*24*time.Hour)
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(4)}}
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}
	spawner := &quotaBatchSpawner{
		store: store, clock: func() time.Time { return now }, targets: []workerquota.Target{target},
		windows: quotaWindowsAt(now, true, false, fiveHourReset, weeklyReset),
	}
	observer := New(singleResolver(tracker), store, spawner, quotaIntakeConfig(&now))
	for attempt := 0; attempt < 2; attempt++ {
		if err := observer.Poll(t.Context()); err != nil {
			t.Fatalf("Poll %d: %v", attempt+1, err)
		}
		if attempt == 0 {
			now = now.Add(time.Minute)
			spawner.windows = quotaWindowsAt(now, false, true, fiveHourReset, weeklyReset)
		}
	}
	if len(store.sessions) != 0 || len(store.deferrals) != 1 || spawner.calls["github:acme/demo#4"] != 2 {
		t.Fatalf("while weekly exhausted: sessions=%d deferrals=%d calls=%+v", len(store.sessions), len(store.deferrals), spawner.calls)
	}
	deferral := store.deferrals[trackerDeferralKey("demo", "github:acme/demo#4")]
	if !deferral.ResetHintAt.Equal(weeklyReset) || !deferral.NextCheckAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("weekly deferral = %+v, want weekly reset hint and bounded recheck", deferral)
	}

	now = now.Add(time.Minute)
	spawner.windows = quotaWindowsAt(now, false, false, fiveHourReset, weeklyReset)
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("Poll after weekly recovery: %v", err)
	}
	if len(store.sessions) != 1 || len(store.deferrals) != 0 || spawner.calls["github:acme/demo#4"] != 3 {
		t.Fatalf("after weekly recovery: sessions=%d deferrals=%d calls=%+v", len(store.sessions), len(store.deferrals), spawner.calls)
	}
}

func TestTrackerIntakeReserveDeferralRechecksEveryFreshWindow(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	shortFloor, weeklyFloor := 20.0, 35.0
	shortReset, weeklyReset := now.Add(5*time.Hour), now.Add(6*24*time.Hour)
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "codex-model"}
	window := func(id string, observed, validUntil, reset time.Time, remaining, floor float64) workerquota.Window {
		return workerquota.Window{
			BucketID: id, ObservedAt: observed, ValidUntil: validUntil, ResetAt: reset,
			Remaining: remaining, RemainingKnown: true, ReserveFloor: floor, HasReserveFloor: true,
		}
	}
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(9)}}
	spawner := &quotaBatchSpawner{
		store: store, clock: func() time.Time { return now }, targets: []workerquota.Target{target},
		windows: map[workerquota.Target][]workerquota.Window{target: {
			window("session", now, now.Add(time.Hour), shortReset, 20, shortFloor),
			window("weekly", now, now.Add(time.Hour), weeklyReset, 80, weeklyFloor),
		}},
	}
	var logs strings.Builder
	cfg := quotaIntakeConfig(&now)
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	observer := New(singleResolver(tracker), store, spawner, cfg)

	poll := func() {
		t.Helper()
		if err := observer.Poll(t.Context()); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	poll()
	key := trackerDeferralKey("demo", "github:acme/demo#9")
	deferral, ok := store.deferrals[key]
	if !ok || deferral.Decision != string(workerquota.DecisionQuotaReserved) || len(deferral.QuotaWindows) != 2 {
		t.Fatalf("initial reserve deferral = %+v, want quota_reserved and both buckets", deferral)
	}
	if deferral.QuotaWindows[0].BucketID != "session" || !deferral.QuotaWindows[0].HasReserveFloor ||
		deferral.QuotaWindows[0].ReserveFloor != shortFloor || deferral.QuotaWindows[0].Decision != string(workerquota.DecisionQuotaReserved) ||
		deferral.QuotaWindows[1].Decision != string(workerquota.DecisionAllowed) {
		t.Fatalf("initial bucket diagnostics = %+v", deferral.QuotaWindows)
	}

	// A stale reading above the short-window floor cannot release a reserve
	// deferral; missing freshness is reported separately from exhaustion.
	now = now.Add(time.Minute)
	spawner.windows[target] = []workerquota.Window{
		window("session", now.Add(-2*time.Hour), now.Add(-time.Minute), shortReset, 80, shortFloor),
		window("weekly", now, now.Add(time.Hour), weeklyReset, 80, weeklyFloor),
	}
	poll()
	deferral = store.deferrals[key]
	if len(store.sessions) != 0 || deferral.Decision != string(workerquota.DecisionEvidenceUnknown) {
		t.Fatalf("stale reserve evidence released intake: sessions=%d deferral=%+v", len(store.sessions), deferral)
	}

	// The fresh 5-hour observation has recovered, while weekly remains exactly
	// at its floor. The weekly window still blocks the route.
	now = now.Add(time.Minute)
	spawner.windows[target] = []workerquota.Window{
		window("session", now, now.Add(time.Hour), now.Add(5*time.Hour), 80, shortFloor),
		window("weekly", now, now.Add(time.Hour), weeklyReset, weeklyFloor, weeklyFloor),
	}
	poll()
	deferral = store.deferrals[key]
	if len(store.sessions) != 0 || deferral.Decision != string(workerquota.DecisionQuotaReserved) ||
		deferral.QuotaWindows[0].Decision != string(workerquota.DecisionAllowed) ||
		deferral.QuotaWindows[1].Decision != string(workerquota.DecisionQuotaReserved) {
		t.Fatalf("short reset overrode weekly reserve: sessions=%d deferral=%+v", len(store.sessions), deferral)
	}

	// A fresh weekly reading above its floor releases the task via the normal
	// tracker intake path.
	now = now.Add(time.Minute)
	spawner.windows[target] = []workerquota.Window{
		window("session", now, now.Add(time.Hour), now.Add(5*time.Hour), 80, shortFloor),
		window("weekly", now, now.Add(time.Hour), now.Add(6*24*time.Hour), 36, weeklyFloor),
	}
	poll()
	if len(store.sessions) != 1 || len(store.deferrals) != 0 || spawner.calls["github:acme/demo#9"] != 4 {
		t.Fatalf("after fresh recovery: sessions=%d deferrals=%d calls=%+v", len(store.sessions), len(store.deferrals), spawner.calls)
	}
	for _, field := range []string{"admission_decision=quota_reserved", "quota_windows=", "session"} {
		if !strings.Contains(logs.String(), field) {
			t.Fatalf("intake diagnostics missing %q: %s", field, logs.String())
		}
	}
}

func TestQuotaDeferralPersistsUnknownEvidenceDecision(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	deferred := &workerquota.DeferredError{
		Role: workerquota.RoleWorker, Decision: workerquota.DecisionEvidenceUnknown,
		Reason: "quota observation is stale or unavailable",
	}
	err := fmt.Errorf("spawn: %w", deferred)
	apiError := apierr.Unavailable("WORKER_QUOTA_DEFERRED", deferred.Error())
	apiError.Cause = deferred

	got := quotaDeferralFromError("demo", domain.IssueID("github:acme/demo#10"), err, apiError, now, time.Minute)
	if got.Decision != string(workerquota.DecisionEvidenceUnknown) || got.Reason != deferred.Reason {
		t.Fatalf("durable quota deferral = %+v; want evidence-unavailable decision", got)
	}
}

func TestTrackerIntakeClearsQuotaDeferralWhenIssueIsUnassigned(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*domain.Issue)
	}{
		{name: "unassigned", change: func(issue *domain.Issue) { issue.Assignees = nil }},
		{name: "cancelled", change: func(issue *domain.Issue) { issue.State = domain.IssueCancelled }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
			reset := now.Add(time.Hour)
			store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
			tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(5)}}
			target := workerquota.Target{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}
			spawner := &quotaBatchSpawner{
				store: store, clock: func() time.Time { return now }, targets: []workerquota.Target{target},
				windows: quotaWindowsAt(now, true, false, reset, reset.Add(6*24*time.Hour)),
			}
			observer := New(singleResolver(tracker), store, spawner, quotaIntakeConfig(&now))
			if err := observer.Poll(t.Context()); err != nil {
				t.Fatalf("initial Poll: %v", err)
			}
			tc.change(&tracker.issues[0])
			now = now.Add(time.Minute)
			if err := observer.Poll(t.Context()); err != nil {
				t.Fatalf("Poll after %s: %v", tc.name, err)
			}
			if len(store.deferrals) != 0 || len(store.sessions) != 0 || spawner.calls["github:acme/demo#5"] != 1 {
				t.Fatalf("after %s: deferrals=%d sessions=%d calls=%+v", tc.name, len(store.deferrals), len(store.sessions), spawner.calls)
			}
		})
	}
}

func TestTrackerIntakeRechecksDependenciesBeforeReleasingQuotaDeferral(t *testing.T) {
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	project := quotaIntakeProject()
	project.Config.DefaultBranch = "main"
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{approvedRoot100()}
	store := &fakeStore{projects: []domain.ProjectRecord{project}}
	tracker := &dependencyAdmissionTracker{
		fakeTracker: &fakeTracker{issues: []domain.Issue{quotaIssue(100), quotaIssue(101)}},
		observations: map[int]ports.GitHubDependencyObservation{
			101: {Issue: ports.GitHubDependencyIssue{Number: 101, State: "open", Assignees: []string{"alice"}}, BlockedBy: []ports.GitHubIssueReference{{Repository: "acme/demo", Number: 99}}},
			99: {
				Issue:      ports.GitHubDependencyIssue{Number: 99, State: "closed", StateReason: "completed"},
				Completion: ports.GitHubCompletionEvidence{Completed: true, PRNumber: 1001, MergeCommitSHA: strings.Repeat("a", 40)},
			},
		},
	}
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}
	spawner := &quotaBatchSpawner{
		store: store, clock: func() time.Time { return now }, targets: []workerquota.Target{target},
		windows: quotaWindowsAt(now, true, false, reset, reset.Add(6*24*time.Hour)),
	}
	observer := New(singleResolver(tracker), store, spawner, quotaIntakeConfig(&now))
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("initial Poll: %v", err)
	}
	if len(store.deferrals) != 1 {
		t.Fatalf("initial deferrals = %d, want child issue only", len(store.deferrals))
	}

	// The blocker reopens before quota recovers. The existing dependency gate
	// removes quota-pending status and withholds dispatch.
	now = now.Add(time.Minute)
	blocker := tracker.observations[99]
	blocker.Issue.State = "open"
	blocker.Issue.StateReason = "reopened"
	blocker.Completion = ports.GitHubCompletionEvidence{}
	tracker.observations[99] = blocker
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("Poll after dependency change: %v", err)
	}
	if len(store.deferrals) != 0 || len(store.sessions) != 0 || spawner.calls["github:acme/demo#101"] != 1 {
		t.Fatalf("after dependency block: deferrals=%d sessions=%d calls=%+v", len(store.deferrals), len(store.sessions), spawner.calls)
	}

	// Once the blocker completes, the still-authorized issue is considered again
	// and dispatches through the same admission path when quota is fresh.
	blocker.Issue.State = "closed"
	blocker.Issue.StateReason = "completed"
	blocker.Completion = ports.GitHubCompletionEvidence{Completed: true, PRNumber: 1001, MergeCommitSHA: strings.Repeat("b", 40)}
	tracker.observations[99] = blocker
	spawner.windows = quotaWindowsAt(now, false, false, reset, reset.Add(6*24*time.Hour))
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("Poll after dependency and quota recovery: %v", err)
	}
	if len(store.sessions) != 1 || store.sessions[0].IssueID != "github:acme/demo#101" || spawner.calls["github:acme/demo#101"] != 2 {
		t.Fatalf("after readiness recovery: sessions=%+v calls=%+v", store.sessions, spawner.calls)
	}
}

func TestTrackerIntakeKeepsBatchPendingAcrossConcurrencyLimit(t *testing.T) {
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(6), quotaIssue(7)}}
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}
	spawner := &quotaBatchSpawner{
		store: store, clock: func() time.Time { return now }, targets: []workerquota.Target{target},
		windows: quotaWindowsAt(now, true, false, reset, reset.Add(6*24*time.Hour)), maxActive: 1,
	}
	observer := New(singleResolver(tracker), store, spawner, Config{
		Clock: func() time.Time { return now }, QuotaDeferralRecheckInterval: time.Minute, FailureBackoff: 5 * time.Minute,
		Logger: discardLogger(),
	})
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("initial Poll: %v", err)
	}
	if len(store.deferrals) != 2 {
		t.Fatalf("initial deferrals = %d, want 2", len(store.deferrals))
	}

	now = now.Add(time.Minute)
	spawner.windows = quotaWindowsAt(now, false, false, reset, reset.Add(6*24*time.Hour))
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("Poll at quota recovery: %v", err)
	}
	if len(store.sessions) != 1 || len(store.deferrals) != 0 {
		t.Fatalf("at concurrency limit: sessions=%d deferrals=%d, want one session and no stale quota deferrals", len(store.sessions), len(store.deferrals))
	}
	if spawner.calls["github:acme/demo#6"] != 2 || spawner.calls["github:acme/demo#7"] != 2 {
		t.Fatalf("attempts at concurrency limit = %+v, want each task tried once for quota and once for admission", spawner.calls)
	}

	// The regular bounded intake retry preserves the still-assigned task until
	// a session slot is available; the first task remains deduplicated.
	spawner.active = 0
	now = now.Add(5 * time.Minute)
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatalf("Poll after concurrency frees: %v", err)
	}
	if len(store.sessions) != 2 || spawner.calls["github:acme/demo#6"] != 2 || spawner.calls["github:acme/demo#7"] != 3 {
		t.Fatalf("after concurrency frees: sessions=%d attempts=%+v", len(store.sessions), spawner.calls)
	}
}

type failingAttributionSpawner struct {
	calls int
	err   error
}

func (s *failingAttributionSpawner) Spawn(_ context.Context, _ ports.SpawnConfig) (domain.Session, int, int, error) {
	s.calls++
	return domain.Session{}, 0, 0, s.err
}

func TestWorkerQuotaAutoSpawnPausedStopsIssueLoopAndBacksOffWithoutDuplicateClaim(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{projects: []domain.ProjectRecord{{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "alice"}},
	}}}
	tracker := &fakeTracker{issues: []domain.Issue{
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#1"}, State: domain.IssueOpen, Assignees: []string{"alice"}},
		{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: "acme/demo#2"}, State: domain.IssueOpen, Assignees: []string{"alice"}},
	}}
	spawner := &failingAttributionSpawner{
		err: apierr.Conflict("AUTO_SPAWN_PAUSED", "paused", map[string]any{"harness": "agy", "mode": "chat"}),
	}
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	observer := New(singleResolver(tracker), store, spawner, Config{
		Clock:          func() time.Time { return now },
		FailureBackoff: 5 * time.Minute,
		Logger:         logger,
	})
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.calls != 1 {
		t.Fatalf("spawn calls = %d, want 1 (AUTO_SPAWN_PAUSED stops further issues in poll)", spawner.calls)
	}
	if len(store.sessions) != 0 {
		t.Fatalf("sessions = %d, want 0", len(store.sessions))
	}
	if !strings.Contains(logBuf.String(), "harness=agy") || !strings.Contains(logBuf.String(), "mode=chat") {
		t.Fatalf("expected harness=agy mode=chat in intake error log, got: %s", logBuf.String())
	}
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.calls != 1 {
		t.Fatalf("spawn calls during backoff = %d, want still 1", spawner.calls)
	}
}

type snapshotIntakeStore struct {
	*scheduledFakeStore
	observation domain.TrackerDependencyGraphObservation
}

func (s *snapshotIntakeStore) GetTrackerDependencyGraphObservation(context.Context, string) (domain.TrackerDependencyGraphObservation, bool, error) {
	return s.observation, true, nil
}

type dismantledRootTracker struct{ *dependencyAdmissionTracker }

func (dismantledRootTracker) GetDependencyIssue(context.Context, domain.TrackerRepo, int) (ports.GitHubDependencyIssue, error) {
	return ports.GitHubDependencyIssue{Number: 100, State: "closed", Body: "root prose, no manifest\n"}, nil
}

func TestPollDismantledRootDispatchesUnrelatedIssueAndGatesMember(t *testing.T) {
	root := approvedRoot100()
	store := &snapshotIntakeStore{
		scheduledFakeStore: newScheduledFakeStore([]domain.ProjectRecord{{
			ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
			Config: domain.ProjectConfig{DefaultBranch: "main", TrackerIntake: domain.TrackerIntakeConfig{
				Enabled: true, Assignee: "alice", DependencyRoots: []domain.TrackerDependencyRoot{root},
			}},
		}}, domain.TrackerScheduledIntake{
			ID: "sched_member", ProjectID: "demo", IssueID: "github:acme/demo#101",
			NotBefore: time.Now().Add(-time.Hour), Status: domain.TrackerScheduledIntakeScheduled,
			AssignmentAssignee: "alice", AssignmentConfirmed: true, Harness: domain.HarnessCodex,
		}),
		observation: domain.TrackerDependencyGraphObservation{Snapshot: &domain.TrackerDependencyGraphSnapshot{
			ResolverInputs: domain.TrackerDependencyGraphResolverInputs{Repository: "acme/demo"},
			Roots:          []domain.TrackerDependencyGraphRoot{{Issue: 100, ManifestHash: root.ApprovedManifestHash}},
			Edges:          []domain.TrackerDependencyGraphEdge{{FromIssue: 100, ToIssue: 101, Kind: domain.TrackerDependencyGraphParentEdge}},
		}},
	}
	issue := func(native string) domain.Issue {
		return domain.Issue{ID: domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: native}, State: domain.IssueOpen, Assignees: []string{"alice"}}
	}
	tracker := dismantledRootTracker{&dependencyAdmissionTracker{
		fakeTracker:  &fakeTracker{issues: []domain.Issue{issue("acme/demo#101"), issue("acme/demo#88")}},
		observations: map[int]ports.GitHubDependencyObservation{88: {Issue: ports.GitHubDependencyIssue{Number: 88, State: "open"}}},
	}}
	spawner := &fakeSpawner{}

	if err := New(singleResolver(tracker), store, spawner, Config{Logger: discardLogger()}).Poll(context.Background()); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	if len(spawner.calls) != 1 || spawner.calls[0].IssueID != "github:acme/demo#88" {
		t.Fatalf("spawn calls = %+v, want only unrelated #88", spawner.calls)
	}
	if got := store.getSchedule("sched_member"); !strings.Contains(got.StatusReason, "dependency membership cannot be verified: root #100 manifest") {
		t.Fatalf("member schedule = %+v, want the named-root gate reason", got)
	}
}
