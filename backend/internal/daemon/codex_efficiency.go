package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/observe/sentryobs"
	usagepipeline "github.com/aoagents/agent-orchestrator/backend/internal/observe/usage"
)

func codexEfficiencyHomes(deviceHome string) []string {
	return append([]string{deviceHome}, filepath.SplitList(os.Getenv("AO_CODEX_USAGE_HOMES"))...)
}

func startCodexEfficiency(ctx context.Context, collector *usagepipeline.CodexEfficiencyCollector, log *slog.Logger) <-chan struct{} {
	if collector == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sentryobs.RecoverBackground()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if err := collector.Poll(ctx); err != nil && ctx.Err() == nil {
				log.Warn("Codex usage poll incomplete", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}
