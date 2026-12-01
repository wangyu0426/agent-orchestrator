package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestSessionPublicationBlocked_SurvivesRestartAndClearsOnlyExplicitly(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ao.db")

	s1, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open(1): %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s1.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "proj-1",
		Path:          "/tmp/demo",
		RepoOriginURL: "https://github.com/acme/repo.git",
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	created, err := s1.CreateSession(ctx, domain.SessionRecord{
		ID:        "sess-1",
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

	blocked := &domain.SessionPublicationBlocked{
		Stage:            "github_api",
		Code:             "GITHUB_BROKER_GITHUB_API_FAILED",
		Reason:           "HTTP 502: bad gateway",
		Repository:       "acme/repo",
		Head:             "ao/feature",
		Base:             "main",
		CommitSHA:        "1111111111111111111111111111111111111111",
		CommitProvenance: domain.PublicationProvenanceVerifiedPushed,
		NextAction:       "Retry PR creation or run: ao session claim-pr sess-1 <pr-url>",
		BlockedAt:        now,
	}
	ok, err := s1.SetSessionPublicationBlocked(ctx, sessID, blocked, now)
	if err != nil || !ok {
		t.Fatalf("SetSessionPublicationBlocked: ok=%v err=%v", ok, err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}

	// Simulate daemon restart / adoption by reopening the SQLite database.
	s2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open(2): %v", err)
	}
	defer func() { _ = s2.Close() }()

	got, found, err := s2.GetSession(ctx, sessID)
	if err != nil || !found {
		t.Fatalf("GetSession after restart: found=%v err=%v", found, err)
	}
	if got.PublicationBlocked == nil {
		t.Fatalf("expected PublicationBlocked to survive restart")
	}
	if got.PublicationBlocked.Code != blocked.Code ||
		got.PublicationBlocked.CommitSHA != blocked.CommitSHA ||
		got.PublicationBlocked.CommitProvenance != domain.PublicationProvenanceVerifiedPushed ||
		got.PublicationBlocked.NextAction != blocked.NextAction {
		t.Fatalf("unexpected PublicationBlocked after restart: %+v", got.PublicationBlocked)
	}

	// Clearing explicitly removes the blocked state.
	ok, err = s2.SetSessionPublicationBlocked(ctx, sessID, nil, now.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("clear SetSessionPublicationBlocked: ok=%v err=%v", ok, err)
	}
	got, found, err = s2.GetSession(ctx, sessID)
	if err != nil || !found {
		t.Fatalf("GetSession after clear: found=%v err=%v", found, err)
	}
	if got.PublicationBlocked != nil {
		t.Fatalf("expected PublicationBlocked to be cleared, got %+v", got.PublicationBlocked)
	}
}
