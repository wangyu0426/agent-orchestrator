package codexappserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

func TestCodexProcessEnv_BrokerCredentialIsolationPreservesShimAndUnrelatedMCP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shim precedence test")
	}
	root := t.TempDir()
	shimDir := filepath.Join(root, "runtime", "github-broker-bin", "codex-worker-1")
	ghConfigDir := filepath.Join(root, "runtime", "github-broker-gh", "codex-worker-1")
	launchDir := filepath.Join(root, "homebrew", "bin")
	for _, dir := range []string{shimDir, ghConfigDir, launchDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	codexBin := filepath.Join(launchDir, "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launchDir, "gh"), []byte("#!/bin/sh\necho real-gh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate inherited personal GitHub and MCP credentials in the daemon process.
	t.Setenv("GH_TOKEN", "ghp_inherited_gh")
	t.Setenv("GITHUB_TOKEN", "ghp_inherited_github")
	t.Setenv("AO_GITHUB_TOKEN", "ghp_inherited_ao")
	t.Setenv("GITHUB_PERSONAL_ACCESS_TOKEN", "ghp_inherited_mcp_pat")
	t.Setenv("GITHUB_PAT", "ghp_inherited_pat")

	brokerEnv := githubbroker.WorkerEnv(githubbroker.WorkerEnvOptions{
		BrokerToken:     "cap-codex-123",
		GitHubHost:      "github.com",
		AOBinary:        "/opt/ao/bin/ao",
		GHConfigDir:     ghConfigDir,
		GHShimDir:       shimDir,
		CurrentPATH:     "/usr/bin:/bin",
		AuthorizedRepos: []string{"owner/repo"},
	})

	envSlice := codexProcessEnv(context.Background(), codexBin, brokerEnv)
	envMap := make(map[string]string, len(envSlice))
	for _, kv := range envSlice {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	// Broker gh shim must remain ahead of launchDir (which also contains real gh).
	parts := strings.Split(envMap["PATH"], string(os.PathListSeparator))
	if len(parts) == 0 || parts[0] != shimDir {
		t.Fatalf("PATH[0] = %q, want broker gh shim dir %q ahead of launchDir %q (PATH=%q)", parts[0], shimDir, launchDir, envMap["PATH"])
	}

	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "AO_GITHUB_TOKEN", "GITHUB_PERSONAL_ACCESS_TOKEN", "GITHUB_PAT"} {
		if got := envMap[key]; got != "" {
			t.Fatalf("%s = %q, want empty (scrubbed from daemon environment)", key, got)
		}
	}
	if got := envMap["GH_CONFIG_DIR"]; got != ghConfigDir {
		t.Fatalf("GH_CONFIG_DIR = %q, want %q", got, ghConfigDir)
	}
	if got := envMap[githubbroker.EnvBrokerToken]; got != "cap-codex-123" {
		t.Fatalf("%s = %q, want cap-codex-123", githubbroker.EnvBrokerToken, got)
	}

	// Unrelated MCP server configuration remains intact.
	cfg := threadConfig("medium", []ports.ChatMCPServerConfig{
		{Name: "ao", Type: "stdio", Command: "/opt/ao/bin/ao", Args: []string{"mcp"}},
		{Name: "docs", Type: "http", URL: "https://docs.example.com/mcp"},
	})
	servers, ok := cfg["mcp_servers"].(map[string]any)
	if !ok || len(servers) != 2 {
		t.Fatalf("threadConfig mcp_servers = %#v, want 2 unrelated servers preserved", cfg["mcp_servers"])
	}
}
