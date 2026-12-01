package session_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type fakeClaimSCM struct {
	obsByNumber map[int]ports.SCMPRObservation
}

func (f *fakeClaimSCM) FetchPullRequests(_ context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	ref := refs[0]
	return []ports.SCMObservation{{
		Fetched:  true,
		Provider: ref.Repo.Provider,
		Host:     ref.Repo.Host,
		Repo:     ref.Repo.Repo,
		PR:       f.obsByNumber[ref.Number],
	}}, nil
}

func (f *fakeClaimSCM) FetchReviewThreads(_ context.Context, _ ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	return ports.SCMReviewObservation{}, nil
}

func (f *fakeClaimSCM) ParseRepository(_ string) (ports.SCMRepo, bool) {
	return ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "acme", Name: "repo", Repo: "acme/repo"}, true
}

func TestSessionPublicationBlocked_MatchesRecoveryCommitSHA(t *testing.T) {
	blocked := &domain.SessionPublicationBlocked{
		Repository: "acme/repo",
		Head:       "ao/feature",
		Base:       "main",
		CommitSHA:  "1111111111111111111111111111111111111111",
	}
	if blocked.MatchesRecovery("acme/repo", "ao/feature", "main", "") {
		t.Fatalf("expected missing headSHA to fail match when CommitSHA is known")
	}
	if blocked.MatchesRecovery("acme/repo", "ao/feature", "main", "2222222222222222222222222222222222222222") {
		t.Fatalf("expected mismatched headSHA to fail match when CommitSHA is known")
	}
	if !blocked.MatchesRecovery("acme/repo", "ao/feature", "main", "1111111111111111111111111111111111111111") {
		t.Fatalf("expected matching repo/head/base/headSHA to match")
	}
}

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

func TestClaimPR_OnlyClearsMatchingPublicationBlocked(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "ao.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "proj-claim",
		Path:          "/tmp/demo",
		RepoOriginURL: "https://github.com/acme/repo.git",
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	created, err := st.CreateSession(ctx, domain.SessionRecord{
		ID:        "sess-claim",
		ProjectID: "proj-claim",
		Kind:      domain.KindWorker,
		Harness:   domain.HarnessCodex,
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		Metadata:  domain.SessionMetadata{WorkspacePath: "/tmp/demo-wt", Branch: "ao/feature"},
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessID := created.ID

	const expectedSHA = "1111111111111111111111111111111111111111"
	if _, err := st.SetSessionPublicationBlocked(ctx, sessID, &domain.SessionPublicationBlocked{
		Stage:            "github_api",
		Code:             "GITHUB_BROKER_GITHUB_API_FAILED",
		Reason:           "HTTP 502",
		Repository:       "acme/repo",
		Head:             "ao/feature",
		Base:             "main",
		CommitSHA:        expectedSHA,
		CommitProvenance: domain.PublicationProvenanceVerifiedPushed,
		NextAction:       "Open PR and claim it",
		BlockedAt:        now,
	}, now); err != nil {
		t.Fatalf("SetSessionPublicationBlocked: %v", err)
	}

	scm := &fakeClaimSCM{
		obsByNumber: map[int]ports.SCMPRObservation{
			10: {
				URL:          "https://github.com/acme/repo/pull/10",
				Number:       10,
				Title:        "Unrelated branch PR",
				Author:       "operator",
				SourceBranch: "ao/other",
				TargetBranch: "main",
				HeadSHA:      expectedSHA,
			},
			11: {
				URL:          "https://github.com/acme/repo/pull/11",
				Number:       11,
				Title:        "Missing head SHA PR",
				Author:       "operator",
				SourceBranch: "ao/feature",
				TargetBranch: "main",
				HeadSHA:      "",
			},
			12: {
				URL:          "https://github.com/acme/repo/pull/12",
				Number:       12,
				Title:        "Mismatched head SHA PR",
				Author:       "operator",
				SourceBranch: "ao/feature",
				TargetBranch: "main",
				HeadSHA:      "2222222222222222222222222222222222222222",
			},
			13: {
				URL:          "https://github.com/acme/repo/pull/13",
				Number:       13,
				Title:        "Matching operator PR",
				Author:       "operator",
				SourceBranch: "ao/feature",
				TargetBranch: "main",
				HeadSHA:      expectedSHA,
			},
		},
	}

	svc := session.NewWithDeps(session.Deps{Store: st, SCM: scm, PRClaimer: st})

	// 1) Unrelated branch PR retains blocked state.
	if _, err := svc.ClaimPR(ctx, sessID, "10", session.ClaimPROptions{AllowTakeover: true}); err != nil {
		t.Fatalf("ClaimPR(10): %v", err)
	}
	if got, err := svc.Get(ctx, sessID); err != nil || got.PublicationBlocked == nil {
		t.Fatalf("expected unrelated PR claim to retain PublicationBlocked, got=%+v err=%v", got.PublicationBlocked, err)
	}

	// 2) Missing head SHA retains blocked state when CommitSHA is known.
	if _, err := svc.ClaimPR(ctx, sessID, "11", session.ClaimPROptions{AllowTakeover: true}); err != nil {
		t.Fatalf("ClaimPR(11): %v", err)
	}
	if got, err := svc.Get(ctx, sessID); err != nil || got.PublicationBlocked == nil {
		t.Fatalf("expected missing-SHA PR claim to retain PublicationBlocked, got=%+v err=%v", got.PublicationBlocked, err)
	}

	// 3) Mismatched head SHA retains blocked state.
	if _, err := svc.ClaimPR(ctx, sessID, "12", session.ClaimPROptions{AllowTakeover: true}); err != nil {
		t.Fatalf("ClaimPR(12): %v", err)
	}
	if got, err := svc.Get(ctx, sessID); err != nil || got.PublicationBlocked == nil {
		t.Fatalf("expected mismatched-SHA PR claim to retain PublicationBlocked, got=%+v err=%v", got.PublicationBlocked, err)
	}

	// 4) Matching repo/head/base/headSHA clears blocked state.
	if _, err := svc.ClaimPR(ctx, sessID, "13", session.ClaimPROptions{AllowTakeover: true}); err != nil {
		t.Fatalf("ClaimPR(13): %v", err)
	}
	if got, err := svc.Get(ctx, sessID); err != nil || got.PublicationBlocked != nil {
		t.Fatalf("expected matching PR claim to clear PublicationBlocked, got=%+v err=%v", got.PublicationBlocked, err)
	}
}
