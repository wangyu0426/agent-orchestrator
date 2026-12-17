package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestListRunningReviewEvidenceRefsOnlyReturnsRunningRuns(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	workerID := seedRoundBudgetPR(t, s, "evidence-refs-worker", "evidence-refs-head")
	now := time.Now().UTC().Truncate(time.Second)
	run := domain.ReviewRun{
		ID: "evidence-refs-run", ReviewID: "review-" + string(workerID), SessionID: workerID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual,
		PRURL: roundBudgetPR, TargetSHA: "evidence-refs-head", Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, CreatedAt: now,
		EvidencePlan: &domain.ReviewEvidencePlan{
			Version: 1, RunID: "evidence-refs-run", RunPRURL: roundBudgetPR, PRURL: roundBudgetPR,
			Provider: "github", Host: "github.com", Repository: "acme/repo", PRNumber: 41,
			HeadRepository: "contributor/repo", WorkspaceRepositoryPath: ".", BaseSHA: "b", MergeBaseSHA: "m",
			TargetSHA: "evidence-refs-head", TargetTreeSHA: "t", EvidenceID: "evidence-1", SourceRepositoryRoot: "/repo",
		},
	}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	ids, _, err := s.ListRunningReviewEvidenceRefs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "evidence-1" {
		t.Fatalf("running refs = %v err=%v", ids, err)
	}
	if _, err := s.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, "x", "", false); err != nil {
		t.Fatal(err)
	}
	if ids, _, err = s.ListRunningReviewEvidenceRefs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("terminal run still referenced: %v err=%v", ids, err)
	}
}
