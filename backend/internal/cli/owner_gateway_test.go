package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
)

const testOperatorToken = "test-operator-token-not-a-real-secret"

// useOwnerGateway points owner commands at srv with a valid token and no
// session, as in the owner's shell.
func useOwnerGateway(t *testing.T, srv *httptest.Server) {
	t.Helper()
	t.Setenv("AO_SESSION_ID", "")
	t.Setenv(config.OperatorTokenEnv, testOperatorToken)
	t.Setenv(operatorGatewayURLEnv, srv.URL)
}

// ownerCommands is every dependency graph owner write with its gateway route.
func ownerCommands(t *testing.T) map[string][]string {
	t.Helper()
	plan := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(plan, []byte(`{"rootKey":"root","releaseAssignee":"alice","nodes":[{"key":"root","issue":"#100"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	graph := []string{"project", "dependency-graph"}
	const base = "/api/v1/projects/demo/dependency-graph"
	return map[string][]string{
		"POST " + base + "/manifest-approval":       append(graph[:2:2], "approve-manifest", "demo", "--root", "100", "--manifest-hash", hash, "--approved-identity", "alice", "--approval-token", "tok"),
		"POST " + base + "/apply":                   append(graph[:2:2], "apply", "demo", "--plan-file", plan, "--approved-identity", "alice", "--approved-plan-hash", hash, "--idempotency-key", "dag-key-00000001"),
		"POST " + base + "/operations/op-1/recover": append(graph[:2:2], "recover", "demo", "--operation-id", "op-1", "--plan-hash", hash, "--idempotency-key", "dag-key-00000001", "--reason", "checked", "--quarantine"),
		"DELETE " + base + "/roots/100":             append(graph[:2:2], "remove-root", "demo", "--root", "100"),
		"POST /api/v1/projects/demo/auto-merge":     {"project", "auto-merge", "demo", "--enable", "--require-check", "go test"},
	}
}

func TestOwnerCommandsCallGatewayWithTokenAndNeverTheDaemon(t *testing.T) {
	cfg := setConfigEnv(t)
	daemon := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "dependency-graph") {
			t.Errorf("owner command called the daemon: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(daemon.Close)
	writeRunFileFor(t, cfg, daemon)
	var got, auth, session string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, auth, session = r.Method+" "+r.URL.Path, r.Header.Get("Authorization"), r.Header.Get(caller.Header)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(gateway.Close)
	useOwnerGateway(t, gateway)

	for want, args := range ownerCommands(t) {
		got, auth, session = "", "", ""
		if _, errOut, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...); err != nil {
			t.Fatalf("%s: %v\nstderr=%s", want, err, errOut)
		}
		if got != want || auth != "Bearer "+testOperatorToken || session != "" {
			t.Errorf("gateway got %q auth=%q session=%q, want %q with the token and no session", got, auth, session, want)
		}
	}
}

func TestOwnerCommandsRefuseBeforeSendingWithoutOwnerShell(t *testing.T) {
	setConfigEnv(t)
	calls := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	t.Cleanup(gateway.Close)
	for name, set := range map[string]func(){
		"no token":           func() { t.Setenv(config.OperatorTokenEnv, "") },
		"malformed token":    func() { t.Setenv(config.OperatorTokenEnv, "two words") },
		"agent session":      func() { t.Setenv("AO_SESSION_ID", "worker-1") },
		"plain HTTP gateway": func() { t.Setenv(operatorGatewayURLEnv, "http://gateway.example:3311") },
		"credentials in URL": func() { t.Setenv(operatorGatewayURLEnv, "https://user:pass@gateway.example") },
	} {
		t.Setenv(caller.ShellTerminalEnv, "")
		useOwnerGateway(t, gateway)
		set()
		for route, args := range ownerCommands(t) {
			if _, _, err := executeCLI(t, Deps{}, args...); err == nil || ExitCode(err) != 2 {
				t.Errorf("%s: %s error = %v, want usage error", name, route, err)
			}
		}
	}
	if calls != 0 {
		t.Fatalf("gateway calls = %d, want 0", calls)
	}
}

func TestOwnerCommandErrorsExplainTheRefusalWithoutTheToken(t *testing.T) {
	setConfigEnv(t)
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusUnauthorized, `{"error":"unauthorized"}`, "refused the token"},
		{http.StatusForbidden, `{"error":"forbidden"}`, "disabled"},
		{http.StatusForbidden, `{"error":"forbidden","code":"OWNER_CREDENTIAL_UNCONFIGURED","message":"not configured"}`, "OWNER_CREDENTIAL_UNCONFIGURED"},
		{http.StatusNotImplemented, `<html>`, "upgrade"},
		{http.StatusBadGateway, `{"error":"bad_gateway"}`, "outcome is unknown"},
		{http.StatusOK, `{"projectId":`, "outcome is unknown"},
		{http.StatusConflict, `{"error":"conflict","code":"DEPENDENCY_MANIFEST_STALE","message":"changed"}`, "DEPENDENCY_MANIFEST_STALE"},
		{http.StatusTemporaryRedirect, ``, "HTTP 307"},
	} {
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.status == http.StatusTemporaryRedirect {
				if r.URL.Path == "/moved" {
					t.Error("followed a redirect with the token")
				}
				w.Header().Set("Location", "/moved")
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		useOwnerGateway(t, gateway)
		_, errOut, err := executeCLI(t, Deps{}, "project", "dependency-graph", "remove-root", "demo", "--root", "100")
		gateway.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("HTTP %d %s: error = %v, want %q", tc.status, tc.body, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error()+errOut, testOperatorToken) {
			t.Errorf("HTTP %d: error output contains the token", tc.status)
		}
	}
}
