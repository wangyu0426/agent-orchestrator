package store_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

const roundBudgetPR = "https://github.com/acme/repo/pull/41"

func TestAutomaticReviewRoundsCapThirdApprovalAndPersistAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	workerID := seedRoundBudgetPR(t, s, "budget-worker", "head-1")

	for n := 1; n <= 3; n++ {
		head := "head-" + string(rune('0'+n))
		if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		tracked, ok, err := s.GetPR(ctx, roundBudgetPR)
		if err != nil || !ok || tracked.HeadSHA != head {
			t.Fatalf("tracked PR head = %q, want %q (found=%v err=%v)", tracked.HeadSHA, head, ok, err)
		}
		run := automaticReviewRun("round-approval-"+string(rune('0'+n)), workerID, head)
		if budget, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, run, 3, "global"); err != nil || !admitted {
			t.Fatalf("admit round %d: admitted=%v reason=%q budget=%+v err=%v", n, admitted, reason, budget, err)
		}
		verdict := domain.VerdictChangesRequested
		if n == 3 {
			verdict = domain.VerdictApproved
		}
		completeAutomaticReview(t, s, run.ID, verdict)
	}

	clean, err := s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "head-3", 3, "global")
	if err != nil || clean.RoundsUsed != 3 || clean.EffectiveLimit != 3 || !clean.Exhausted || clean.NeedsHuman {
		t.Fatalf("third approval budget = %+v, err=%v; want 3/3 exhausted without human escalation", clean, err)
	}
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: "head-4"}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	denied := automaticReviewRun("round-approval-4", workerID, "head-4")
	budget, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, denied, 3, "global")
	if err != nil || admitted || reason != "automatic_review_round_limit_reached" || !budget.NeedsHuman {
		t.Fatalf("fourth round admission = admitted:%v reason:%q budget:%+v err:%v", admitted, reason, budget, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "head-4", 3, "global")
	if err != nil || resumed.RoundsUsed != 3 || !resumed.Exhausted || !resumed.NeedsHuman {
		t.Fatalf("restarted budget = %+v, err=%v", resumed, err)
	}
}

func TestAutomaticReviewRunPersistsImmutableEvidencePlan(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	workerID := seedRoundBudgetPR(t, s, "evidence-worker", "evidence-head")
	plan := &domain.ReviewEvidencePlan{
		Version: 1, RunID: "evidence-run", RunPRURL: roundBudgetPR, PRURL: roundBudgetPR,
		Provider: "github", Host: "github.com", Repository: "acme/repo", PRNumber: 41,
		HeadRepository: "acme/repo", WorkspaceRepositoryPath: ".",
		BaseSHA: "base-commit", MergeBaseSHA: "merge-base-commit", TargetSHA: "evidence-head",
		TargetTreeSHA: "target-tree", ArchiveSHA256: "archive-hash", SnapshotSHA256: "snapshot-hash",
		PatchSHA256: "patch-hash", EvidenceID: "content-addressed-evidence",
	}
	run := automaticReviewRun(plan.RunID, workerID, "evidence-head")
	run.EvidencePlan = plan
	if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, run, 3, "global"); err != nil || !admitted {
		t.Fatalf("admit automatic run: admitted=%v reason=%q err=%v", admitted, reason, err)
	}
	stored, ok, err := s.GetReviewRun(ctx, run.ID)
	if err != nil || !ok || stored.EvidencePlan == nil || *stored.EvidencePlan != *plan {
		t.Fatalf("stored evidence plan = %+v found=%v err=%v; want %+v", stored.EvidencePlan, ok, err, plan)
	}
}

func TestAutomaticReviewThirdChangesRequestsPausesWithoutFourthDispatch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	workerID := seedRoundBudgetPR(t, s, "changes-worker", "head-1")
	for n := 1; n <= 3; n++ {
		head := "change-head-" + string(rune('0'+n))
		if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		run := automaticReviewRun("round-changes-"+string(rune('0'+n)), workerID, head)
		if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, run, 3, "global"); err != nil || !admitted {
			t.Fatalf("admit round %d: admitted=%v reason=%q err=%v", n, admitted, reason, err)
		}
		completeAutomaticReview(t, s, run.ID, domain.VerdictChangesRequested)
	}
	budget, err := s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "change-head-3", 3, "global")
	if err != nil || budget.RoundsUsed != 3 || !budget.NeedsHuman || budget.Reason == "" {
		t.Fatalf("third changes-requested budget = %+v, err=%v", budget, err)
	}
	next := automaticReviewRun("round-changes-4", workerID, "change-head-4")
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: next.TargetSHA}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, next, 3, "global"); err != nil || admitted || reason != "automatic_review_round_limit_reached" {
		t.Fatalf("fourth automatic review admitted=%v reason=%q err=%v", admitted, reason, err)
	}
}

func TestAutomaticReviewFailuresAndStaleVerdictsDoNotConsumeRounds(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	workerID := seedRoundBudgetPR(t, s, "retry-worker", "retry-head")
	cancelled := automaticReviewRun("retry-cancelled", workerID, "retry-head")
	if _, admitted, _, err := s.TryInsertAutomaticReviewRun(ctx, cancelled, 1, "global"); err != nil || !admitted {
		t.Fatalf("admit cancelled attempt: admitted=%v err=%v", admitted, err)
	}
	if count, err := s.CancelRunningReviewRunsBySession(ctx, workerID, "interrupted by owner"); err != nil || count != 1 {
		t.Fatalf("cancel automatic attempt: count=%d err=%v", count, err)
	}
	budget, err := s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "retry-head", 1, "global")
	if err != nil || budget.RoundsUsed != 0 {
		t.Fatalf("cancelled attempt consumed a round: budget=%+v err=%v", budget, err)
	}

	failed := automaticReviewRun("retry-failed", workerID, "retry-head")
	if _, admitted, _, err := s.TryInsertAutomaticReviewRun(ctx, failed, 1, "global"); err != nil || !admitted {
		t.Fatalf("admit failed attempt: admitted=%v err=%v", admitted, err)
	}
	if _, err := s.UpdateReviewRunResult(ctx, failed.ID, domain.ReviewRunFailed, domain.VerdictNone, "temporary provider failure", "", false); err != nil {
		t.Fatal(err)
	}
	budget, err = s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "retry-head", 1, "global")
	if err != nil || budget.RoundsUsed != 0 {
		t.Fatalf("failed attempt consumed a round: budget=%+v err=%v", budget, err)
	}

	stale := automaticReviewRun("retry-stale", workerID, "retry-head")
	if _, admitted, _, err := s.TryInsertAutomaticReviewRun(ctx, stale, 1, "global"); err != nil || !admitted {
		t.Fatalf("admit stale attempt: admitted=%v err=%v", admitted, err)
	}
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: "new-head"}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	completeAutomaticReview(t, s, stale.ID, domain.VerdictChangesRequested)
	budget, err = s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "new-head", 1, "global")
	if err != nil || budget.RoundsUsed != 0 {
		t.Fatalf("stale verdict consumed a round: budget=%+v err=%v", budget, err)
	}
	failover := automaticReviewRun("retry-model-failover", workerID, "new-head")
	failover.Harness = domain.ReviewerClaudeCode
	if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, failover, 1, "global"); err != nil || !admitted {
		t.Fatalf("admit failover after interrupted/stale execution: admitted=%v reason=%q err=%v", admitted, reason, err)
	}
	completeAutomaticReview(t, s, failover.ID, domain.VerdictApproved)
	budget, err = s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, "new-head", 1, "global")
	if err != nil || budget.RoundsUsed != 1 {
		t.Fatalf("accepted failover verdict budget = %+v err=%v; want one round", budget, err)
	}
	duplicate := automaticReviewRun("retry-duplicate", workerID, "new-head")
	if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, duplicate, 1, "global"); err != nil || admitted || reason != "already_reviewed_same_head" {
		t.Fatalf("duplicate current-head admission = admitted:%v reason:%q err:%v", admitted, reason, err)
	}
}

func TestAutomaticReviewConcurrentAdmissionReservesOneRun(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	workerID := seedRoundBudgetPR(t, s, "race-worker", "race-head")
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	errs := make(chan error, 2)
	for _, id := range []string{"race-a", "race-b"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, admitted, _, err := s.TryInsertAutomaticReviewRun(ctx, automaticReviewRun(id, workerID, "race-head"), 3, "global")
			results <- admitted
			errs <- err
		}(id)
	}
	wg.Wait()
	close(results)
	close(errs)
	admittedCount := 0
	for admitted := range results {
		if admitted {
			admittedCount++
		}
	}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if admittedCount != 1 {
		t.Fatalf("automatic review admissions = %d, want exactly one", admittedCount)
	}
}

func TestAutomaticReviewConfiguredLimitsOneAndFive(t *testing.T) {
	for _, limit := range []int{1, 5} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			s := newTestStore(t)
			ctx := context.Background()
			workerID := seedRoundBudgetPR(t, s, domain.SessionID(fmt.Sprintf("configured-%d", limit)), "configured-head-0")
			for n := 1; n <= limit; n++ {
				head := fmt.Sprintf("configured-head-%d", n)
				if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
					t.Fatal(err)
				}
				run := automaticReviewRun(fmt.Sprintf("configured-%d-round-%d", limit, n), workerID, head)
				if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, run, limit, "global"); err != nil || !admitted {
					t.Fatalf("admit round %d/%d: admitted=%v reason=%q err=%v", n, limit, admitted, reason, err)
				}
				completeAutomaticReview(t, s, run.ID, domain.VerdictApproved)
			}
			budget, err := s.GetAutoReviewRoundBudget(ctx, roundBudgetPR, fmt.Sprintf("configured-head-%d", limit), limit, "global")
			if err != nil || budget.RoundsUsed != limit || budget.EffectiveLimit != limit {
				t.Fatalf("configured budget = %+v, err=%v; want %d/%d", budget, err, limit, limit)
			}
			head := fmt.Sprintf("configured-head-%d", limit+1)
			if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
				t.Fatal(err)
			}
			if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, automaticReviewRun(fmt.Sprintf("configured-%d-over", limit), workerID, head), limit, "global"); err != nil || admitted || reason != "automatic_review_round_limit_reached" {
				t.Fatalf("over-limit admission = admitted:%v reason:%q err:%v", admitted, reason, err)
			}
		})
	}
}

func TestOwnerRoundLimitOverrideIsAuditedAndResumesExhaustedPR(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	workerID := seedRoundBudgetPR(t, s, "override-worker", "head-1")
	for n := 1; n <= 3; n++ {
		head := "override-head-" + string(rune('0'+n))
		if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		run := automaticReviewRun("override-round-"+string(rune('0'+n)), workerID, head)
		if _, admitted, _, err := s.TryInsertAutomaticReviewRun(ctx, run, 3, "global"); err != nil || !admitted {
			t.Fatalf("admit round %d: admitted=%v err=%v", n, admitted, err)
		}
		completeAutomaticReview(t, s, run.ID, domain.VerdictChangesRequested)
	}
	newLimit := 4
	budget, err := s.SetPRReviewRoundLimit(ctx, roundBudgetPR, &newLimit, 3, "global", "Owner approved one additional review cycle", time.Now().UTC())
	if err != nil || budget.RoundsUsed != 3 || budget.EffectiveLimit != 4 || budget.Exhausted || budget.LatestAuthorizationReason == "" {
		t.Fatalf("authorized budget = %+v, err=%v", budget, err)
	}
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: workerID, Number: 41, HeadSHA: "override-head-4"}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	extra := automaticReviewRun("override-round-4", workerID, "override-head-4")
	if _, admitted, reason, err := s.TryInsertAutomaticReviewRun(ctx, extra, 3, "global"); err != nil || !admitted {
		t.Fatalf("authorized round admission: admitted=%v reason=%q err=%v", admitted, reason, err)
	}
}

func seedRoundBudgetPR(t *testing.T, s *sqlite.Store, sessionID domain.SessionID, head string) domain.SessionID {
	t.Helper()
	ctx := context.Background()
	seedProject(t, s, string(sessionID))
	record := sampleRecord(string(sessionID))
	session, err := s.CreateSession(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertReview(ctx, domain.Review{ID: "review-" + string(session.ID), SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: roundBudgetPR, SessionID: session.ID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	return session.ID
}

func automaticReviewRun(id string, sessionID domain.SessionID, head string) domain.ReviewRun {
	return domain.ReviewRun{ID: id, ReviewID: "review-" + string(sessionID), SessionID: sessionID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, PRURL: roundBudgetPR,
		TargetSHA: head, Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: time.Now().UTC()}
}

func completeAutomaticReview(t *testing.T, s *sqlite.Store, id string, verdict domain.ReviewVerdict) {
	t.Helper()
	ctx := context.Background()
	updated, err := s.UpdateReviewRunOutcome(ctx, id, domain.ReviewRunComplete, verdict, "finding", "",
		domain.GithubReviewStateNotPosted, "", "", "", "", false)
	if err != nil || !updated {
		t.Fatalf("complete automatic review %s: updated=%v err=%v", id, updated, err)
	}
}
