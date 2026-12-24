package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestProductionDrainSourcesRegisterEverySource(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	if err := store.RegisterProductionDrainSources(); err != nil {
		t.Fatal(err)
	}
	fence, err := store.BeginBoot(context.Background(), "inc", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ActivateDrainBridge(context.Background(), fence, time.Now()); err != nil {
		t.Fatalf("activation refused after production registration: %v", err)
	}
	if drainbarrier.CheckGated(drainbarrier.Sources) != nil {
		t.Fatal("source list drifted")
	}
}
