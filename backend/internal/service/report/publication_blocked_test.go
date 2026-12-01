package report_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/report"
)

type fakePublicationReportStore struct {
	session domain.SessionRecord
	reports []domain.ReportRecord
}

func (f *fakePublicationReportStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if id != f.session.ID {
		return domain.SessionRecord{}, false, nil
	}
	return f.session, true, nil
}

func (f *fakePublicationReportStore) CreateReport(_ context.Context, rec domain.ReportRecord) (domain.ReportRecord, error) {
	f.reports = append(f.reports, rec)
	return rec, nil
}

func TestReportService_PreventsFalseCompletionWhilePublicationBlocked(t *testing.T) {
	store := &fakePublicationReportStore{
		session: domain.SessionRecord{
			ID:        "worker-1",
			ProjectID: "proj-1",
			Kind:      domain.KindWorker,
			PublicationBlocked: &domain.SessionPublicationBlocked{
				Stage:      "github_api",
				Code:       "GITHUB_BROKER_GITHUB_API_FAILED",
				Reason:     "HTTP 502",
				NextAction: "Retry PR creation or claim existing PR",
				BlockedAt:  time.Now().UTC(),
			},
		},
	}
	svc := report.New(report.Deps{Store: store})

	// --done must be rejected while publication is blocked.
	_, err := svc.Create(context.Background(), report.CreateInput{
		SessionID: "worker-1",
		State:     domain.ReportDone,
		Note:      "Done",
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "PUBLICATION_BLOCKED" {
		t.Fatalf("expected PUBLICATION_BLOCKED conflict error, got %v", err)
	}

	// --stuck is still allowed while publication is blocked.
	if _, err := svc.Create(context.Background(), report.CreateInput{
		SessionID: "worker-1",
		State:     domain.ReportStuck,
		Note:      "PR publication blocked",
	}); err != nil {
		t.Fatalf("expected ReportStuck to succeed while blocked, got %v", err)
	}

	// Once publication-blocked state is cleared, --done succeeds.
	store.session.PublicationBlocked = nil
	if _, err := svc.Create(context.Background(), report.CreateInput{
		SessionID: "worker-1",
		State:     domain.ReportDone,
		Note:      "Recovered and done",
	}); err != nil {
		t.Fatalf("expected ReportDone to succeed after clearing blocked state, got %v", err)
	}
}
