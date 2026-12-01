package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIntakeCLIValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing issue",
			args: []string{"intake", "schedule", "--project", "demo", "--not-before", "2026-12-02T07:00:00+11:00"},
			want: "--issue is required",
		},
		{
			name: "missing not-before",
			args: []string{"intake", "schedule", "--project", "demo", "--issue", "115"},
			want: "--not-before is required",
		},
		{
			name: "not-before missing timezone offset",
			args: []string{"intake", "schedule", "--project", "demo", "--issue", "115", "--not-before", "2026-12-02T07:00:00"},
			want: "must be RFC3339 with timezone offset",
		},
		{
			name: "cancel missing schedule id",
			args: []string{"intake", "cancel", "--project", "demo"},
			want: "accepts 1 arg",
		},
		{
			name: "reconciliation missing session id",
			args: []string{"intake", "cancel", "sched_abc", "--reconcile-session", ""},
			want: "--reconcile-session requires a session id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := executeCLI(t, Deps{}, tc.args...)
			if err == nil {
				t.Fatalf("expected usage error containing %q", tc.want)
			}
			var ue usageError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %T (%v), want usageError", err, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestIntakeCLIScheduleListCancel(t *testing.T) {
	cfg := setConfigEnv(t)
	t.Setenv("AO_PROJECT_ID", "demo")
	t.Setenv("AO_SCHEDULED_INTAKE_OWNER_TOKEN", "test-operator-capability-not-a-real-secret")
	t.Setenv("AO_SESSION_ID", "")

	var gotCreate createScheduledIntakeDTO
	var gotCancel cancelScheduledIntakeDTO
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/internal/telemetry/cli-invoked":
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/demo":
			_, _ = io.WriteString(w, `{"project":{"id":"demo","kind":"single_repo"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/demo/scheduled-intakes":
			if r.Header.Get("Authorization") != "Bearer test-operator-capability-not-a-real-secret" {
				t.Error("missing operator capability")
			}
			if err := json.NewDecoder(r.Body).Decode(&gotCreate); err != nil {
				t.Errorf("decode create: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(scheduledIntakeDTO{
				ID:            "sched_abc",
				ProjectID:     "demo",
				IssueID:       "github:acme/demo#115",
				NotBefore:     "2026-12-01T20:00:00Z",
				Harness:       gotCreate.Harness,
				Model:         gotCreate.Model,
				Effort:        gotCreate.Effort,
				AllowFallback: gotCreate.AllowFallback,
				Status:        "scheduled",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/demo/scheduled-intakes":
			_ = json.NewEncoder(w).Encode(scheduledIntakeListDTO{
				Items: []scheduledIntakeDTO{{
					ID:            "sched_abc",
					ProjectID:     "demo",
					IssueID:       "github:acme/demo#115",
					NotBefore:     "2026-12-01T20:00:00Z",
					Harness:       "codex",
					AllowFallback: false,
					SessionID:     "demo-1",
					StatusReason:  "ambiguous launch: inspect session demo-1",
					Status:        "scheduled",
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/demo/scheduled-intakes/sched_abc/cancel":
			if r.Header.Get("Authorization") != "Bearer test-operator-capability-not-a-real-secret" {
				t.Error("missing operator capability")
			}
			if err := json.NewDecoder(r.Body).Decode(&gotCancel); err != nil {
				t.Errorf("decode cancel: %v", err)
			}
			_ = json.NewEncoder(w).Encode(scheduledIntakeDTO{
				ID:           "sched_abc",
				ProjectID:    "demo",
				IssueID:      "github:acme/demo#115",
				Status:       "cancelled",
				StatusReason: gotCancel.Reason,
			})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)
	deps := Deps{ProcessAlive: func(int) bool { return true }}

	out, stderr, err := executeCLI(t, deps, "intake", "schedule",
		"--project", "demo", "--issue", "115",
		"--not-before", "2026-12-02T07:00:00+11:00",
		"--harness", "codex", "--model", "gpt-5.4", "--effort", "high")
	if err != nil {
		t.Fatalf("schedule err = %v, stderr = %s", err, stderr)
	}
	if gotCreate.Harness != "codex" || gotCreate.Model != "gpt-5.4" || gotCreate.Effort != "high" || gotCreate.AllowFallback {
		t.Fatalf("gotCreate = %+v", gotCreate)
	}
	if !strings.Contains(out, "scheduled sched_abc for github:acme/demo#115") {
		t.Fatalf("stdout = %q", out)
	}

	out, stderr, err = executeCLI(t, deps, "intake", "list", "--project", "demo")
	if err != nil {
		t.Fatalf("list err = %v, stderr = %s", err, stderr)
	}
	if !strings.Contains(out, "sched_abc") || !strings.Contains(out, "codex (no-fallback)") || !strings.Contains(out, "ambiguous launch: inspect session demo-1") {
		t.Fatalf("list stdout = %q", out)
	}

	out, stderr, err = executeCLI(t, deps, "intake", "cancel", "sched_abc", "--project", "demo", "--reason", "not needed")
	if err != nil {
		t.Fatalf("cancel err = %v, stderr = %s", err, stderr)
	}
	if gotCancel.Reason != "not needed" || !strings.Contains(out, "cancelled sched_abc") {
		t.Fatalf("cancel got=%+v stdout=%q", gotCancel, out)
	}

	out, stderr, err = executeCLI(t, deps, "intake", "cancel", "sched_abc", "--project", "demo", "--reconcile-session", "demo-1")
	if err != nil || gotCancel.ReconcileSessionID != "demo-1" || !strings.Contains(out, "cancelled sched_abc") {
		t.Fatalf("reconcile got=%+v stdout=%q stderr=%q err=%v", gotCancel, out, stderr, err)
	}
}
