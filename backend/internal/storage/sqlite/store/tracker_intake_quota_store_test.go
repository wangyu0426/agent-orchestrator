package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestTrackerIntakeQuotaDeferralRoundTripAndDelete(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, store, "demo")
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	floor := 20.0
	deferral := domain.TrackerIntakeQuotaDeferral{
		ProjectID: "demo", IssueID: "github:acme/demo#42",
		RouteConstraints: []domain.WorkerQuotaTarget{{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"}},
		QuotaWindows: []domain.TrackerIntakeQuotaWindow{
			{
				Target:   domain.WorkerQuotaTarget{Harness: domain.HarnessCodex, Model: "luna-max", Effort: "high"},
				BucketID: "session", ObservedAt: now, ValidUntil: now.Add(time.Hour), ResetAt: now.Add(30 * time.Minute),
				Remaining: floor, RemainingKnown: true, ReserveFloor: floor, HasReserveFloor: true, Fresh: true, Decision: "quota_reserved",
			},
		},
		Decision: "quota_reserved", Reason: "no otherwise-compatible worker route is admissible; at least one route is at or below its configured quota reserve floor",
		ResetHintAt: now.Add(30 * time.Minute),
		NextCheckAt: now.Add(5 * time.Minute), LastQuotaObservationAt: now, UpdatedAt: now,
	}
	if err := store.UpsertTrackerIntakeQuotaDeferral(ctx, deferral); err != nil {
		t.Fatalf("upsert deferral: %v", err)
	}
	got, err := store.ListTrackerIntakeQuotaDeferrals(ctx, "demo")
	if err != nil {
		t.Fatalf("list deferrals: %v", err)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0], deferral) {
		t.Fatalf("deferrals = %#v, want %#v", got, []domain.TrackerIntakeQuotaDeferral{deferral})
	}

	// A later observation updates the existing issue row instead of creating a
	// second pending task.
	deferral.Reason = "weekly quota still exhausted"
	deferral.UpdatedAt = now.Add(time.Minute)
	if err := store.UpsertTrackerIntakeQuotaDeferral(ctx, deferral); err != nil {
		t.Fatalf("update deferral: %v", err)
	}
	got, err = store.ListTrackerIntakeQuotaDeferrals(ctx, "demo")
	if err != nil || len(got) != 1 || got[0].Reason != deferral.Reason {
		t.Fatalf("updated deferrals = %#v, err=%v; want one updated issue row", got, err)
	}

	if err := store.DeleteTrackerIntakeQuotaDeferral(ctx, "demo", deferral.IssueID); err != nil {
		t.Fatalf("delete one deferral: %v", err)
	}
	got, err = store.ListTrackerIntakeQuotaDeferrals(ctx, "demo")
	if err != nil || len(got) != 0 {
		t.Fatalf("deferrals after delete = %#v, err=%v; want none", got, err)
	}

	if err := store.UpsertTrackerIntakeQuotaDeferral(ctx, deferral); err != nil {
		t.Fatalf("recreate deferral: %v", err)
	}
	if err := store.DeleteTrackerIntakeQuotaDeferralsForProject(ctx, "demo"); err != nil {
		t.Fatalf("delete project deferrals: %v", err)
	}
	got, err = store.ListTrackerIntakeQuotaDeferrals(ctx, "demo")
	if err != nil || len(got) != 0 {
		t.Fatalf("deferrals after project delete = %#v, err=%v; want none", got, err)
	}
}

func TestTrackerIntakeQuotaDeferralReadsLegacyRouteArray(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store := sqlitetest.MustOpenAt(t, dataDir)
	seedProject(t, store, "demo")
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	route := domain.WorkerQuotaTarget{Harness: domain.HarnessCodex, Model: "model"}
	deferral := domain.TrackerIntakeQuotaDeferral{
		ProjectID: "demo", IssueID: "github:acme/demo#legacy",
		RouteConstraints: []domain.WorkerQuotaTarget{route}, Reason: "legacy quota deferral",
		NextCheckAt: now.Add(time.Minute), UpdatedAt: now,
	}
	if err := store.UpsertTrackerIntakeQuotaDeferral(ctx, deferral); err != nil {
		t.Fatalf("seed deferral: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(ctx, `UPDATE tracker_intake_quota_deferrals
		SET route_constraints_json = ? WHERE project_id = ? AND issue_id = ?`,
		`[{"harness":"codex","model":"model"}]`, "demo", string(deferral.IssueID)); err != nil {
		t.Fatalf("write legacy route array: %v", err)
	}

	got, err := store.ListTrackerIntakeQuotaDeferrals(ctx, "demo")
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].RouteConstraints, deferral.RouteConstraints) || got[0].Decision != "" {
		t.Fatalf("legacy deferrals = %+v, err=%v; want original routes with no decision", got, err)
	}
}
