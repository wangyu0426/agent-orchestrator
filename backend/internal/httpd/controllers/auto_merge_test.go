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

type autoMergeFake struct{ writes int }

func (f *autoMergeFake) Status(context.Context, domain.ProjectID) (automerge.Status, error) {
	return automerge.Status{}, nil
}

func (f *autoMergeFake) SetPolicy(context.Context, domain.ProjectID, automerge.PolicyUpdate) (domain.AutoMergeConfig, error) {
	f.writes++
	return domain.AutoMergeConfig{}, nil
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
		{"/owner/projects/demo/auto-merge", "owner-token", `{"unknown":true}`, http.StatusBadRequest},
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
	if svc.writes != 1 {
		t.Fatalf("writes = %d, want 1", svc.writes)
	}
}
