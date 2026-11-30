package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestTrackerDependencyGraphFailureRetainsLastGoodSnapshot(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	observedAt := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	snapshot := domain.TrackerDependencyGraphSnapshot{
		SnapshotID: "snapshot-1",
		ObservedAt: observedAt,
		ResolverInputs: domain.TrackerDependencyGraphResolverInputs{
			Repository: "acme/demo", DefaultBranch: "main", ExpectedBase: "main",
			NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		},
		Roots:  []domain.TrackerDependencyGraphRoot{{Issue: 100, ReleaseAssignee: "alice"}},
		Issues: []domain.TrackerDependencyGraphIssue{{Number: 101, ResolverState: domain.TrackerDependencyGraphReady}},
		Edges:  []domain.TrackerDependencyGraphEdge{{FromIssue: 100, ToIssue: 101, Kind: domain.TrackerDependencyGraphParentEdge}},
	}
	if err := store.SaveTrackerDependencyGraphSnapshot(ctx, "demo", snapshot); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}

	attemptedAt := observedAt.Add(time.Minute)
	if err := store.RecordTrackerDependencyGraphFailure(ctx, "demo", attemptedAt, "temporary provider failure"); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	got, found, err := store.GetTrackerDependencyGraphObservation(ctx, "demo")
	if err != nil || !found {
		t.Fatalf("read observation: found=%v err=%v", found, err)
	}
	if got.Snapshot == nil || got.Snapshot.SnapshotID != snapshot.SnapshotID || len(got.Snapshot.Issues) != 1 {
		t.Fatalf("last-good snapshot = %#v, want snapshot %q intact", got.Snapshot, snapshot.SnapshotID)
	}
	if got.Snapshot.ResolverInputs != snapshot.ResolverInputs {
		t.Fatalf("last-good resolver inputs = %#v, want %#v", got.Snapshot.ResolverInputs, snapshot.ResolverInputs)
	}
	if !got.LastAttemptAt.Equal(attemptedAt) || got.LastScanError != "temporary provider failure" {
		t.Fatalf("latest attempt = %s / %q, want %s and failure", got.LastAttemptAt, got.LastScanError, attemptedAt)
	}
}

func TestTrackerDependencyGraphSnapshotClearsPreviousFailure(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	attemptedAt := time.Date(2026, 11, 29, 14, 1, 0, 0, time.UTC)
	if err := store.RecordTrackerDependencyGraphFailure(ctx, "demo", attemptedAt, "temporary provider failure"); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	snapshot := domain.TrackerDependencyGraphSnapshot{SnapshotID: "snapshot-2", ObservedAt: attemptedAt.Add(time.Minute)}
	if err := store.SaveTrackerDependencyGraphSnapshot(ctx, "demo", snapshot); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}
	got, found, err := store.GetTrackerDependencyGraphObservation(ctx, "demo")
	if err != nil || !found {
		t.Fatalf("read observation: found=%v err=%v", found, err)
	}
	if got.Snapshot == nil || got.Snapshot.SnapshotID != snapshot.SnapshotID || got.LastScanError != "" || !got.LastAttemptAt.Equal(snapshot.ObservedAt) {
		t.Fatalf("observation = %#v, want new snapshot and cleared failure", got)
	}
}
