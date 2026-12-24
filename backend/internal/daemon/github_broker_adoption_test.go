package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestGitHubBrokerAdoptionFactsFollowDurableState(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "ao.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-1", RepoOriginURL: "https://github.com/org/repo.git", RegisteredAt: now}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	rec, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "project-1", Kind: domain.KindWorker,
		Metadata: domain.SessionMetadata{Branch: "ao/x"},
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	facts, err := githubBrokerAdoptionFacts(ctx, store, "github.com", rec.ID)
	if err != nil || !facts.Found || !facts.Authority || !facts.Active || !facts.ProjectActive ||
		facts.ProjectID != "project-1" || len(facts.Repos) != 1 || facts.Branches["org/repo"].Head != "ao/x" {
		t.Fatalf("facts = %+v err=%v", facts, err)
	}
	if missing, err := githubBrokerAdoptionFacts(ctx, store, "github.com", "nope"); err != nil || missing.Found {
		t.Fatalf("missing session facts = %+v err=%v", missing, err)
	}
	// A closed store is unknown, not "inactive": the caller must hold.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := githubBrokerAdoptionFacts(ctx, store, "github.com", rec.ID); err == nil {
		t.Fatalf("store failure must surface as an error")
	}
}
