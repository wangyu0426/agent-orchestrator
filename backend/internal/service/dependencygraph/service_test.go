package dependencygraph

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

type graphStoreFake struct {
	project       domain.ProjectRecord
	projectFound  bool
	observation   domain.TrackerDependencyGraphObservation
	graphFound    bool
	projectLookup *string
	graphReads    *int
}

func (f graphStoreFake) GetProject(_ context.Context, id string) (domain.ProjectRecord, bool, error) {
	if f.projectLookup != nil {
		*f.projectLookup = id
	}
	return f.project, f.projectFound, nil
}

func (f graphStoreFake) GetTrackerDependencyGraphObservation(context.Context, string) (domain.TrackerDependencyGraphObservation, bool, error) {
	if f.graphReads != nil {
		*f.graphReads = *f.graphReads + 1
	}
	return f.observation, f.graphFound, nil
}

func TestGetScopesProjectLookupAndReturnsNotFoundBeforeGraphRead(t *testing.T) {
	var lookedUp string
	graphReads := 0
	service := New(graphStoreFake{projectLookup: &lookedUp, graphReads: &graphReads}, time.Minute, domain.ProjectDefaults{})
	_, err := service.Get(context.Background(), "not-a-project")
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "PROJECT_NOT_FOUND" || apiError.Kind != apierr.KindNotFound {
		t.Fatalf("Get error = %v, want PROJECT_NOT_FOUND", err)
	}
	if lookedUp != "not-a-project" || graphReads != 0 {
		t.Fatalf("project lookup=%q graph reads=%d, want scoped lookup and no graph read", lookedUp, graphReads)
	}
}

func TestGetReturnsFreshResolverGraphWithCurrentLinkedEvidence(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	project := graphProject()
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}}
	snapshot := graphSnapshot(now.Add(-time.Minute))
	service := New(graphStoreFake{
		project: project, projectFound: true,
		observation: domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: now.Add(-time.Minute)},
		graphFound:  true,
	}, 10*time.Minute, domain.ProjectDefaults{})
	service.clock = func() time.Time { return now }

	got, err := service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Freshness != domain.TrackerDependencyGraphFresh || !got.Complete || got.SnapshotID != "snapshot-1" {
		t.Fatalf("freshness/snapshot = %s/%v/%q", got.Freshness, got.Complete, got.SnapshotID)
	}
	if len(got.ConfiguredRoots) != 1 || len(got.Issues) != 3 || len(got.Edges) != 4 {
		t.Fatalf("graph sizes = roots:%d issues:%d edges:%d", len(got.ConfiguredRoots), len(got.Issues), len(got.Edges))
	}
	if got.Issues[1].ResolverState != domain.TrackerDependencyGraphBlocked || got.Issues[1].Reason != "explicit prerequisites are not complete" || len(got.Issues[1].SessionIDs) != 0 {
		t.Fatalf("blocked child = %#v", got.Issues[1])
	}
	if got.Issues[0].Completion.PRNumber != 17 || got.Issues[0].Completion.MergeCommitSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("completion evidence = %#v", got.Issues[0].Completion)
	}
}

func TestGetRetainsLastGoodGraphAndMarksFailedAttemptStale(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	snapshot := graphSnapshot(now.Add(-2 * time.Minute))
	service := New(graphStoreFake{
		project: graphProject(), projectFound: true,
		observation: domain.TrackerDependencyGraphObservation{
			Snapshot: &snapshot, LastAttemptAt: now.Add(-time.Minute), LastScanError: "temporary provider failure",
		},
		graphFound: true,
	}, 10*time.Minute, domain.ProjectDefaults{})
	service.clock = func() time.Time { return now }

	got, err := service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Freshness != domain.TrackerDependencyGraphStale || got.StaleReason != "latest_scan_failed" || !got.Complete {
		t.Fatalf("stale response = freshness:%s reason:%q complete:%v", got.Freshness, got.StaleReason, got.Complete)
	}
	if got.SnapshotID != snapshot.SnapshotID || len(got.Issues) != 3 || got.LastScanError != "temporary provider failure" {
		t.Fatalf("last-good data was not retained: %#v", got)
	}
}

func TestGetReportsUnavailableWhenOnlyFailedScanExists(t *testing.T) {
	service := New(graphStoreFake{
		project: graphProject(), projectFound: true,
		observation: domain.TrackerDependencyGraphObservation{
			LastAttemptAt: time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC), LastScanError: "credentials unavailable",
		},
		graphFound: true,
	}, 10*time.Minute, domain.ProjectDefaults{})

	got, err := service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Freshness != domain.TrackerDependencyGraphAbsent || got.Complete || len(got.Issues) != 0 || got.StaleReason != "scan_failed_without_a_complete_snapshot" {
		t.Fatalf("unavailable response = %#v", got)
	}
}

func TestGetMarksExpiredAndReconfiguredSnapshotsStale(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	snapshot := graphSnapshot(now.Add(-11 * time.Minute))
	project := graphProject()
	service := New(graphStoreFake{
		project: project, projectFound: true,
		observation: domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: snapshot.ObservedAt},
		graphFound:  true,
	}, 10*time.Minute, domain.ProjectDefaults{})
	service.clock = func() time.Time { return now }
	got, err := service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Freshness != domain.TrackerDependencyGraphStale || got.StaleReason != "snapshot_expired" {
		t.Fatalf("expired snapshot = %s / %s", got.Freshness, got.StaleReason)
	}

	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 999, ReleaseAssignee: "alice"}}
	service.store = graphStoreFake{
		project: project, projectFound: true,
		observation: domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: snapshot.ObservedAt},
		graphFound:  true,
	}
	got, err = service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Freshness != domain.TrackerDependencyGraphStale || got.StaleReason != "configured_roots_changed" {
		t.Fatalf("reconfigured snapshot = %s / %s", got.Freshness, got.StaleReason)
	}
}

func TestGetMarksChangedResolverInputsStale(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		change func(*domain.ProjectRecord)
	}{
		{
			name: "effective repository",
			change: func(project *domain.ProjectRecord) {
				project.Config.TrackerIntake.Repo = "acme/other"
			},
		},
		{
			name: "default branch",
			change: func(project *domain.ProjectRecord) {
				project.Config.DefaultBranch = "release"
			},
		},
		{
			name: "completion policy",
			change: func(project *domain.ProjectRecord) {
				project.Config.TrackerIntake.NoPRCompletionPolicy = domain.TrackerNoPRCompletionNever
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			project := graphProject()
			tc.change(&project)
			snapshot := graphSnapshot(now.Add(-time.Minute))
			service := New(graphStoreFake{
				project: project, projectFound: true,
				observation: domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: snapshot.ObservedAt},
				graphFound:  true,
			}, 10*time.Minute, domain.ProjectDefaults{})
			service.clock = func() time.Time { return now }

			got, err := service.Get(context.Background(), "demo")
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.Freshness != domain.TrackerDependencyGraphStale || got.StaleReason != "resolver_inputs_changed" {
				t.Fatalf("changed resolver inputs = %s / %s", got.Freshness, got.StaleReason)
			}
		})
	}
}

func TestGetMarksSnapshotWithoutResolverInputsStale(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	snapshot := graphSnapshot(now.Add(-time.Minute))
	snapshot.ResolverInputs = domain.TrackerDependencyGraphResolverInputs{}
	service := New(graphStoreFake{
		project: graphProject(), projectFound: true,
		observation: domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: snapshot.ObservedAt},
		graphFound:  true,
	}, 10*time.Minute, domain.ProjectDefaults{})
	service.clock = func() time.Time { return now }

	got, err := service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Freshness != domain.TrackerDependencyGraphStale || got.StaleReason != "resolver_inputs_changed" {
		t.Fatalf("legacy snapshot = %s / %s", got.Freshness, got.StaleReason)
	}
}

func graphProject() domain.ProjectRecord {
	return domain.ProjectRecord{ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git", Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{
		Enabled: true, Assignee: "alice", DependencyRoots: []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}},
	}}}
}

func graphSnapshot(observedAt time.Time) domain.TrackerDependencyGraphSnapshot {
	return domain.TrackerDependencyGraphSnapshot{
		SnapshotID: "snapshot-1", ObservedAt: observedAt,
		ResolverInputs: domain.TrackerDependencyGraphResolverInputs{
			Repository: "acme/demo", DefaultBranch: domain.DefaultBranchAuto, ExpectedBase: "main",
			NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		},
		Roots: []domain.TrackerDependencyGraphRoot{{Issue: 100, ReleaseAssignee: "alice"}},
		Issues: []domain.TrackerDependencyGraphIssue{
			{Number: 101, Scope: domain.TrackerDependencyGraphChild, ResolverState: domain.TrackerDependencyGraphDone,
				Completion: domain.TrackerDependencyGraphCompletion{Completed: true, PRNumber: 17, MergeCommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			{Number: 102, Scope: domain.TrackerDependencyGraphChild, ResolverState: domain.TrackerDependencyGraphBlocked,
				Reason: "explicit prerequisites are not complete", Blockers: []string{"#101:DONE"}, BlockedBy: []int{101}},
			{Number: 103, Scope: domain.TrackerDependencyGraphChild, ResolverState: domain.TrackerDependencyGraphReady, ReleaseEligible: true,
				Reason: "all explicit prerequisites are complete"},
		},
		Edges: []domain.TrackerDependencyGraphEdge{
			{FromIssue: 100, ToIssue: 101, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 101, ToIssue: 102, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 102, ToIssue: 103, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 102, ToIssue: 101, Kind: domain.TrackerDependencyGraphBlockedByEdge},
		},
	}
}

type schedulerStatusFake struct {
	status  domain.TrackerDependencySchedulerStatus
	queried []domain.ProjectID
}

func (f *schedulerStatusFake) TrackerDependencySchedulerStatus(projectID domain.ProjectID) (domain.TrackerDependencySchedulerStatus, bool) {
	f.queried = append(f.queried, projectID)
	return f.status, true
}

func TestGetAttachesSchedulerStatusOnlyForProjectsWithDependencyRoots(t *testing.T) {
	source := &schedulerStatusFake{status: domain.TrackerDependencySchedulerStatus{
		Health:  domain.TrackerDependencySchedulerFailing,
		Reasons: []domain.TrackerDependencySchedulerReason{{Code: domain.TrackerDependencySchedulerReleaseStalled, Message: "stalled"}},
	}}
	// Scheduler status is reported even before any snapshot exists: a
	// scheduler that never completes a cycle is exactly what it must expose.
	service := New(graphStoreFake{project: graphProject(), projectFound: true}, time.Minute, domain.ProjectDefaults{})
	service.SetSchedulerStatusSource(source)
	got, err := service.Get(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Scheduler == nil || got.Scheduler.Health != domain.TrackerDependencySchedulerFailing || got.Freshness != domain.TrackerDependencyGraphAbsent {
		t.Fatalf("view = %+v, want failing scheduler status alongside an unavailable graph", got)
	}

	noRoots := graphProject()
	noRoots.Config.TrackerIntake.DependencyRoots = nil
	service = New(graphStoreFake{project: noRoots, projectFound: true}, time.Minute, domain.ProjectDefaults{})
	service.SetSchedulerStatusSource(source)
	if got, err := service.Get(context.Background(), "demo"); err != nil || got.Scheduler != nil {
		t.Fatalf("no-roots view = %+v, %v; want no scheduler status", got.Scheduler, err)
	}
	if len(source.queried) != 1 {
		t.Fatalf("scheduler queried for %v, want only the project with dependency roots", source.queried)
	}

	service = New(graphStoreFake{project: graphProject(), projectFound: true}, time.Minute, domain.ProjectDefaults{})
	if got, err := service.Get(context.Background(), "demo"); err != nil || got.Scheduler != nil {
		t.Fatalf("without a scheduler: %+v, %v; want no scheduler status", got.Scheduler, err)
	}
}
