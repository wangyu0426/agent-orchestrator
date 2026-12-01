package controllers

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScheduledIntakeOwnerCapability(t *testing.T) {
	const token = "test-operator-capability-not-a-real-secret"
	for _, tc := range []struct {
		name string
		digest [32]byte
		header string
		allowed bool
	}{
		{name: "unset", header: "Bearer " + token},
		{name: "missing", digest: sha256.Sum256([]byte(token))},
		{name: "wrong", digest: sha256.Sum256([]byte(token)), header: "Bearer wrong"},
		{name: "operator", digest: sha256.Sum256([]byte(token)), header: "Bearer " + token, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ProjectsController{ScheduledIntakeOwnerDigest: tc.digest}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/demo/scheduled-intakes", nil)
			req.Header.Set("Authorization", tc.header)
			req.Header.Set("X-AO-Caller-Session", "worker-1")
			w := httptest.NewRecorder()
			if got := c.authorizeScheduledIntakeMutation(w, req); got != tc.allowed {
				t.Fatalf("authorized = %v, want %v", got, tc.allowed)
			}
			if !tc.allowed && w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", w.Code)
			}
		})
	}
}
