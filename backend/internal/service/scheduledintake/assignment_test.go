package scheduledintake_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type scheduleAssigner struct {
	issue ports.GitHubDependencyIssue
	add   func() (ports.GitHubDependencyIssue, error)
	calls int
	write bool
}

func (*scheduleAssigner) AuthenticatedLogin(context.Context) (string, error) {
	return "operator", nil
}

func (a *scheduleAssigner) HasRepositoryWriteAccess(_ context.Context, repo domain.TrackerRepo, login string) (bool, error) {
	return a.write && repo.Native == "acme/demo" && login == "operator", nil
}

func (a *scheduleAssigner) GetDependencyIssue(context.Context, domain.TrackerRepo, int) (ports.GitHubDependencyIssue, error) {
	return a.issue, nil
}

func (a *scheduleAssigner) AddAssignee(_ context.Context, _ domain.TrackerRepo, _ int, _ string) (ports.GitHubDependencyIssue, error) {
	a.calls++
	return a.add()
}

type failingIntakeStore struct {
	scheduledintake.Store
}

func (failingIntakeStore) CreateTrackerScheduledIntake(context.Context, domain.TrackerScheduledIntake) error {
	return errors.New("insert failed")
}

func TestScheduleAndAssignDurableHoldAndRetries(t *testing.T) {
	ctx := context.Background()
	st := sqlitetest.MustOpen(t)
	project := domain.ProjectRecord{
		ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git",
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "owner"}},
	}
	if err := st.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	project.ID = "other"
	if err := st.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	req := scheduledintake.CreateRequest{
		Issue: "115", NotBefore: "2026-12-02T07:00", TimeZone: "Australia/Sydney", Assign: true,
	}
	assigner := &scheduleAssigner{issue: ports.GitHubDependencyIssue{Number: 115, State: "open", Assignees: []string{"existing"}}, write: true}
	assigner.add = func() (ports.GitHubDependencyIssue, error) {
		rows, err := st.ListTrackerScheduledIntakes(ctx, "")
		if err != nil || len(rows) != 1 || rows[0].AssignmentAssignee != "owner" || rows[0].AssignmentConfirmed {
			t.Fatalf("GitHub called without a persisted pending hold: rows=%+v, err=%v", rows, err)
		}
		return ports.GitHubDependencyIssue{}, errors.New("private provider diagnostic")
	}
	svc := scheduledintake.New(failingIntakeStore{st}, domain.ProjectDefaults{}, nil)
	svc.SetIssueAssigner(assigner, "")
	if _, err := svc.Create(ctx, "demo", req); err == nil || assigner.calls != 0 {
		t.Fatalf("failed create: calls=%d err=%v", assigner.calls, err)
	}

	svc = scheduledintake.New(st, domain.ProjectDefaults{}, nil)
	svc.SetIssueAssigner(assigner, "")
	assigner.write = false
	blocked, err := svc.Create(ctx, "demo", req)
	if err != nil || blocked.AssignmentConfirmed || assigner.calls != 0 || !strings.Contains(blocked.StatusReason, "write access") {
		t.Fatalf("unauthorized operator: entry=%+v calls=%d err=%v", blocked, assigner.calls, err)
	}

	assigner.write = true
	first, err := svc.Create(ctx, "demo", req)
	if err != nil || first.ID != blocked.ID || first.AssignmentConfirmed || assigner.calls != 1 ||
		first.Harness != domain.HarnessCodex || first.AllowFallback ||
		first.NotBefore.Format(time.RFC3339) != "2026-12-01T20:00:00Z" ||
		!strings.Contains(first.StatusReason, "repeat the same request") || strings.Contains(first.StatusReason, "private provider diagnostic") {
		t.Fatalf("assignment failure: entry=%+v calls=%d err=%v", first, assigner.calls, err)
	}
	if _, err := svc.Create(ctx, "other", req); err == nil || assigner.calls != 1 {
		t.Fatalf("second project raced the assignment hold: calls=%d err=%v", assigner.calls, err)
	}

	// The provider makes the change but loses the response. A fresh service
	// verifies the existing assignment and clears the hold without a third POST.
	assigner.add = func() (ports.GitHubDependencyIssue, error) {
		assigner.issue.Assignees = append(assigner.issue.Assignees, "owner")
		return ports.GitHubDependencyIssue{}, errors.New("response lost")
	}
	retry, err := svc.Create(ctx, "demo", req)
	if err != nil || retry.ID != first.ID || retry.AssignmentConfirmed || assigner.calls != 2 {
		t.Fatalf("uncertain assignment: entry=%+v calls=%d err=%v", retry, assigner.calls, err)
	}
	svc = scheduledintake.New(st, domain.ProjectDefaults{}, nil)
	svc.SetIssueAssigner(assigner, "")
	req.NotBefore, req.TimeZone = "2026-12-01T20:00:00Z", ""
	for range 2 {
		entry, err := svc.Create(ctx, "demo", req)
		if err != nil || entry.ID != first.ID || !entry.AssignmentConfirmed || assigner.calls != 2 {
			t.Fatalf("reconciled retry: entry=%+v calls=%d err=%v", entry, assigner.calls, err)
		}
	}
	if _, err := svc.Cancel(ctx, "demo", first.ID, ""); err != nil {
		t.Fatal(err)
	}
	entry, err := svc.Create(ctx, "demo", req)
	if err != nil || entry.ID != first.ID || entry.Status != domain.TrackerScheduledIntakeCancelled || assigner.calls != 2 {
		t.Fatalf("retry reactivated a cancelled hold: entry=%+v calls=%d err=%v", entry, assigner.calls, err)
	}
	rows, err := st.ListTrackerScheduledIntakes(ctx, "")
	if err != nil || len(rows) != 1 || !rows[0].AssignmentConfirmed {
		t.Fatalf("durable result: %+v, %v", rows, err)
	}
}

func TestScheduledIntakeLocalTimeClockChanges(t *testing.T) {
	for _, tc := range []struct{ value, zone, want string }{
		{"2026-12-02T07:00", "Australia/Sydney", "2026-12-01T20:00:00Z"},
		{"2026-06-02T07:00", "Australia/Sydney", "2026-06-01T21:00:00Z"},
		{"2026-10-04T02:30", "Australia/Sydney", "does not exist"},
		{"2026-04-05T02:30", "Australia/Sydney", "ambiguous"},
		{"2026-12-02T07:00:00+11:00", "Australia/Sydney", "without an offset"},
		{"2026-12-02T07:00", "Local", "invalid IANA"},
		{"2026-12-02T07:00:00.0001", "Australia/Sydney", "2026-12-01T20:00:00.001Z"},
	} {
		t.Run(tc.value+"/"+tc.zone, func(t *testing.T) {
			got, err := domain.ParseScheduledIntakeNotBefore(tc.value, tc.zone)
			if strings.HasSuffix(tc.want, "Z") {
				if err != nil || got.Format(time.RFC3339Nano) != tc.want {
					t.Fatalf("got %v, %v; want %s", got, err, tc.want)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v, %v", tc.want, got, err)
			}
		})
	}
}

func TestScheduleReauthorizesIssueAcrossProjectsAfterTerminalHold(t *testing.T) {
	ctx := context.Background()
	st := sqlitetest.MustOpen(t)
	project := domain.ProjectRecord{
		RepoOriginURL: "https://github.com/acme/demo.git",
		Config:        domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Assignee: "owner"}},
	}
	for _, id := range []string{"original", "replacement", "competing"} {
		project.ID = id
		if err := st.UpsertProject(ctx, project); err != nil {
			t.Fatal(err)
		}
	}
	svc := scheduledintake.New(st, domain.ProjectDefaults{}, nil)
	svc.SetIssueAssigner(&scheduleAssigner{
		issue: ports.GitHubDependencyIssue{Number: 2, State: "open", Assignees: []string{"owner"}},
		write: true,
	}, "")

	for _, tc := range []struct {
		name        string
		issue       string
		status      domain.TrackerScheduledIntakeStatus
		oldAssignee string
		assign      bool
	}{
		{"cancelled with assignment", "1", domain.TrackerScheduledIntakeCancelled, "owner", false},
		{"dispatched with assignment", "2", domain.TrackerScheduledIntakeDispatched, "owner", true},
		{"cancelled without assignment", "3", domain.TrackerScheduledIntakeCancelled, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := domain.TrackerScheduledIntake{
				ID: "old_" + tc.issue, ProjectID: "original", IssueID: domain.IssueID("github:acme/demo#" + tc.issue),
				NotBefore: time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC),
				Harness:   domain.HarnessCodex,
				Status:    tc.status, AssignmentAssignee: tc.oldAssignee, AssignmentConfirmed: tc.oldAssignee != "",
				CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			}
			if err := st.CreateTrackerScheduledIntake(ctx, old); err != nil {
				t.Fatal(err)
			}
			// An offset timestamp normalizes to the same instant as the stored UTC deadline.
			replay := scheduledintake.CreateRequest{
				Issue: tc.issue, NotBefore: "2026-12-02T18:00:00+11:00",
				Harness: domain.HarnessCodex, Assign: tc.oldAssignee != "",
			}
			if entry, err := svc.Create(ctx, "original", replay); err != nil || entry.ID != old.ID || entry.Status != old.Status {
				t.Fatalf("terminal replay = %+v, err = %v", entry, err)
			}
			changedRoute, changedAssignment := replay, replay
			changedRoute.Model = "different-model"
			changedAssignment.Assign = !replay.Assign
			for _, attempt := range []struct {
				project string
				request scheduledintake.CreateRequest
			}{
				{"original", changedRoute},
				{"original", changedAssignment},
				{"replacement", replay},
			} {
				_, err := svc.Create(ctx, domain.ProjectID(attempt.project), attempt.request)
				var apiErr *apierr.Error
				if !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_CONFLICT" ||
					!strings.Contains(apiErr.Message, old.ID) || !strings.Contains(apiErr.Message, "Choose a new not-before time") {
					t.Fatalf("reused terminal deadline in %s: got %v", attempt.project, err)
				}
			}
			rows, err := st.ListTrackerScheduledIntakes(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.IssueID == old.IssueID && (row.ID != old.ID || row.Status != old.Status) {
					t.Fatalf("reuse changed terminal schedule history: %+v", row)
				}
			}

			req := scheduledintake.CreateRequest{Issue: tc.issue, NotBefore: "2026-12-02T06:00:00Z", Assign: tc.assign}
			entry, err := svc.Create(ctx, "replacement", req)
			if err != nil || entry.ID == old.ID || entry.ProjectID != "replacement" || !entry.Status.IsActive() ||
				entry.AssignmentConfirmed != tc.assign {
				t.Fatalf("replacement = %+v, err = %v", entry, err)
			}
			req.Assign = false
			_, err = svc.Create(ctx, "competing", req)
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Code != "SCHEDULED_INTAKE_CONFLICT" || !strings.Contains(apiErr.Message, entry.ID) {
				t.Fatalf("competing schedule error = %v, want conflict with %s", err, entry.ID)
			}
		})
	}
}
