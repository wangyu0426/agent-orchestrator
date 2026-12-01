package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

func TestGitHubBroker_GitCredentialGetStoreErase(t *testing.T) {
	var invalidated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cap-secret-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/internal/github/broker/token":
			var req brokerTokenRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.SessionID != "sess-42" || req.Repository != "wangyu0426/agent-orchestrator.git" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(brokerTokenResponseDTO{
				Token:      "ghs_cli_helper_token_1234567890",
				ExpiresAt:  time.Now().Add(1 * time.Hour),
				Username:   githubbroker.GitUsername,
				Host:       "github.com",
				Repository: "wangyu0426/agent-orchestrator",
			})
		case "/internal/github/broker/invalidate":
			invalidated = true
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("AO_SESSION_ID", "sess-42")
	t.Setenv(githubbroker.EnvBrokerToken, "cap-secret-123")

	resp, err := callGitHubBrokerToken(t.Context(), srv.URL, srv.Client(), "github.com", "wangyu0426/agent-orchestrator.git")
	if err != nil {
		t.Fatalf("callGitHubBrokerToken: %v", err)
	}
	if resp.Token != "ghs_cli_helper_token_1234567890" || resp.Username != "x-access-token" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	if err := callGitHubBrokerInvalidate(t.Context(), srv.URL, srv.Client(), "github.com", "wangyu0426/agent-orchestrator.git"); err != nil {
		t.Fatalf("callGitHubBrokerInvalidate: %v", err)
	}
	if !invalidated {
		t.Fatalf("expected invalidate endpoint to be called")
	}

	// Verify git credential stdin parsing.
	attrs := parseGitCredentialInput(bytes.NewBufferString("protocol=https\nhost=github.com\npath=wangyu0426/agent-orchestrator.git\n\n"))
	if attrs["protocol"] != "https" || attrs["host"] != "github.com" || attrs["path"] != "wangyu0426/agent-orchestrator.git" {
		t.Fatalf("unexpected parsed git credential attrs: %+v", attrs)
	}

	// Verify gh repo flag extraction.
	if got := extractGHRepoFlag([]string{"pr", "view", "-R", "owner/repo"}); got != "owner/repo" {
		t.Fatalf("extractGHRepoFlag(-R) = %q, want owner/repo", got)
	}
	if got := extractGHRepoFlag([]string{"api", "--repo=owner/repo2"}); got != "owner/repo2" {
		t.Fatalf("extractGHRepoFlag(--repo=) = %q, want owner/repo2", got)
	}
	if h, r := splitGHRepoSelector("ghe.example.com/org/repo", "github.com"); h != "ghe.example.com" || r != "org/repo" {
		t.Fatalf("splitGHRepoSelector(host/org/repo) = (%q, %q), want (ghe.example.com, org/repo)", h, r)
	}
	if got := parseOwnerRepoFromRemoteURL("ssh://git@github.com:22/wangyu0426/agent-orchestrator.git", "github.com"); got != "wangyu0426/agent-orchestrator" {
		t.Fatalf("parseOwnerRepoFromRemoteURL(ssh:22) = %q, want wangyu0426/agent-orchestrator", got)
	}

	// Verify buildBrokerGHEnv scrubs personal/MCP tokens and GH_HOST, and injects GH_ENTERPRISE_TOKEN for GHES hosts and GH_TOKEN for github.com.
	env := buildBrokerGHEnv([]string{"GITHUB_TOKEN=ghp_personal_1234567890", "GH_TOKEN=ghp_old_1234567890", "GITHUB_PERSONAL_ACCESS_TOKEN=ghp_mcp_1234567890", "GITHUB_PAT=ghp_pat_1234567890", "GH_HOST=evil.example.com", "PATH=/usr/bin"}, "ghs_fresh_1234567890", "ghe.internal.example", "/tmp/iso-gh")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "ghp_personal") || strings.Contains(joined, "ghp_old") || strings.Contains(joined, "ghp_mcp") || strings.Contains(joined, "ghp_pat") || strings.Contains(joined, "evil.example.com") {
		t.Fatalf("personal/MCP tokens or inherited GH_HOST leaked into gh child env: %s", joined)
	}
	if !strings.Contains(joined, "GH_ENTERPRISE_TOKEN=ghs_fresh_1234567890") || !strings.Contains(joined, "GH_HOST=ghe.internal.example") || !strings.Contains(joined, "GH_CONFIG_DIR=/tmp/iso-gh") {
		t.Fatalf("missing broker GH_ENTERPRISE_TOKEN, GH_HOST, or GH_CONFIG_DIR in child env: %s", joined)
	}
	dotComEnv := strings.Join(buildBrokerGHEnv([]string{"PATH=/usr/bin"}, "ghs_dotcom_1234567890", "github.com", "/tmp/iso-gh"), "\n")
	if !strings.Contains(dotComEnv, "GH_TOKEN=ghs_dotcom_1234567890") || !strings.Contains(dotComEnv, "GH_HOST=github.com") {
		t.Fatalf("expected GH_TOKEN for github.com, got: %s", dotComEnv)
	}

	// Verify resolveRealGHFromPath skips broker shim dir and handles Windows PATHEXT without recursing.
	tmp := t.TempDir()
	shimDir := filepath.Join(tmp, "github-broker-bin", "sess-1")
	realDir := filepath.Join(tmp, "real-bin")
	if err := os.MkdirAll(shimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shimDir, "gh.cmd"), []byte("shim"), 0o600); err != nil {
		t.Fatal(err)
	}
	realGH := filepath.Join(realDir, "gh.exe")
	if err := os.WriteFile(realGH, []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Also place ao beside gh in realDir to verify colocated installs resolve gh.
	if err := os.WriteFile(filepath.Join(realDir, "ao.exe"), []byte("ao"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotGH, err := resolveRealGHFromPath(shimDir+string(os.PathListSeparator)+realDir, "windows", ".EXE;.CMD")
	if err != nil || gotGH != realGH {
		t.Fatalf("resolveRealGHFromPath(windows) = (%q, %v), want (%q, nil)", gotGH, err, realGH)
	}
	if _, err := resolveRealGHFromPath(shimDir, "windows", ".EXE;.CMD"); err == nil {
		t.Fatalf("expected error when only broker shim dir is in PATH")
	}

	// Verify SSH config alias resolution catches `Host gh` -> `HostName github.com`.
	if got := parseSSHConfigHostname("user git\nhostname github.com\nport 22\n"); got != "github.com" {
		t.Fatalf("parseSSHConfigHostname = %q, want github.com", got)
	}
	sshCfgPath := filepath.Join(tmp, "ssh_config")
	if err := os.WriteFile(sshCfgPath, []byte("Host gh\n  HostName github.com\n  User git\nHost gh-alt\n  HostName ssh.github.com\n  Port 443\n  User git\nHost ghip\n  HostName 140.82.112.3\n  User git\nHost gl\n  HostName gitlab.com\n  User git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !sshResolvedHostnameTargetsHost(t.Context(), []string{"-F", sshCfgPath, "gh"}, "github.com") {
		t.Fatalf("expected SSH alias 'gh' -> github.com to be blocked")
	}
	if !sshResolvedHostnameTargetsHost(t.Context(), []string{"-F", sshCfgPath, "gh-alt"}, "github.com") {
		t.Fatalf("expected SSH alias 'gh-alt' -> ssh.github.com to be blocked")
	}
	if !sshResolvedHostnameTargetsHost(t.Context(), []string{"-F", sshCfgPath, "ghip"}, "github.com") {
		t.Fatalf("expected SSH alias 'ghip' -> direct IP 140.82.112.3 to be blocked")
	}
	if !sshResolvedHostnameTargetsHost(t.Context(), []string{"-F", sshCfgPath, "git@140.82.112.3"}, "github.com") {
		t.Fatalf("expected direct-IP SSH destination 140.82.112.3 to be blocked")
	}
	if sshResolvedHostnameTargetsHost(t.Context(), []string{"-F", sshCfgPath, "gl"}, "github.com") {
		t.Fatalf("expected SSH alias 'gl' -> gitlab.com to be allowed")
	}
}

func TestParseGHPRCreateArgsSupportsOnlyExplicitBrokerFields(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want ghPRCreateFlags
		bad  bool
	}{
		{name: "explicit flags", args: []string{"pr", "create", "-R", "org/repo", "-H", "ao/session", "-B", "main", "-t", "title", "-b", "body", "--draft"}, want: ghPRCreateFlags{repository: "org/repo", head: "ao/session", base: "main", title: "title", body: "body", draft: true}},
		{name: "body file", args: []string{"pr", "create", "--title=title", "--body-file=-"}, want: ghPRCreateFlags{title: "title", body: "piped body"}},
		{name: "fill rejected", args: []string{"pr", "create", "--fill", "--title", "title"}, bad: true},
		{name: "web rejected", args: []string{"pr", "create", "--web", "--title", "title"}, bad: true},
		{name: "missing title", args: []string{"pr", "create", "--body", "body"}, bad: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, recognized, err := parseGHPRCreateArgs(tc.args, strings.NewReader("piped body"))
			if !recognized {
				t.Fatal("PR create command was not recognized")
			}
			if tc.bad {
				if err == nil {
					t.Fatalf("parse result = %+v, want rejection", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parse = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestGitHubBrokerGHPRCreateUsesLoopbackDaemonOperation(t *testing.T) {
	cfg := setConfigEnv(t)
	t.Setenv("AO_SESSION_ID", "sess-42")
	t.Setenv(githubbroker.EnvBrokerToken, "cap-secret-123")
	var request brokerPRCreateRequestDTO
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/github/broker/pull-requests" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer cap-secret-123" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(brokerPRCreateResponseDTO{
			URL: "https://github.com/org/repo/pull/41", Number: 41, Repository: "org/repo",
			Head: "ao/session-1", Base: "main", Author: "yu-ao-worker[bot]",
		})
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }},
		"github-broker", "gh", "pr", "create", "-R", "org/repo", "-H", "ao/session-1", "-B", "main", "-t", "title", "-b", "body", "--draft")
	if err != nil {
		t.Fatalf("broker gh pr create: %v", err)
	}
	if strings.TrimSpace(out) != "https://github.com/org/repo/pull/41" {
		t.Fatalf("stdout = %q, want PR URL", out)
	}
	if request.SessionID != "sess-42" || request.Repository != "org/repo" || request.Head != "ao/session-1" || request.Base != "main" || request.Title != "title" || request.Body != "body" || !request.Draft {
		t.Fatalf("daemon PR request = %+v", request)
	}
}

func TestGitHubBrokerGHRejectsDirectPRCreationAPI(t *testing.T) {
	for _, args := range [][]string{
		{"api", "--method", "POST", "repos/org/repo/pulls", "-f", "title=title"},
		{"api", "-XPOST", "--repo", "org/repo", "repos/org/repo/pulls", "-f", "title=title"},
		{"api", "--repo", "org/repo", "--method=POST", "/repos/org/repo/pulls", "--input", "body.json"},
		{"api", "-X=POST", "https://api.github.com/repos/org/repo/pulls", "--input", "body.json"},
		{"api", "--method", "POST", "--repo", "org/repo", "api/v3/repos/org/repo/pulls", "--input", "body.json"},
	} {
		_, _, err := executeCLI(t, Deps{}, append([]string{"github-broker", "gh"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "use `gh pr create") {
			t.Errorf("direct PR API %q error = %v, want explicit broker-route rejection", args, err)
		}
	}
}

func TestGitHubBrokerGHPassesActionsLogAndArtifactReadsToGH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fake for the gh executable")
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "failed run logs", args: []string{"run", "view", "123", "--log-failed", "--repo", "org/repo"}},
		{name: "run artifacts", args: []string{"run", "download", "123", "--repo", "org/repo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			var request brokerTokenRequestDTO
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/internal/github/broker/token" || r.Method != http.MethodPost {
					http.NotFound(w, r)
					return
				}
				if r.Header.Get("Authorization") != "Bearer cap-secret-123" {
					http.Error(w, "bad capability", http.StatusUnauthorized)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(brokerTokenResponseDTO{
					Token: "ghs_actions_read_token_1234567890", ExpiresAt: time.Now().Add(time.Hour),
					Host: "github.com", Repository: "org/repo",
				})
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			t.Setenv(githubbroker.EnvBrokerHost, "github.com")
			t.Setenv("AO_SESSION_ID", "sess-42")
			t.Setenv(githubbroker.EnvBrokerToken, "cap-secret-123")

			fakeBin := t.TempDir()
			argsPath := filepath.Join(t.TempDir(), "gh-args.txt")
			tokenPath := filepath.Join(t.TempDir(), "gh-token.txt")
			fakeGH := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$AO_TEST_GH_ARGS\"\nprintf '%s' \"$GH_TOKEN\" > \"$AO_TEST_GH_TOKEN\"\n"
			if err := os.WriteFile(filepath.Join(fakeBin, "gh"), []byte(fakeGH), 0o700); err != nil {
				t.Fatalf("write fake gh: %v", err)
			}
			t.Setenv("AO_TEST_GH_ARGS", argsPath)
			t.Setenv("AO_TEST_GH_TOKEN", tokenPath)
			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if _, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, append([]string{"github-broker", "gh"}, tc.args...)...); err != nil {
				t.Fatalf("broker gh %v: %v", tc.args, err)
			}
			if request.SessionID != "sess-42" || request.Repository != "org/repo" || request.Host != "github.com" {
				t.Fatalf("token request = %+v, want the authorized run repository", request)
			}
			argsBody, err := os.ReadFile(argsPath)
			if err != nil {
				t.Fatalf("read fake gh args: %v", err)
			}
			if got, want := string(argsBody), strings.Join(tc.args, "\n")+"\n"; got != want {
				t.Fatalf("gh args = %q, want %q", got, want)
			}
			tokenBody, err := os.ReadFile(tokenPath)
			if err != nil {
				t.Fatalf("read fake gh token: %v", err)
			}
			if string(tokenBody) != "ghs_actions_read_token_1234567890" {
				t.Fatalf("GH_TOKEN = %q, want brokered token", tokenBody)
			}
		})
	}
}

func TestGitHubBrokerPRCreateFailsClosedOnStaleRunFile(t *testing.T) {
	cfg := setConfigEnv(t)
	if err := runfile.Write(cfg.runFile, runfile.Info{PID: 999999999, Port: 1, StartedAt: time.Unix(100, 0)}); err != nil {
		t.Fatalf("write stale run file: %v", err)
	}
	t.Setenv("AO_SESSION_ID", "sess-42")
	t.Setenv(githubbroker.EnvBrokerToken, "cap-secret-123")
	c := &commandContext{deps: Deps{
		HTTPClient:   &http.Client{},
		ProcessAlive: func(int) bool { return false },
	}}
	_, err := c.createWorkerPullRequest(t.Context(), "github.com", "org/repo", ghPRCreateFlags{title: "title"})
	if err == nil || !strings.Contains(err.Error(), "stale run-file") {
		t.Fatalf("create with stale run file error = %v, want fail-closed stale run-file error", err)
	}
}

func TestFormatPublicationBlockedErrorIncludesHandoffAndRedactsSecrets(t *testing.T) {
	syntheticSecret := "ghp_" + strings.Repeat("a", 36)
	err := formatPublicationBlockedError(
		t.Context(),
		"agent-orchestrator-47",
		"wangyu0426/agent-orchestrator",
		"ao/scheduled-intake/issue-115",
		"main",
		errors.New("broker rejected token "+syntheticSecret),
	)
	msg := err.Error()
	for _, want := range []string{
		"publication-blocked",
		"session=agent-orchestrator-47",
		"repo=wangyu0426/agent-orchestrator",
		"branch=ao/scheduled-intake/issue-115",
		"base=main",
		"do not fall back to personal credentials",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected %q in publication-blocked message: %s", want, msg)
		}
	}
	if strings.Contains(msg, syntheticSecret) {
		t.Fatalf("expected secret token to be redacted in publication-blocked message: %s", msg)
	}
}
