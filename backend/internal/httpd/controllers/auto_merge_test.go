package controllers_test

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/automerge"
)

type autoMergeFake struct {
	writes int
	actor  string
}

func (f *autoMergeFake) Status(context.Context, domain.ProjectID) (automerge.Status, error) {
	return automerge.Status{}, nil
}

func (f *autoMergeFake) SetSwitch(_ context.Context, _ domain.ProjectID, actor string, _ automerge.SwitchUpdate) (domain.AutoMergeState, error) {
	f.writes++
	f.actor = actor
	return domain.AutoMergeState{}, nil
}

func (f *autoMergeFake) SetConfig(context.Context, domain.ProjectID, string, automerge.ConfigUpdate) (domain.AutoMergeState, error) {
	f.writes++
	return domain.AutoMergeState{}, nil
}

func TestAutoMergePolicyWriteIsOwnerOnly(t *testing.T) {
	svc := &autoMergeFake{}
	router := chi.NewRouter()
	(&controllers.AutoMergeController{Svc: svc, Entry: controllers.OwnerEntry{
		Credential: func() ([32]byte, error) { return sha256.Sum256([]byte("owner-token")), nil },
	}}).Register(router)

	for _, tc := range []struct {
		path, token, body string
		want              int
	}{
		{"/owner/projects/demo/auto-merge", "", `{"enabled":true}`, http.StatusForbidden},
		{"/owner/projects/demo/auto-merge", "wrong", `{"enabled":true}`, http.StatusForbidden},
		{"/projects/demo/auto-merge", "owner-token", `{"enabled":true}`, http.StatusMethodNotAllowed},
		{"/owner/projects/demo/auto-merge/config", "wrong", `{"requiredChecks":["a"]}`, http.StatusForbidden},
		{"/owner/projects/demo/auto-merge", "owner-token", `{"unknown":true}`, http.StatusBadRequest},
		// The switch writes no other policy field.
		{"/owner/projects/demo/auto-merge", "owner-token", `{"requiredChecks":["a"]}`, http.StatusBadRequest},
		{"/owner/projects/demo/auto-merge", "owner-token", `{"paused":true}`, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s token=%q: status %d, want %d", tc.path, tc.token, rec.Code, tc.want)
		}
	}
	if svc.writes != 1 || !strings.HasPrefix(svc.actor, "operator:") || strings.Contains(svc.actor, "owner-token") {
		t.Fatalf("writes = %d actor = %q, want one write by a fingerprint", svc.writes, svc.actor)
	}
}
