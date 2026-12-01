package session_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestResolvePublicationBlocked_ClearsPersistedState(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "ao.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "proj-1",
		Path:          "/tmp/demo",
		RepoOriginURL: "https://github.com/acme/repo.git",
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	created, err := st.CreateSession(ctx, domain.SessionRecord{
		ID:        "sess-resolve",
		ProjectID: "proj-1",
		Kind:      domain.KindWorker,
		Harness:   domain.HarnessCodex,
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessID := created.ID
	if _, err := st.SetSessionPublicationBlocked(ctx, sessID, &domain.SessionPublicationBlocked{
		Stage:            "github_api",
		Code:             "GITHUB_BROKER_GITHUB_API_FAILED",
		Reason:           "HTTP 502",
		Repository:       "acme/repo",
		Head:             "ao/feature",
		Base:             "main",
		CommitProvenance: domain.PublicationProvenanceUnresolved,
		NextAction:       "Verify branch and claim PR",
		BlockedAt:        now,
	}, now); err != nil {
		t.Fatalf("SetSessionPublicationBlocked: %v", err)
	}

	svc := session.NewWithDeps(session.Deps{Store: st})
	got, err := svc.Get(ctx, sessID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PublicationBlocked == nil {
		t.Fatalf("expected PublicationBlocked on session before resolve")
	}

	resolved, err := svc.ResolvePublicationBlocked(ctx, sessID)
	if err != nil {
		t.Fatalf("ResolvePublicationBlocked: %v", err)
	}
	if resolved.PublicationBlocked != nil {
		t.Fatalf("expected PublicationBlocked to be nil after resolve, got %+v", resolved.PublicationBlocked)
	}
}
