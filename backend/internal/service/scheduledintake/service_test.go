package scheduledintake_test

import (
	"context"
	"errors"
	"strings"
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
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "disabled",
		DisplayName:   "Disabled",
		RepoOriginURL: "https://github.com/acme/disabled.git",
	}); err != nil {
		t.Fatalf("UpsertProject disabled: %v", err)
	}

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	svc := scheduledintake.New(st, domain.ProjectDefaults{}, func() time.Time { return now })

	// Rejects project with tracker intake disabled.
	if _, err := svc.Create(ctx, "disabled", scheduledintake.CreateRequest{
		Issue:     "115",
		NotBefore: "2026-12-02T07:00:00+11:00",
	}); err == nil {
		t.Fatal("expected error for project with tracker intake disabled")
	} else {
		var disabledErr *apierr.Error
		if !errors.As(err, &disabledErr) || disabledErr.Code != "TRACKER_INTAKE_DISABLED" {
			t.Fatalf("disabled err = %v, want TRACKER_INTAKE_DISABLED", err)
		}
	}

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
	project := domain.ProjectRecord{
		ID: "demo", DisplayName: "Demo", RepoOriginURL: "https://github.com/Acme/Demo.git",
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}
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

func TestScheduledIntakeCancelReconciliationLaunchEvidenceAndStaleDeferral(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "demo",
		DisplayName:   "Demo",
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{
			TrackerIntake: domain.TrackerIntakeConfig{
				Enabled:  true,
				Provider: domain.TrackerProviderGitHub,
				Assignee: "owner",
			},
		},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	svc := scheduledintake.New(st, domain.ProjectDefaults{}, func() time.Time { return now })

	// [P2] Seed an unrelated AGY quota deferral with mixed-case issue ID and far-future NextCheckAt.
	if err := st.UpsertTrackerIntakeQuotaDeferral(ctx, domain.TrackerIntakeQuotaDeferral{
		ProjectID:   "demo",
		IssueID:     "github:Acme/Demo#201",
		Reason:      "agy exhausted",
		NextCheckAt: now.Add(4 * time.Hour),
		UpdatedAt:   now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("UpsertTrackerIntakeQuotaDeferral: %v", err)
	}
	entry, err := svc.Create(ctx, "demo", scheduledintake.CreateRequest{
		Issue:     "201",
		NotBefore: now.Format(time.RFC3339),
		Harness:   domain.HarnessCodex,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	deferrals, err := st.ListTrackerIntakeQuotaDeferrals(ctx, "demo")
	if err != nil {
		t.Fatalf("ListTrackerIntakeQuotaDeferrals: %v", err)
	}
	if len(deferrals) != 0 {
		t.Fatalf("expected stale deferral cleared on schedule create, got %+v", deferrals)
	}

	// [P1] Terminated uncommitted scheduled attempt (ClientRequestCommitted=false)
	// MUST remain ambiguous and return an explicit conflict on Cancel.
	ambiguous, err := st.CreateSession(ctx, domain.SessionRecord{
		ProjectID:              "demo",
		IssueID:                "github:acme/demo#201",
		Kind:                   domain.KindWorker,
		Harness:                domain.HarnessCodex,
		IsTerminated:           true,
		ClientRequestID:        "scheduled-intake:" + entry.ID + ":1",
		ClientRequestHash:      "scheduled-intake:" + entry.ID + ":1",
		ClientRequestCommitted: false,
		CreatedAt:              now.Add(time.Second),
		UpdatedAt:              now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CreateSession terminated uncommitted: %v", err)
	}
	var apiErr *apierr.Error
	_, err = svc.Cancel(ctx, "demo", entry.ID, "abort after terminated uncommitted attempt")
	if !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH" {
		t.Fatalf("Cancel with terminated uncommitted session err = %v, want SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH", err)
	}

	if !strings.Contains(apiErr.Message, "--reconcile-session "+string(ambiguous.ID)) {
		t.Fatalf("conflict lacks reconciliation guidance: %q", apiErr.Message)
	}
	if _, err := svc.Reconcile(ctx, "demo", entry.ID, "", "other-session"); !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH" {
		t.Fatalf("Reconcile with mismatched session err = %v", err)
	}
	svc = scheduledintake.New(st, domain.ProjectDefaults{}, func() time.Time { return now })
	held, ok, err := st.GetTrackerScheduledIntake(ctx, entry.ID)
	if err != nil || !ok || !held.Status.IsActive() || held.SessionID != ambiguous.ID {
		t.Fatalf("persisted hold = %+v, found=%v err=%v", held, ok, err)
	}
	for range 2 {
		reconciled, err := svc.Reconcile(ctx, "demo", entry.ID, "session inspected", ambiguous.ID)
		if err != nil || reconciled.Status != domain.TrackerScheduledIntakeCancelled || reconciled.SessionID != ambiguous.ID ||
			!reconciled.DispatchedAt.IsZero() || !strings.Contains(reconciled.StatusReason, "without retry") {
			t.Fatalf("reconciled schedule = %+v, err=%v", reconciled, err)
		}
	}

	// [P1] Successful completed session (IsTerminated=true, ClientRequestCommitted=true) MUST block Cancel.
	entry2, err := svc.Create(ctx, "demo", scheduledintake.CreateRequest{
		Issue:     "202",
		NotBefore: now.Format(time.RFC3339),
		Harness:   domain.HarnessCodex,
	})
	if err != nil {
		t.Fatalf("Create 202: %v", err)
	}
	if _, err := svc.Reconcile(ctx, "demo", entry2.ID, "", ambiguous.ID); !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_NOT_AMBIGUOUS" {
		t.Fatalf("Reconcile without ambiguity err = %v", err)
	}

	completed, err := st.CreateSession(ctx, domain.SessionRecord{
		ProjectID:              "demo",
		IssueID:                "github:acme/demo#202",
		Kind:                   domain.KindWorker,
		Harness:                domain.HarnessCodex,
		IsTerminated:           true,
		ClientRequestID:        "scheduled-intake:" + entry2.ID + ":1",
		ClientRequestHash:      "scheduled-intake:" + entry2.ID + ":1",
		ClientRequestCommitted: false,
		CreatedAt:              now.Add(time.Second),
		UpdatedAt:              now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CreateSession completed: %v", err)
	}
	if err := st.CommitClientRequestSession(ctx, completed.ID); err != nil {
		t.Fatalf("CommitClientRequestSession completed: %v", err)
	}
	_, err = svc.Cancel(ctx, "demo", entry2.ID, "too late")
	if !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_ALREADY_DISPATCHED" {
		t.Fatalf("Cancel with completed session err = %v, want SCHEDULED_INTAKE_ALREADY_DISPATCHED", err)
	}

	// [P1] Live uncommitted session (IsTerminated=false, ClientRequestCommitted=false)
	// MUST also return an explicit SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH conflict on Cancel.
	entry3, err := svc.Create(ctx, "demo", scheduledintake.CreateRequest{
		Issue:     "203",
		NotBefore: now.Format(time.RFC3339),
		Harness:   domain.HarnessCodex,
	})
	if err != nil {
		t.Fatalf("Create 203: %v", err)
	}
	if _, err := st.CreateSession(ctx, domain.SessionRecord{
		ProjectID:              "demo",
		IssueID:                "github:acme/demo#203",
		Kind:                   domain.KindWorker,
		Harness:                domain.HarnessCodex,
		IsTerminated:           false,
		ClientRequestID:        "scheduled-intake:" + entry3.ID + ":1",
		ClientRequestHash:      "scheduled-intake:" + entry3.ID + ":1",
		ClientRequestCommitted: false,
		CreatedAt:              now.Add(time.Second),
		UpdatedAt:              now.Add(time.Second),
	}); err != nil {
		t.Fatalf("CreateSession live ambiguous: %v", err)
	}
	_, err = svc.Cancel(ctx, "demo", entry3.ID, "operator attempted cancel on ambiguous live session")
	if !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH" {
		t.Fatalf("Cancel ambiguous live session err = %v, want SCHEDULED_INTAKE_AMBIGUOUS_LAUNCH", err)
	}
}
