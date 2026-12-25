package controllers

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
)

func TestScheduledIntakeOwnerCapability(t *testing.T) {
	const token = "test-operator-capability-not-a-real-secret"
	digest := sha256.Sum256([]byte(token))
	for _, tc := range []struct {
		name     string
		digest   [32]byte
		header   string
		caller   string
		lan      bool
		allowed  bool
		wantCode string
	}{
		{name: "unset", header: "Bearer " + token, wantCode: "SCHEDULED_INTAKE_OWNER_REQUIRED"},
		{name: "missing", digest: digest, wantCode: "SCHEDULED_INTAKE_OWNER_REQUIRED"},
		{name: "wrong", digest: digest, header: "Bearer wrong", wantCode: "SCHEDULED_INTAKE_OWNER_REQUIRED"},
		{name: "agent session", digest: digest, header: "Bearer " + token, caller: "worker-1", wantCode: "SCHEDULED_INTAKE_OWNER_REQUIRED"},
		{name: "agent session without capability", digest: digest, caller: "worker-1", wantCode: "SCHEDULED_INTAKE_OWNER_REQUIRED"},
		{name: "paired phone", digest: digest, header: "Bearer " + token, lan: true, wantCode: "LOOPBACK_ONLY"},
		{name: "operator", digest: digest, header: "Bearer " + token, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ProjectsController{IntakeOwnerDigest: tc.digest}
			var got bool
			// The router installs caller.Middleware ahead of every controller.
			handler := caller.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = c.authorizeScheduledIntakeMutation(w, r)
			}))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/demo/scheduled-intakes", nil)
			req.Header.Set("Authorization", tc.header)
			if tc.caller != "" {
				req.Header.Set(caller.Header, tc.caller)
			}
			if tc.lan {
				req = req.WithContext(requestscope.WithLAN(req.Context()))
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if got != tc.allowed {
				t.Fatalf("authorized = %v, want %v", got, tc.allowed)
			}
			if tc.allowed {
				return
			}
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), tc.wantCode) {
				t.Fatalf("status = %d body = %s, want 403 %s", w.Code, w.Body, tc.wantCode)
			}
			if strings.Contains(w.Body.String(), token) {
				t.Fatal("refusal body contains the capability")
			}
		})
	}
}
