package config

import (
	"os"

	"github.com/aoagents/agent-orchestrator/backend/internal/museremote"
)

// loadMuseRemote loads the experimental, default-off remote Muse worker
// gate. Enabling it validates configuration only: no harness, chat
// driver, reviewer, or routing target is registered, and no work is
// dispatched. See docs/muse-remote-worker.md.
func loadMuseRemote() (museremote.Config, error) {
	return museremote.LoadConfig(os.LookupEnv)
}
