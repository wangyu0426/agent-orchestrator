package scheduledintake_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestScheduledIntakeServiceLifecycleAndValidation(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "demo",
		DisplayName:   "Demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	svc := scheduledintake.New(st, domain.ProjectDefaults{}, func() time.Time { return now })

	// Rejects missing timezone offset.
	if _, err := svc.Create(ctx, "demo", scheduledintake.CreateRequest{
		Issue:     "115",
		NotBefore: "2026-12-02T07:00:00",
	}); err == nil {
		t.Fatal("expected error for notBefore without timezone offset")
	}

	// Creates entry with Australia/Sydney offset converted to UTC instant.
	entry, err := svc.Create(ctx, "demo", scheduledintake.CreateRequest{
		Issue:         "115",
		NotBefore:     "2026-12-02T07:00:00+11:00",
		Harness:       domain.HarnessCodex,
		Model:         "gpt-5.4",
		Effort:        "high",
		AllowFallback: false,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	wantUTC := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	if !entry.NotBefore.Equal(wantUTC) {
		t.Fatalf("NotBefore = %s, want %s", entry.NotBefore, wantUTC)
	}
	if entry.IssueID != "github:acme/demo#115" {
		t.Fatalf("IssueID = %s, want github:acme/demo#115", entry.IssueID)
	}

	// Duplicate active schedule is rejected with 409 Conflict.
	_, err = svc.Create(ctx, "demo", scheduledintake.CreateRequest{
		Issue:     "115",
		NotBefore: "2026-12-02T08:00:00+11:00",
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_CONFLICT" {
		t.Fatalf("duplicate err = %v, want SCHEDULED_INTAKE_CONFLICT", err)
	}

	// Cancel transitions to cancelled and removes from default active list.
	cancelled, err := svc.Cancel(ctx, "demo", entry.ID, "owner changed mind")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if cancelled.Status != domain.TrackerScheduledIntakeCancelled || cancelled.StatusReason != "owner changed mind" {
		t.Fatalf("cancelled = %+v", cancelled)
	}
	active, err := svc.List(ctx, "demo", false)
	if err != nil || len(active) != 0 {
		t.Fatalf("active list = (%+v, %v), want empty", active, err)
	}
	all, err := svc.List(ctx, "demo", true)
	if err != nil || len(all) != 1 {
		t.Fatalf("all list = (%+v, %v), want 1 entry", all, err)
	}
}

func TestScheduledIntakeGateAndIssueNormalization(t *testing.T) {
	ctx := context.Background()
	st := sqlitetest.MustOpen(t)
	project := domain.ProjectRecord{ID: "demo", DisplayName: "Demo", RepoOriginURL: "https://github.com/Acme/Demo.git"}
	if err := st.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	svc := scheduledintake.New(st, domain.ProjectDefaults{}, nil)
	req := scheduledintake.CreateRequest{Issue: "github:ACME/DEMO#115", NotBefore: "2026-12-02T07:00:00+11:00"}
	release, err := trackerintake.AcquireScheduledAdmissionGate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blocked, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	_, err = svc.Create(blocked, "demo", req)
	cancel()
	release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("create bypassed held admission gate: %v", err)
	}
	entry, err := svc.Create(ctx, "demo", req)
	if err != nil || entry.IssueID != "github:acme/demo#115" {
		t.Fatalf("normalized entry = %+v, err = %v", entry, err)
	}
	for _, issue := range []string{"github:foreign/demo#115", "gitlab:acme/demo#115", "acme/demo#oops", "github:acme/demo#115@foreign"} {
		req.Issue = issue
		if _, err := svc.Create(ctx, "demo", req); err == nil {
			t.Fatalf("accepted foreign or malformed issue %s", issue)
		}
	}
	release, err = trackerintake.AcquireScheduledAdmissionGate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blocked, cancel = context.WithTimeout(ctx, 25*time.Millisecond)
	_, err = svc.Cancel(blocked, "demo", entry.ID, "cancel")
	cancel()
	release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancel bypassed held admission gate: %v", err)
	}
	if _, err := svc.Cancel(ctx, "demo", entry.ID, "cancel"); err != nil {
		t.Fatal(err)
	}
	entry.Status = domain.TrackerScheduledIntakeDispatched
	if err := st.UpdateTrackerScheduledIntakeState(ctx, entry); err == nil {
		t.Fatal("stale observer overwrote terminal cancellation")
	}
}
