package config

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/museremote"
)

func TestMuseRemoteConfigDefaultsOff(t *testing.T) {
	t.Setenv(museremote.EnabledEnv, "")
	t.Setenv(museremote.AdapterCommandEnv, "")
	t.Setenv(museremote.WorkerLoginEnv, "")
	t.Setenv(museremote.RepositoriesEnv, "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MuseRemote.Enabled {
		t.Fatal("MuseRemote.Enabled = true, want default off")
	}
}

func TestMuseRemoteConfigEnabledButIncompleteFailsLoad(t *testing.T) {
	t.Setenv(museremote.EnabledEnv, "on")
	t.Setenv(museremote.AdapterCommandEnv, "")
	t.Setenv(museremote.WorkerLoginEnv, "")
	t.Setenv(museremote.RepositoriesEnv, "")

	if _, err := Load(); err == nil {
		t.Fatal("Load succeeded with an incomplete muse remote gate, want fail-closed error")
	}
}

func TestMuseRemoteConfigEnabledValid(t *testing.T) {
	t.Setenv(museremote.EnabledEnv, "on")
	t.Setenv(museremote.AdapterCommandEnv, "/opt/muse-acp-adapter/muse-acp")
	t.Setenv(museremote.WorkerLoginEnv, "lichewangfreelancer-worker")
	t.Setenv(museremote.RepositoriesEnv, "wangyu0426/agent-orchestrator")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.MuseRemote.Enabled || !cfg.MuseRemote.AllowsRepository("wangyu0426/agent-orchestrator") {
		t.Fatalf("MuseRemote = %+v, want enabled with allowlisted repository", cfg.MuseRemote)
	}
}
