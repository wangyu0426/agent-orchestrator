package controllers

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	scheduledintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
)

type fakeScheduledIntakeService struct{}

func (*fakeScheduledIntakeService) Create(context.Context, domain.ProjectID, scheduledintakesvc.CreateRequest) (domain.TrackerScheduledIntake, error) {
	return domain.TrackerScheduledIntake{ID: "sched_1", Status: domain.TrackerScheduledIntakeScheduled}, nil
}

func (*fakeScheduledIntakeService) List(context.Context, domain.ProjectID, bool) ([]domain.TrackerScheduledIntake, error) {
	return nil, nil
}

func (*fakeScheduledIntakeService) Cancel(context.Context, domain.ProjectID, string, string) (domain.TrackerScheduledIntake, error) {
	return domain.TrackerScheduledIntake{ID: "sched_1", Status: domain.TrackerScheduledIntakeCancelled}, nil
}

func TestScheduledIntakeMutationsRejectLANScopeEvenWithOperatorToken(t *testing.T) {
	const token = "operator-secret-token"
	ctrl := &ProjectsController{
		ScheduledIntakes:  &fakeScheduledIntakeService{},
		IntakeOwnerDigest: sha256.Sum256([]byte(token)),
	}
	router := chi.NewRouter()
	ctrl.Register(router)

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{name: "create", path: "/projects/demo/scheduled-intakes", body: `{"issue":"115","notBefore":"2026-12-02T07:00:00+11:00"}`},
		{name: "cancel", path: "/projects/demo/scheduled-intakes/sched_1/cancel", body: `{"reason":"abort"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req = req.WithContext(requestscope.WithLAN(req.Context()))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("LAN %s status = %d, want 403 (body=%s)", tc.name, w.Code, w.Body.String())
			}
		})
	}
}
