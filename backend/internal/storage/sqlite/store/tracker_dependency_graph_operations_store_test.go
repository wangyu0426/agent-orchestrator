package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestIssueReleaseGateAndOperationCreationSerialize(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	release, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 100, "")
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
	if _, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 100, ""); err != nil || allowed {
		t.Fatalf("active operation did not fence issue: allowed=%v err=%v", allowed, err)
	}
}

func TestIssueGateAndDependencyGraphPublicationSerialize(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	project := domain.ProjectRecord{
		ID: "demo", Path: "/tmp/demo", RepoOriginURL: "https://github.com/acme/demo.git",
		RegisteredAt: time.Now().UTC(), Config: domain.ProjectConfig{
			DefaultBranch: "auto",
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled: true, Provider: domain.TrackerProviderGitHub, Repo: "acme/demo", Assignee: "*",
				NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			},
		},
	}
	if err := store.UpsertProject(ctx, project); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	now := time.Now().UTC()
	operation := domain.TrackerDependencyGraphOperation{
		ID: "operation-publication-gate", ProjectID: "demo", Repository: "acme/demo", Identity: "alice", PlanHash: "publication-gate-hash",
		IdempotencyKey: "dag-publication-gate-001", State: "applying", GraphVerified: true,
		DefaultBranchSetting: "auto", ExpectedBase: "main",
		Plan: domain.TrackerDependencyGraphPlanRequest{
			RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "acme/demo#100"}},
		},
		IssueNumbers: map[string]int{"root": 100}, Preconditions: map[string]domain.TrackerDependencyGraphNodePrecondition{"root": {Number: 100}},
		IssueCreateAttempted: map[string]bool{}, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("create operation: %v", err)
	}
	release, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 101, "ordinary issue")
	if err != nil || !allowed {
		t.Fatalf("acquire gate for unrelated issue = allowed:%v err:%v", allowed, err)
	}
	started := make(chan struct{})
	published := make(chan error, 1)
	go func() {
		close(started)
		published <- store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(time.Second), domain.ProjectDefaults{})
	}()
	<-started
	select {
	case err := <-published:
		t.Fatalf("publication crossed an active intake gate: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	release()
	select {
	case err := <-published:
		if err != nil {
			t.Fatalf("publish after gate release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("dependency graph publication did not resume after gate release")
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
		BlockerGraph:         map[int][]int{100: {150}, 150: {160}, 160: {}},
		IssueCreateAttempted: map[string]bool{}, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("create operation: %v", err)
	}
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100, ""); err != nil || !fenced {
		t.Fatalf("issue fence before publication = %v, %v", fenced, err)
	}
	if fenced, err := store.IsTrackerDependencyGraphRootFenced(ctx, "demo", 100, ""); err != nil || !fenced {
		t.Fatalf("root fence before publication = %v, %v", fenced, err)
	}
	if err := store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(time.Second), domain.ProjectDefaults{}); err == nil {
		t.Fatal("published operation before graph verification")
	}
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100, ""); err != nil || !fenced {
		t.Fatalf("failed publication lost its fence: %v, %v", fenced, err)
	}
	operation.GraphVerified = true
	if err := store.UpdateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("persist verified state: %v", err)
	}
	if err := store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(2*time.Second), domain.ProjectDefaults{}); err != nil {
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
		{"issue", func() (bool, error) { return store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100, "") }},
		{"root", func() (bool, error) { return store.IsTrackerDependencyGraphRootFenced(ctx, "demo", 100, "") }},
	} {
		if fenced, err := check.call(); err != nil || fenced {
			t.Fatalf("%s fence after publication = %v, %v", check.name, fenced, err)
		}
	}
	got, found, err := store.GetTrackerDependencyGraphOperationByKey(ctx, "demo", operation.IdempotencyKey)
	if err != nil || !found || got.State != "published" || !got.GraphVerified || len(got.BlockerGraph) != 3 || !equalOperationBlockerGraph(got.BlockerGraph, operation.BlockerGraph) {
		t.Fatalf("operation after publication = %#v found=%v err=%v", got, found, err)
	}
}

func TestBackfillProjectRepoOriginURLPreservesPublishedConfig(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	project := domain.ProjectRecord{
		ID: "demo", Path: "/tmp/demo", RegisteredAt: time.Now().UTC(),
		Config: domain.ProjectConfig{SessionPrefix: "preserve-config"},
	}
	if err := store.UpsertProject(ctx, project); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, found, err := store.GetProject(ctx, project.ID); err != nil || !found {
		t.Fatalf("read stale project before publication: found=%v err=%v", found, err)
	}
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}}
	if err := store.UpsertProject(ctx, project); err != nil {
		t.Fatalf("publish root into project config: %v", err)
	}
	if err := store.BackfillProjectRepoOriginURL(ctx, project.ID, "https://github.com/acme/demo.git"); err != nil {
		t.Fatalf("backfill repository origin: %v", err)
	}
	got, found, err := store.GetProject(ctx, project.ID)
	if err != nil || !found {
		t.Fatalf("read project after backfill: found=%v err=%v", found, err)
	}
	if got.RepoOriginURL != "https://github.com/acme/demo.git" {
		t.Fatalf("RepoOriginURL = %q, want discovered origin", got.RepoOriginURL)
	}
	if got.Config.SessionPrefix != "preserve-config" || len(got.Config.TrackerIntake.DependencyRoots) != 1 || got.Config.TrackerIntake.DependencyRoots[0].Issue != 100 {
		t.Fatalf("project config after origin backfill = %+v, want published root and unrelated settings preserved", got.Config)
	}
}

func equalOperationBlockerGraph(left, right map[int][]int) bool {
	if len(left) != len(right) {
		return false
	}
	for issue, blockers := range left {
		other, exists := right[issue]
		if !exists || len(blockers) != len(other) {
			return false
		}
		for index, blocker := range blockers {
			if other[index] != blocker {
				return false
			}
		}
	}
	return true
}

func TestTrackerDependencyGraphOperationFencesAttemptedCreateByMarker(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	now := time.Now().UTC()
	operation := domain.TrackerDependencyGraphOperation{
		ID: "operation-ambiguous-create", ProjectID: "demo", Repository: "acme/demo", Identity: "alice",
		PlanHash: "ambiguous-create-hash", IdempotencyKey: "dag-ambiguous-create-0001", State: "applying",
		Plan: domain.TrackerDependencyGraphPlanRequest{
			RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			Nodes: []domain.TrackerDependencyGraphPlanNode{
				{Key: "root", Issue: "acme/demo#100"},
				{Key: "child", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Prepared issue", Body: "prepared body"}, ParentKey: "root"},
			},
		},
		IssueNumbers:         map[string]int{"root": 100},
		IssueCreateAttempted: map[string]bool{"child": false},
		CreatedAt:            now, UpdatedAt: now,
	}
	if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("create operation: %v", err)
	}

	marker := domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, "child")
	issueBody := "prepared body\n\n" + marker
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 201, issueBody); err != nil || fenced {
		t.Fatalf("issue before create attempt was fenced = %v, %v", fenced, err)
	}
	operation.IssueCreateAttempted["child"] = true
	operation.UpdatedAt = now.Add(time.Second)
	if err := store.UpdateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("persist create attempt: %v", err)
	}
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 201, issueBody); err != nil || !fenced {
		t.Fatalf("unreconciled created issue fence = %v, %v", fenced, err)
	}
	if _, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 201, issueBody); err != nil || allowed {
		t.Fatalf("unreconciled created issue gate = allowed:%v err:%v", allowed, err)
	}
	if fenced, err := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 202, "unrelated issue"); err != nil || fenced {
		t.Fatalf("unrelated issue fence = %v, %v", fenced, err)
	}
}

func TestQuarantinedOperationReleasesProjectSlotAndKeepsScopedFences(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	now := time.Now().UTC()
	operation := domain.TrackerDependencyGraphOperation{
		ID: "operation-quarantine", ProjectID: "demo", Repository: "acme/demo", Identity: "alice",
		PlanHash: "quarantine-plan-hash", IdempotencyKey: "dag-quarantine-operation-01", State: "applying",
		Plan: domain.TrackerDependencyGraphPlanRequest{
			RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			Nodes: []domain.TrackerDependencyGraphPlanNode{
				{Key: "root", Issue: "acme/demo#100"},
				{Key: "child", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Prepared"}, ParentKey: "root"},
			},
		},
		IssueNumbers: map[string]int{"root": 100}, IssueCreateAttempted: map[string]bool{"child": true},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("create operation: %v", err)
	}
	operation.State = "quarantined"
	operation.QuarantinedIssueNumbers = []int{201}
	operation.Recovery = &domain.TrackerDependencyGraphRecoveryAudit{
		Action: domain.TrackerDependencyGraphRecoveryQuarantine, Operator: "alice", Reason: "ambiguous create response",
		AttemptedIssueCreateKeys: []string{"child"}, AffectedIssueNumbers: []int{201},
		UnresolvedCreateKeys: []string{"child"}, At: now.Add(time.Second),
	}
	operation.UpdatedAt = now.Add(time.Second)
	if err := store.TerminateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatalf("quarantine operation: %v", err)
	}
	got, found, err := store.GetTrackerDependencyGraphOperationByID(ctx, operation.ID)
	if err != nil || !found || got.State != "quarantined" || got.Recovery == nil || got.Recovery.Reason != "ambiguous create response" {
		t.Fatalf("durable recovery record = %#v found=%v err=%v", got, found, err)
	}
	checks := []struct {
		name string
		call func() (bool, error)
		want bool
	}{
		{name: "affected issue", call: func() (bool, error) { return store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 201, "") }, want: true},
		{name: "unresolved marker", call: func() (bool, error) {
			marker := domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, "child")
			return store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 202, marker)
		}, want: true},
		{name: "unresolved marker used as root", call: func() (bool, error) {
			marker := domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, "child")
			return store.IsTrackerDependencyGraphRootFenced(ctx, "demo", 202, marker)
		}, want: true},
		{name: "unrelated issue", call: func() (bool, error) {
			return store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 203, "ordinary issue")
		}, want: false},
		{name: "unaffected root", call: func() (bool, error) { return store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100, "") }, want: false},
		{name: "unaffected root registration", call: func() (bool, error) { return store.IsTrackerDependencyGraphRootFenced(ctx, "demo", 100, "") }, want: false},
	}
	for _, check := range checks {
		if got, err := check.call(); err != nil || got != check.want {
			t.Errorf("%s fence = %v, %v; want %v", check.name, got, err, check.want)
		}
	}

	newOperation := operation
	newOperation.ID = "operation-after-quarantine"
	newOperation.IdempotencyKey = "dag-quarantine-operation-02"
	newOperation.PlanHash = "new-plan-hash"
	newOperation.State = "applying"
	newOperation.Recovery = nil
	newOperation.QuarantinedIssueNumbers = nil
	newOperation.CreatedAt = now.Add(2 * time.Second)
	newOperation.UpdatedAt = newOperation.CreatedAt
	if err := store.CreateTrackerDependencyGraphOperation(ctx, newOperation); err != nil {
		t.Fatalf("new operation did not acquire the released project slot: %v", err)
	}
}

func TestTrackerDependencyGraphPublicationUsesEffectiveDefaultAssignee(t *testing.T) {
	for _, test := range []struct {
		name            string
		defaultAssignee string
		wantPublish     bool
	}{
		{name: "matching default", defaultAssignee: "alice", wantPublish: true},
		{name: "changed default", defaultAssignee: "bob"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := sqlitetest.MustOpen(t)
			ctx := context.Background()
			project := domain.ProjectRecord{
				ID: "demo", Path: "/tmp/demo", RepoOriginURL: "https://github.com/acme/demo.git",
				RegisteredAt: time.Now().UTC(), Config: domain.ProjectConfig{
					DefaultBranch: "auto", SessionPrefix: "preserve-this",
					TrackerIntake: domain.TrackerIntakeConfig{
						Enabled: true, Provider: domain.TrackerProviderGitHub, Repo: "acme/demo", Assignee: "",
						NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
					},
				},
			}
			if err := store.UpsertProject(ctx, project); err != nil {
				t.Fatalf("seed project: %v", err)
			}
			now := time.Now().UTC()
			operation := domain.TrackerDependencyGraphOperation{
				ID: "operation-effective-assignee", ProjectID: "demo", Repository: "acme/demo", Identity: "alice",
				PlanHash: "effective-assignee-hash", IdempotencyKey: "dag-effective-assignee-0001", State: "applying",
				Plan: domain.TrackerDependencyGraphPlanRequest{
					RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
					Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "acme/demo#100"}},
				},
				DefaultBranchSetting: "auto", ExpectedBase: "main", GraphVerified: true,
				IssueNumbers: map[string]int{"root": 100}, Preconditions: map[string]domain.TrackerDependencyGraphNodePrecondition{"root": {Number: 100}},
				IssueCreateAttempted: map[string]bool{}, CreatedAt: now, UpdatedAt: now,
			}
			if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
				t.Fatalf("create operation: %v", err)
			}

			err := store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(time.Second), domain.ProjectDefaults{TrackerIntakeAssignee: test.defaultAssignee})
			if test.wantPublish && err != nil {
				t.Fatalf("publish with inherited assignee: %v", err)
			}
			if !test.wantPublish && err == nil {
				t.Fatal("publication accepted a daemon default that differs from the approved assignee")
			}
			project, found, readErr := store.GetProject(ctx, "demo")
			if readErr != nil || !found {
				t.Fatalf("read project: found=%v err=%v", found, readErr)
			}
			operationAfter, found, readErr := store.GetTrackerDependencyGraphOperationByKey(ctx, "demo", operation.IdempotencyKey)
			if readErr != nil || !found {
				t.Fatalf("read operation: found=%v err=%v", found, readErr)
			}
			if test.wantPublish {
				if operationAfter.State != "published" || project.Config.TrackerIntake.Assignee != "alice" || len(project.Config.TrackerIntake.DependencyRoots) != 1 || project.Config.TrackerIntake.DependencyRoots[0] != (domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice"}) {
					t.Fatalf("published config/operation = %#v / %#v", project.Config.TrackerIntake, operationAfter)
				}
				if err := project.Config.Validate(); err != nil {
					t.Fatalf("published project settings do not validate for later updates: %v", err)
				}
				if fenced, fenceErr := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100, ""); fenceErr != nil || fenced {
					t.Fatalf("issue fence after publication = %v, %v", fenced, fenceErr)
				}
			} else if operationAfter.State != "applying" || len(project.Config.TrackerIntake.DependencyRoots) != 0 {
				t.Fatalf("rejected publication changed state/config: operation=%#v config=%#v", operationAfter, project.Config.TrackerIntake)
			} else if fenced, fenceErr := store.IsTrackerDependencyGraphIssueFenced(ctx, "demo", 100, ""); fenceErr != nil || !fenced {
				t.Fatalf("rejected publication lost issue fence: fenced=%v err=%v", fenced, fenceErr)
			}
		})
	}
}

func approvalProject(roots ...domain.TrackerDependencyRoot) domain.ProjectRecord {
	return domain.ProjectRecord{
		ID: "demo", Path: "/tmp/demo", RepoOriginURL: "https://github.com/acme/demo.git",
		RegisteredAt: time.Now().UTC(), Config: domain.ProjectConfig{
			DefaultBranch: "auto", SessionPrefix: "preserve-this",
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled: true, Provider: domain.TrackerProviderGitHub, Repo: "acme/demo", Assignee: "*",
				NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				DependencyRoots:      roots,
			},
		},
	}
}

func TestPublishPinsTheApprovedManifestRevisionOfTheRoot(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	if err := store.UpsertProject(ctx, approvalProject()); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("c", 64)
	now := time.Now().UTC()
	operation := domain.TrackerDependencyGraphOperation{
		ID: "operation-pin", ProjectID: "demo", Repository: "acme/demo", Identity: "alice", PlanHash: "hash-1",
		IdempotencyKey: "dag-key-00000002", State: "applying", GraphVerified: true, ManifestHash: hash,
		Plan: domain.TrackerDependencyGraphPlanRequest{
			RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "acme/demo#100"}},
		},
		DefaultBranchSetting: "auto", ExpectedBase: "main", IssueNumbers: map[string]int{"root": 100},
		Preconditions:        map[string]domain.TrackerDependencyGraphNodePrecondition{"root": {Number: 100}},
		BlockerGraph:         map[int][]int{100: {}},
		IssueCreateAttempted: map[string]bool{}, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, now.Add(time.Second), domain.ProjectDefaults{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	project, _, err := store.GetProject(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := project.Config.TrackerIntake.DependencyRoots
	if len(got) != 1 || got[0].Issue != 100 || got[0].ApprovedManifestHash != hash {
		t.Fatalf("roots = %#v, want root #100 pinned to the plan's manifest revision", got)
	}
}

func TestApproveRootManifestIsACompareAndSetFromThePreviousRevision(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	if err := store.UpsertProject(ctx, approvalProject(
		domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice"},
		domain.TrackerDependencyRoot{Issue: 200, ReleaseAssignee: "alice", ApprovedManifestHash: c},
	)); err != nil {
		t.Fatal(err)
	}
	approved := func() (string, string) {
		project, _, err := store.GetProject(ctx, "demo")
		if err != nil {
			t.Fatal(err)
		}
		roots := project.Config.TrackerIntake.DependencyRoots
		return roots[0].ApprovedManifestHash, roots[1].ApprovedManifestHash
	}
	if err := store.ApproveTrackerDependencyRootManifest(ctx, "demo", 100, "", a); err != nil {
		t.Fatalf("initial approval: %v", err)
	}
	if err := store.ApproveTrackerDependencyRootManifest(ctx, "demo", 100, "", b); !errors.Is(err, domain.ErrManifestApprovalStale) {
		t.Fatalf("approval from a stale previous revision = %v, want ErrManifestApprovalStale", err)
	}
	if got, other := approved(); got != a || other != c {
		t.Fatalf("approved = %q/%q, want %q and the independent root untouched", got, other, a)
	}
	if err := store.ApproveTrackerDependencyRootManifest(ctx, "demo", 100, a, b); err != nil {
		t.Fatalf("approved transition: %v", err)
	}
	if got, other := approved(); got != b || other != c {
		t.Fatalf("approved = %q/%q after transition", got, other)
	}
	if err := store.ApproveTrackerDependencyRootManifest(ctx, "demo", 999, "", a); err == nil {
		t.Fatal("approved a root that is not configured")
	}
	if err := store.ApproveTrackerDependencyRootManifest(ctx, "demo", 100, b, "not-a-hash"); err == nil {
		t.Fatal("accepted a malformed hash")
	}
	project, _, _ := store.GetProject(ctx, "demo")
	if project.Config.SessionPrefix != "preserve-this" {
		t.Fatalf("approval clobbered other config: %#v", project.Config)
	}
}

func TestRegisterRootManifestIsAtomicCASAndInfersReleaseAssignee(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	ptr := func(s string) *string { return &s }

	if err := store.UpsertProject(ctx, approvalProject(
		domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: a},
	)); err != nil {
		t.Fatal(err)
	}

	// First registration with non-nil previous fails without mutating roots.
	if _, _, err := store.RegisterTrackerDependencyRootManifest(ctx, "demo", 200, ptr(a), b, domain.ProjectDefaults{}); !errors.Is(err, domain.ErrManifestApprovalStale) {
		t.Fatalf("new root with previous hash = %v, want ErrManifestApprovalStale", err)
	}
	project, _, _ := store.GetProject(ctx, "demo")
	if len(project.Config.TrackerIntake.DependencyRoots) != 1 {
		t.Fatalf("failed registration mutated roots: %#v", project.Config.TrackerIntake.DependencyRoots)
	}

	// First registration with nil previous infers the existing releaseAssignee.
	changed, assignee, err := store.RegisterTrackerDependencyRootManifest(ctx, "demo", 200, nil, b, domain.ProjectDefaults{})
	if err != nil || !changed || assignee != "alice" {
		t.Fatalf("register new root = (changed=%v, assignee=%q, err=%v), want (true, alice, nil)", changed, assignee, err)
	}
	project, _, _ = store.GetProject(ctx, "demo")
	roots := project.Config.TrackerIntake.DependencyRoots
	if len(roots) != 2 || roots[1].Issue != 200 || roots[1].ReleaseAssignee != "alice" || roots[1].ApprovedManifestHash != b {
		t.Fatalf("roots after first register = %#v", roots)
	}
	if project.Config.SessionPrefix != "preserve-this" {
		t.Fatalf("registration clobbered other config: %#v", project.Config)
	}

	// Idempotent repeat returns changed=false.
	changed, _, err = store.RegisterTrackerDependencyRootManifest(ctx, "demo", 200, ptr(b), b, domain.ProjectDefaults{})
	if err != nil || changed {
		t.Fatalf("repeat register = (changed=%v, err=%v), want (false, nil)", changed, err)
	}

	// Stale or nil previous on an already-approved root fails closed.
	if _, _, err := store.RegisterTrackerDependencyRootManifest(ctx, "demo", 200, nil, a, domain.ProjectDefaults{}); !errors.Is(err, domain.ErrManifestApprovalStale) {
		t.Fatalf("update with nil previous = %v, want ErrManifestApprovalStale", err)
	}
	if _, _, err := store.RegisterTrackerDependencyRootManifest(ctx, "demo", 200, ptr(a), a, domain.ProjectDefaults{}); !errors.Is(err, domain.ErrManifestApprovalStale) {
		t.Fatalf("update with stale previous = %v, want ErrManifestApprovalStale", err)
	}

	// Update with matching previous succeeds.
	changed, _, err = store.RegisterTrackerDependencyRootManifest(ctx, "demo", 200, ptr(b), a, domain.ProjectDefaults{})
	if err != nil || !changed {
		t.Fatalf("update root = (changed=%v, err=%v), want (true, nil)", changed, err)
	}
	project, _, _ = store.GetProject(ctx, "demo")
	if got := project.Config.TrackerIntake.DependencyRoots[1].ApprovedManifestHash; got != a {
		t.Fatalf("updated hash = %q, want %q", got, a)
	}
}

func TestRegisterRootManifestFailsClosedOnAmbiguousOrMissingAssigneeAndLimit(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	a := strings.Repeat("a", 64)

	ambiguous := approvalProject(
		domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: a},
		domain.TrackerDependencyRoot{Issue: 101, ReleaseAssignee: "bob", ApprovedManifestHash: a},
	)
	ambiguous.ID = "ambiguous"
	ambiguous.Config.TrackerIntake.Assignee = "*"
	if err := store.UpsertProject(ctx, ambiguous); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RegisterTrackerDependencyRootManifest(ctx, "ambiguous", 200, nil, a, domain.ProjectDefaults{}); !errors.Is(err, domain.ErrDependencyRootAssigneeAmbiguous) {
		t.Fatalf("ambiguous assignees = %v, want ErrDependencyRootAssigneeAmbiguous", err)
	}
	got, _, _ := store.GetProject(ctx, "ambiguous")
	if len(got.Config.TrackerIntake.DependencyRoots) != 2 {
		t.Fatalf("ambiguous failure mutated roots: %#v", got.Config.TrackerIntake.DependencyRoots)
	}

	wildcard := approvalProject()
	wildcard.ID = "wildcard"
	wildcard.Config.TrackerIntake.Assignee = "*"
	if err := store.UpsertProject(ctx, wildcard); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RegisterTrackerDependencyRootManifest(ctx, "wildcard", 200, nil, a, domain.ProjectDefaults{}); !errors.Is(err, domain.ErrDependencyRootAssigneeMissing) {
		t.Fatalf("wildcard-only assignee = %v, want ErrDependencyRootAssigneeMissing", err)
	}

	fullRoots := make([]domain.TrackerDependencyRoot, domain.MaxTrackerDependencyRoots)
	for i := range fullRoots {
		fullRoots[i] = domain.TrackerDependencyRoot{Issue: i + 1, ReleaseAssignee: "alice", ApprovedManifestHash: a}
	}
	full := approvalProject(fullRoots...)
	full.ID = "full"
	if err := store.UpsertProject(ctx, full); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RegisterTrackerDependencyRootManifest(ctx, "full", 999, nil, a, domain.ProjectDefaults{}); !errors.Is(err, domain.ErrDependencyRootLimitReached) {
		t.Fatalf("full project = %v, want ErrDependencyRootLimitReached", err)
	}
}

func TestRemoveTrackerDependencyRootClearsConfigAndApproval(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	a := strings.Repeat("a", 64)
	b := strings.Repeat("b", 64)
	project := approvalProject(
		domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: a},
		domain.TrackerDependencyRoot{Issue: 177, ReleaseAssignee: "alice", ApprovedManifestHash: b},
	)
	if err := store.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}

	// Removing an unconfigured root is a no-op with removed=false.
	removed, prev, remaining, err := store.RemoveTrackerDependencyRoot(ctx, "demo", 999)
	if err != nil || removed || prev != "" || remaining != 2 {
		t.Fatalf("remove missing = (%v, %q, %d, %v), want (false, \"\", 2, nil)", removed, prev, remaining, err)
	}

	// Removing root #177 removes both config entry and its approved manifest hash.
	removed, prev, remaining, err = store.RemoveTrackerDependencyRoot(ctx, "demo", 177)
	if err != nil || !removed || prev != b || remaining != 1 {
		t.Fatalf("remove #177 = (%v, %q, %d, %v), want (true, %q, 1, nil)", removed, prev, remaining, err, b)
	}
	got, _, err := store.GetProject(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Config.TrackerIntake.DependencyRoots) != 1 || got.Config.TrackerIntake.DependencyRoots[0].Issue != 100 || got.Config.TrackerIntake.DependencyRoots[0].ApprovedManifestHash != a {
		t.Fatalf("roots after removing #177 = %#v", got.Config.TrackerIntake.DependencyRoots)
	}

	// Removing the last root leaves an empty slice.
	removed, prev, remaining, err = store.RemoveTrackerDependencyRoot(ctx, "demo", 100)
	if err != nil || !removed || prev != a || remaining != 0 {
		t.Fatalf("remove #100 = (%v, %q, %d, %v), want (true, %q, 0, nil)", removed, prev, remaining, err, a)
	}
	got, _, _ = store.GetProject(ctx, "demo")
	if len(got.Config.TrackerIntake.DependencyRoots) != 0 {
		t.Fatalf("roots after removing last = %#v, want empty", got.Config.TrackerIntake.DependencyRoots)
	}
}

func TestUpdateProjectSettingsIfUnchangedBlocksOnDependencyGraphIssueGate(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	a := strings.Repeat("a", 64)
	project := approvalProject(
		domain.TrackerDependencyRoot{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: a},
	)
	if err := store.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}

	release, allowed, err := store.AcquireTrackerDependencyGraphIssueGate(ctx, "demo", 101, "body")
	if err != nil || !allowed {
		t.Fatalf("AcquireTrackerDependencyGraphIssueGate = (%v, %v), want allowed", allowed, err)
	}

	cleared := project.Config
	cleared.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{}
	done := make(chan error, 1)
	go func() {
		updated, err := store.UpdateProjectSettingsIfUnchanged(ctx, "demo", project.DisplayName, project.Config, project.DisplayName, cleared)
		if err == nil && !updated {
			err = errors.New("expected settings update to succeed after gate release")
		}
		done <- err
	}()

	select {
	case err := <-done:
		release()
		t.Fatalf("UpdateProjectSettingsIfUnchanged bypassed dependency graph issue gate (err=%v)", err)
	case <-time.After(75 * time.Millisecond):
	}

	// While the release lease is held, the root must still be present.
	got, _, err := store.GetProject(ctx, "demo")
	if err != nil {
		release()
		t.Fatal(err)
	}
	if len(got.Config.TrackerIntake.DependencyRoots) != 1 {
		release()
		t.Fatalf("roots cleared while issue gate was held: %#v", got.Config.TrackerIntake.DependencyRoots)
	}

	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("UpdateProjectSettingsIfUnchanged after gate release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("UpdateProjectSettingsIfUnchanged remained blocked after gate release")
	}
	got, _, err = store.GetProject(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Config.TrackerIntake.DependencyRoots) != 0 {
		t.Fatalf("roots after gate release and settings clear = %#v, want empty", got.Config.TrackerIntake.DependencyRoots)
	}
}
