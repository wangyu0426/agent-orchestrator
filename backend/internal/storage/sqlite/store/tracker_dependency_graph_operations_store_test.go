package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestIssueReleaseGateAndOperationCreationSerialize(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	release, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 100)
	if err != nil || !allowed {
		t.Fatalf("acquire before operation = allowed:%v err:%v", allowed, err)
	}
	op := domain.TrackerDependencyGraphOperation{
		ID: "operation-gate", ProjectID: "demo", Repository: "acme/demo", Identity: "alice", PlanHash: "hash",
		IdempotencyKey: "dag-key-00000002", State: "applying", Plan: domain.TrackerDependencyGraphPlanRequest{
			RootKey: "root", ReleaseAssignee: "alice", Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "acme/demo#100"}},
		},
		IssueNumbers: map[string]int{"root": 100}, Preconditions: map[string]domain.TrackerDependencyGraphNodePrecondition{},
		IssueCreateAttempted: map[string]bool{}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	started := make(chan struct{})
	created := make(chan error, 1)
	go func() {
		close(started)
		created <- store.CreateTrackerDependencyGraphOperation(ctx, op)
	}()
	<-started
	select {
	case err := <-created:
		t.Fatalf("operation creation crossed an active release gate: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	release()
	select {
	case err := <-created:
		if err != nil {
			t.Fatalf("create operation after gate release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("operation creation did not resume after release gate")
	}
	if _, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 100); err != nil || allowed {
		t.Fatalf("active operation did not fence issue: allowed=%v err=%v", allowed, err)
	}
}

func TestTrackerDependencyGraphOperationFencesUntilAtomicRootPublication(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	project := domain.ProjectRecord{
		ID: "demo", Path: "/tmp/demo", RepoOriginURL: "https://github.com/acme/demo.git",
		RegisteredAt: time.Now().UTC(), Config: domain.ProjectConfig{
			DefaultBranch: "auto", SessionPrefix: "preserve-this",
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled: true, Provider: domain.TrackerProviderGitHub, Repo: "acme/demo", Assignee: "*",
				NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				DependencyRoots:      []domain.TrackerDependencyRoot{{Issue: 90, ReleaseAssignee: "bob"}},
			},
		},
	}
	if err := store.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	operation := domain.TrackerDependencyGraphOperation{
		ID: "operation-1", ProjectID: "demo", Repository: "acme/demo", Identity: "alice", PlanHash: "hash-1",
		IdempotencyKey: "dag-key-00000001", State: "applying",
		Plan: domain.TrackerDependencyGraphPlanRequest{
			RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "acme/demo#100"}},
		},
		DefaultBranchSetting: "auto", ExpectedBase: "main", IssueNumbers: map[string]int{"root": 100},
		Preconditions:        map[string]domain.TrackerDependencyGraphNodePrecondition{"root": {Number: 100}},
		IssueCreateAttempted: map[string]bool{}, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("create operation: %v", err)
	}
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100); err != nil || !fenced {
		t.Fatalf("issue fence before publication = %v, %v", fenced, err)
	}
	if fenced, err := store.IsTrackerDependencyGraphRootFenced(ctx, "demo", 100); err != nil || !fenced {
		t.Fatalf("root fence before publication = %v, %v", fenced, err)
	}
	if err := store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(time.Second)); err == nil {
		t.Fatal("published operation before graph verification")
	}
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100); err != nil || !fenced {
		t.Fatalf("failed publication lost its fence: %v, %v", fenced, err)
	}
	operation.GraphVerified = true
	if err := store.UpdateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("persist verified state: %v", err)
	}
	if err := store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(2*time.Second)); err != nil {
		t.Fatalf("publish verified graph: %v", err)
	}
	project, found, err := store.GetProject(ctx, "demo")
	if err != nil || !found {
		t.Fatalf("read project: found=%v err=%v", found, err)
	}
	if project.Config.SessionPrefix != "preserve-this" || len(project.Config.TrackerIntake.DependencyRoots) != 2 || project.Config.TrackerIntake.DependencyRoots[0].Issue != 90 || project.Config.TrackerIntake.DependencyRoots[1] != (domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice"}) {
		t.Fatalf("project configuration was not additively preserved: %#v", project.Config)
	}
	for _, check := range []struct {
		name string
		call func() (bool, error)
	}{
		{"issue", func() (bool, error) { return store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100) }},
		{"root", func() (bool, error) { return store.IsTrackerDependencyGraphRootFenced(ctx, "demo", 100) }},
	} {
		if fenced, err := check.call(); err != nil || fenced {
			t.Fatalf("%s fence after publication = %v, %v", check.name, fenced, err)
		}
	}
	got, found, err := store.GetTrackerDependencyGraphOperationByKey(ctx, "demo", operation.IdempotencyKey)
	if err != nil || !found || got.State != "published" || !got.GraphVerified {
		t.Fatalf("operation after publication = %#v found=%v err=%v", got, found, err)
	}
}
