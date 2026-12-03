package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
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
		case r.URL.Path == "/healthz":
			writeIntakeTestHealth(w, r, t)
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
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/scheduled-intakes":
			if r.URL.Query().Get("scheduleId") != "sched_abc" {
				t.Error("schedule lookup is missing the ID filter")
			}
			_, _ = io.WriteString(w, `{"items":[{"id":"sched_abc","projectId":"demo","status":"scheduled"}]}`)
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

	out, stderr, err = executeCLI(t, deps, "intake", "list", "sched_abc")
	if err != nil || !strings.Contains(out, "sched_abc") {
		t.Fatalf("lookup stdout=%q stderr=%q err=%v", out, stderr, err)
	}

	out, stderr, err = executeCLI(t, deps, "intake", "cancel", "sched_abc", "--reason", "not needed")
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

func TestScheduleAndAssignUsesLocalCapabilityWithoutFollowingRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner credential file uses Unix permissions")
	}
	cfg := setConfigEnv(t)
	t.Setenv("AO_SESSION_ID", "")
	t.Setenv(caller.ShellTerminalEnv, "")
	t.Setenv("AO_SCHEDULED_INTAKE_OWNER_TOKEN", "")
	const capability = "test-local-owner-capability-not-a-secret"
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(cfg.dataDir, "scheduled-intake-owner-token")
	if err := os.WriteFile(credential, []byte(capability+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var redirect atomic.Bool
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			writeIntakeTestHealth(w, r, t)
		case "/internal/telemetry/cli-invoked":
			w.WriteHeader(http.StatusAccepted)
		case "/api/v1/projects/demo":
			_, _ = io.WriteString(w, `{"project":{"id":"demo","kind":"single_repo"}}`)
		case "/leaked":
			t.Error("secret-bearing request followed a redirect")
		case "/api/v1/projects/demo/scheduled-intakes":
			posts.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+capability {
				t.Error("owner capability missing")
			}
			if redirect.Load() {
				http.Redirect(w, r, "/leaked", http.StatusTemporaryRedirect)
				return
			}
			var body createScheduledIntakeDTO
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Assign ||
				body.TimeZone != "Australia/Sydney" || body.NotBefore != "2026-12-02T07:00" ||
				body.Harness != "" || body.AllowFallback {
				t.Errorf("create args=%+v err=%v", body, err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"sched_1","issueId":"github:acme/demo#115","projectId":"demo","notBefore":"2026-12-01T20:00:00Z","harness":"codex","status":"scheduled","assignmentAssignee":"owner","statusReason":"assignment pending: repeat the same request"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)
	deps := Deps{ProcessAlive: func(int) bool { return true }}
	args := []string{"intake", "schedule", "--project", "demo", "--issue", "115", "--not-before", "2026-12-02T07:00", "--timezone", "Australia/Sydney", "--assign"}

	out, stderr, err := executeCLI(t, deps, args...)
	if err == nil || !strings.Contains(err.Error(), "repeat the same request") || posts.Load() != 1 {
		t.Fatalf("expected recoverable assignment failure: posts=%d err=%v", posts.Load(), err)
	}
	for _, want := range []string{"sched_1", "2026-12-02T07:00:00+11:00 Australia/Sydney", "2026-12-01T20:00:00Z UTC", "codex (no-fallback)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %s", want, out)
		}
	}
	if strings.Contains(out+stderr+err.Error(), capability) {
		t.Fatal("capability appeared in CLI output")
	}

	redirect.Store(true)
	if _, _, err := executeCLI(t, deps, args...); err == nil || posts.Load() != 2 {
		t.Fatalf("redirect did not fail: posts=%d err=%v", posts.Load(), err)
	}

	t.Setenv("AO_SESSION_ID", "demo-1")
	if _, _, err := executeCLI(t, deps, args...); err == nil || posts.Load() != 2 {
		t.Fatalf("worker invoked the owner mutation: posts=%d err=%v", posts.Load(), err)
	}

	t.Setenv("AO_SESSION_ID", "")
	if err := os.Chmod(credential, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeCLI(t, deps, args...); err == nil || !strings.Contains(err.Error(), "owner-only") || posts.Load() != 2 {
		t.Fatalf("unsafe credential file was accepted: posts=%d err=%v", posts.Load(), err)
	}
}

func writeIntakeTestHealth(w http.ResponseWriter, r *http.Request, t *testing.T) {
	t.Helper()
	if r.Header.Get("Authorization") != "" {
		t.Error("health probe carried owner capability")
	}
	_, _ = fmt.Fprintf(w, `{"service":%q,"pid":%d}`, daemonmeta.ServiceName, os.Getpid())
}
