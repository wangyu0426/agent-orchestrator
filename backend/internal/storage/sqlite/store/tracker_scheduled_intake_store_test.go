package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func TestTrackerScheduledIntakeRoundTripAndConflict(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	seedProject(t, st, "demo")

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	notBefore := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	entry := domain.TrackerScheduledIntake{
		ID:            "sched_1",
		ProjectID:     "demo",
		IssueID:       "github:acme/demo#115",
		NotBefore:     notBefore,
		Harness:       domain.HarnessCodex,
		Model:         "gpt-5.4",
		Effort:        "high",
		AllowFallback: false,
		Status:        domain.TrackerScheduledIntakeScheduled,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := st.CreateTrackerScheduledIntake(ctx, entry); err != nil {
		t.Fatalf("CreateTrackerScheduledIntake: %v", err)
	}

	// Duplicate active schedule for the same (project, issue) must conflict.
	dup := entry
	dup.ID = "sched_2"
	if err := st.CreateTrackerScheduledIntake(ctx, dup); !errors.Is(err, store.ErrScheduledIntakeConflict) {
		t.Fatalf("duplicate CreateTrackerScheduledIntake err = %v, want ErrScheduledIntakeConflict", err)
	}

	got, ok, err := st.GetTrackerScheduledIntake(ctx, "sched_1")
	if err != nil || !ok {
		t.Fatalf("GetTrackerScheduledIntake = (%+v, %v, %v)", got, ok, err)
	}
	if got.ID != entry.ID || got.IssueID != entry.IssueID || !got.NotBefore.Equal(notBefore) ||
		got.Harness != domain.HarnessCodex || got.Model != "gpt-5.4" || got.Effort != "high" || got.AllowFallback {
		t.Fatalf("got = %+v, want %+v", got, entry)
	}

	active, err := st.ListActiveTrackerScheduledIntakesByProject(ctx, "demo")
	if err != nil {
		t.Fatalf("ListActiveTrackerScheduledIntakesByProject: %v", err)
	}
	if len(active) != 1 || active[0].ID != "sched_1" {
		t.Fatalf("active = %+v, want 1 entry", active)
	}

	// Transition to cancelled; then a new schedule for the same issue is allowed.
	entry.Status = domain.TrackerScheduledIntakeCancelled
	entry.StatusReason = "cancelled by owner"
	entry.CancelledAt = now.Add(time.Minute)
	entry.UpdatedAt = now.Add(time.Minute)
	if err := st.UpdateTrackerScheduledIntakeState(ctx, entry); err != nil {
		t.Fatalf("UpdateTrackerScheduledIntakeState: %v", err)
	}
	active, err = st.ListActiveTrackerScheduledIntakesByProject(ctx, "demo")
	if err != nil {
		t.Fatalf("ListActiveTrackerScheduledIntakesByProject after cancel: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("active after cancel = %+v, want empty", active)
	}
	if err := st.CreateTrackerScheduledIntake(ctx, dup); err != nil {
		t.Fatalf("CreateTrackerScheduledIntake after cancel: %v", err)
	}

	// Sub-millisecond NotBefore must round UP so admission never happens before the requested instant.
	subMs := time.Date(2026, 12, 1, 20, 0, 0, 999999, time.UTC)
	subEntry := entry
	subEntry.ID = "sched_subms"
	subEntry.IssueID = "github:acme/demo#116"
	subEntry.NotBefore = subMs
	if err := st.CreateTrackerScheduledIntake(ctx, subEntry); err != nil {
		t.Fatalf("CreateTrackerScheduledIntake sub-ms: %v", err)
	}
	gotSub, ok, err := st.GetTrackerScheduledIntake(ctx, "sched_subms")
	if err != nil || !ok {
		t.Fatalf("GetTrackerScheduledIntake sub-ms = (%+v, %v, %v)", gotSub, ok, err)
	}
	if gotSub.NotBefore.Before(subMs) {
		t.Fatalf("stored NotBefore %s is earlier than requested %s", gotSub.NotBefore, subMs)
	}
}
