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

type fakeScheduledIntakeService struct {
	reconciled domain.SessionID
	created    scheduledintakesvc.CreateRequest
}

func (f *fakeScheduledIntakeService) Create(_ context.Context, _ domain.ProjectID, req scheduledintakesvc.CreateRequest) (domain.TrackerScheduledIntake, error) {
	f.created = req
	return domain.TrackerScheduledIntake{ID: "sched_1", Status: domain.TrackerScheduledIntakeScheduled}, nil
}

func (*fakeScheduledIntakeService) List(context.Context, domain.ProjectID, bool) ([]domain.TrackerScheduledIntake, error) {
	return nil, nil
}

func (*fakeScheduledIntakeService) Cancel(context.Context, domain.ProjectID, string, string) (domain.TrackerScheduledIntake, error) {
	return domain.TrackerScheduledIntake{ID: "sched_1", Status: domain.TrackerScheduledIntakeCancelled}, nil
}

func (f *fakeScheduledIntakeService) Reconcile(_ context.Context, _ domain.ProjectID, _, _ string, sessionID domain.SessionID) (domain.TrackerScheduledIntake, error) {
	f.reconciled = sessionID
	return domain.TrackerScheduledIntake{ID: "sched_1", Status: domain.TrackerScheduledIntakeCancelled}, nil
}

func TestScheduledIntakeReconciliationRequiresOperatorCapability(t *testing.T) {
	const token = "operator-secret-token"
	svc := &fakeScheduledIntakeService{}
	ctrl := &ProjectsController{ScheduledIntakes: svc, IntakeOwnerDigest: sha256.Sum256([]byte(token))}
	router := chi.NewRouter()
	ctrl.Register(router)

	for _, tc := range []struct {
		token      string
		status     int
		reconciled domain.SessionID
	}{
		{"wrong", http.StatusForbidden, ""},
		{token, http.StatusOK, "demo-1"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/projects/demo/scheduled-intakes/sched_1/cancel", strings.NewReader(`{"reconcileSessionId":"demo-1"}`))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != tc.status || svc.reconciled != tc.reconciled {
			t.Fatalf("status=%d reconciled=%q, want %d/%q", w.Code, svc.reconciled, tc.status, tc.reconciled)
		}
	}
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
		{name: "reconcile", path: "/projects/demo/scheduled-intakes/sched_1/cancel", body: `{"reconcileSessionId":"demo-1"}`},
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

func TestScheduledIntakeAssignmentRequiresOwnerCapability(t *testing.T) {
	const token = "operator-secret-token"
	svc := &fakeScheduledIntakeService{}
	ctrl := &ProjectsController{ScheduledIntakes: svc, IntakeOwnerDigest: sha256.Sum256([]byte(token))}
	router := chi.NewRouter()
	ctrl.Register(router)
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"", http.StatusForbidden}, {"invalid", http.StatusForbidden}, {token, http.StatusCreated},
	} {
		req := httptest.NewRequest(http.MethodPost, "/projects/demo/scheduled-intakes",
			strings.NewReader(`{"issue":"115","notBefore":"2026-12-02T07:00","timeZone":"Australia/Sydney","assign":true}`))
		req.Header.Set("X-AO-Caller-Session", "demo-1")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != tc.want || svc.created.Assign != (tc.want == http.StatusCreated) || strings.Contains(res.Body.String(), token) {
			t.Fatalf("status=%d, assigned request=%+v", res.Code, svc.created)
		}
	}
	if svc.created.TimeZone != "Australia/Sydney" {
		t.Fatalf("time zone not forwarded to service: %+v", svc.created)
	}
}
