package agyacp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/processenv"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

func TestAgyProcessEnv_BrokerCredentialIsolationScrubsInheritedAndMCPTokens(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shim precedence test")
	}
	root := t.TempDir()
	shimDir := filepath.Join(root, "runtime", "github-broker-bin", "agy-worker-1")
	ghConfigDir := filepath.Join(root, "runtime", "github-broker-gh", "agy-worker-1")
	for _, dir := range []string{shimDir, ghConfigDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate inherited personal GitHub and MCP credentials in the daemon process.
	t.Setenv("GH_TOKEN", "ghp_inherited_gh")
	t.Setenv("GITHUB_TOKEN", "ghp_inherited_github")
	t.Setenv("AO_GITHUB_TOKEN", "ghp_inherited_ao")
	t.Setenv("GITHUB_PERSONAL_ACCESS_TOKEN", "ghp_inherited_mcp_pat")
	t.Setenv("GITHUB_PAT", "ghp_inherited_pat")

	brokerEnv := githubbroker.WorkerEnv(githubbroker.WorkerEnvOptions{
		BrokerToken:     "cap-agy-123",
		GitHubHost:      "github.com",
		AOBinary:        "/opt/ao/bin/ao",
		GHConfigDir:     ghConfigDir,
		GHShimDir:       shimDir,
		CurrentPATH:     "/usr/local/bin:/usr/bin:/bin",
		AuthorizedRepos: []string{"owner/repo"},
	})
	brokerEnv[disableWorkspaceTrustEnvVar] = "1"

	merged := processenv.Merge(brokerEnv)
	envMap := make(map[string]string, len(merged))
	for _, kv := range merged {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	parts := strings.Split(envMap["PATH"], string(os.PathListSeparator))
	if len(parts) == 0 || parts[0] != shimDir {
		t.Fatalf("PATH[0] = %q, want broker gh shim dir %q (PATH=%q)", parts[0], shimDir, envMap["PATH"])
	}
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "AO_GITHUB_TOKEN", "GITHUB_PERSONAL_ACCESS_TOKEN", "GITHUB_PAT"} {
		if got := envMap[key]; got != "" {
			t.Fatalf("%s = %q, want empty (scrubbed from daemon environment)", key, got)
		}
	}
	if got := envMap["GH_CONFIG_DIR"]; got != ghConfigDir {
		t.Fatalf("GH_CONFIG_DIR = %q, want %q", got, ghConfigDir)
	}
	if got := envMap[githubbroker.EnvBrokerToken]; got != "cap-agy-123" {
		t.Fatalf("%s = %q, want cap-agy-123", githubbroker.EnvBrokerToken, got)
	}
}
