package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestCreateReviewConversationClaimsChatMode(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{
		ID: "rev-chat", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("upsert review: %v", err)
	}

	conversation, err := s.CreateReviewConversation(ctx, "conv-review", review.ID, rec.ProjectID, rec.ID, now)
	if err != nil {
		t.Fatalf("create reviewer conversation: %v", err)
	}
	if conversation.ReviewID != review.ID || conversation.SessionID != rec.ID {
		t.Fatalf("reviewer conversation = %+v", conversation)
	}

	got, ok, err := s.GetReviewByID(ctx, review.ID)
	if err != nil || !ok {
		t.Fatalf("get review after chat claim: ok=%v err=%v", ok, err)
	}
	if got.InterfaceMode != domain.ReviewerInterfaceChat {
		t.Fatalf("interface mode = %q, want chat", got.InterfaceMode)
	}

	// Engine refreshes omit the mode; they must not demote an established Chat
	// reviewer back to the legacy TUI surface.
	review.UpdatedAt = now.Add(time.Second)
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("refresh review: %v", err)
	}
	got, _, err = s.GetReviewByID(ctx, review.ID)
	if err != nil {
		t.Fatalf("get refreshed review: %v", err)
	}
	if got.InterfaceMode != domain.ReviewerInterfaceChat {
		t.Fatalf("refreshed interface mode = %q, want chat", got.InterfaceMode)
	}
	if claimed, err := s.ClaimReviewChatController(ctx, review.ID, "provider-1", "generation-1", now.Add(2*time.Second)); err != nil || !claimed {
		t.Fatalf("claim reviewer controller: claimed=%v err=%v", claimed, err)
	}
}

func TestManualReviewRunPersistsImmutableEvidencePlan(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	workerID := seedRoundBudgetPR(t, s, "manual-evidence-worker", "manual-evidence-head")
	now := time.Now().UTC().Truncate(time.Second)
	run := domain.ReviewRun{
		ID: "manual-evidence-run", ReviewID: "review-" + string(workerID), SessionID: workerID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual,
		PRURL: roundBudgetPR, TargetSHA: "manual-evidence-head", Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, CreatedAt: now,
	}
	plan := &domain.ReviewEvidencePlan{
		Version: 1, RunID: run.ID, RunPRURL: run.PRURL, PRURL: run.PRURL,
		Provider: "github", Host: "github.com", Repository: "acme/repo", PRNumber: 41,
		HeadRepository: "contributor/repo", WorkspaceRepositoryPath: "modules/repo",
		BaseSHA: "base-commit", MergeBaseSHA: "merge-base-commit", TargetSHA: run.TargetSHA,
		TargetTreeSHA: "target-tree", ArchiveSHA256: "archive-hash", SnapshotSHA256: "snapshot-hash",
		PatchSHA256: "patch-hash", EvidenceID: "content-addressed-evidence",
	}
	run.ReviewPlan = &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFullFallback,
		BaseSHA: plan.BaseSHA, MergeBaseSHA: plan.MergeBaseSHA, TargetSHA: plan.TargetSHA,
		PolicyHash: "policy-1", FallbackReason: "baseline_unavailable", CoverageOutcome: domain.ReviewPlanCoveragePending}
	run.EvidencePlan = plan
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("insert manual review run: %v", err)
	}
	stored, ok, err := s.GetReviewRun(ctx, run.ID)
	if err != nil || !ok || stored.EvidencePlan == nil || *stored.EvidencePlan != *plan {
		t.Fatalf("stored evidence plan = %+v found=%v err=%v; want %+v", stored.EvidencePlan, ok, err, plan)
	}
	if stored.ReviewPlan == nil || *stored.ReviewPlan != *run.ReviewPlan {
		t.Fatalf("stored review plan = %+v; want %+v", stored.ReviewPlan, run.ReviewPlan)
	}
	if updated, err := s.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, "provider failure", "", false); err != nil || !updated {
		t.Fatalf("fail planned review: updated=%v err=%v", updated, err)
	}
	stored, ok, err = s.GetReviewRun(ctx, run.ID)
	if err != nil || !ok || stored.ReviewPlan == nil || stored.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageFailed {
		t.Fatalf("failed review plan outcome = %+v ok=%v err=%v", stored.ReviewPlan, ok, err)
	}
}

func TestIncrementalReviewPlanSurvivesStoreReloadAndOutcomeUpdate(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	workerID := seedRoundBudgetPR(t, s, "incremental-evidence-worker", "incremental-evidence-head")
	now := time.Now().UTC().Truncate(time.Second)
	run := domain.ReviewRun{
		ID: "incremental-evidence-run", ReviewID: "review-" + string(workerID), SessionID: workerID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual,
		PRURL: roundBudgetPR, TargetSHA: "incremental-evidence-head", Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, CreatedAt: now,
	}
	evidence := &domain.ReviewEvidencePlan{
		Version: 1, RunID: run.ID, RunPRURL: run.PRURL, PRURL: run.PRURL,
		Provider: "github", Host: "github.com", Repository: "acme/repo", PRNumber: 41,
		HeadRepository: "contributor/repo", WorkspaceRepositoryPath: "modules/repo",
		BaseSHA: "base-commit", MergeBaseSHA: "merge-base-commit", TargetSHA: run.TargetSHA,
		TargetTreeSHA: "target-tree", ArchiveSHA256: "archive-hash", SnapshotSHA256: "snapshot-hash",
		PatchSHA256: "patch-hash", EvidenceID: "incremental-current-evidence",
	}
	impact := domain.ReviewImpactPlan{
		Version: 1, Algorithm: "go-impact-v1", BaselineRunID: "covered-run", BaselineEvidenceID: "covered-evidence",
		BaselineSHA: "covered-head", TargetSHA: run.TargetSHA, CurrentEvidenceID: evidence.EvidenceID,
		ChangedPaths: []string{"pkg/changed.go"}, ChangedSymbols: []string{"Changed"},
		ImpactedPaths: []string{}, ContractPaths: []string{}, TestPaths: []string{}, InvariantPaths: []string{},
		SelectedPaths: []string{"pkg/changed.go"}, OutstandingFindingIDs: []string{}, RelevantResolvedIDs: []string{},
		SelectedFileCount: 1, SelectedBytes: 25,
		DeltaPatchSHA256: "sha256:" + strings.Repeat("a", 64), ScopeDigest: "sha256:" + strings.Repeat("b", 64),
	}
	impact.Digest, _ = domain.ReviewImpactPlanDigest(impact)
	run.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeIncremental, BaselineRunID: impact.BaselineRunID,
		BaselineSHA: impact.BaselineSHA, BaseSHA: evidence.BaseSHA, MergeBaseSHA: evidence.MergeBaseSHA,
		TargetSHA: evidence.TargetSHA, PolicyHash: "policy-1", CoverageOutcome: domain.ReviewPlanCoveragePending, Impact: &impact,
	}
	run.EvidencePlan = evidence
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("insert incremental review run: %v", err)
	}
	stored, ok, err := s.GetReviewRun(ctx, run.ID)
	if err != nil || !ok || stored.ReviewPlan == nil || stored.ReviewPlan.Impact == nil ||
		stored.ReviewPlan.Impact.Digest != impact.Digest || !domain.ValidReviewImpactPlan(*stored.ReviewPlan.Impact) {
		t.Fatalf("stored impact plan = %+v found=%v err=%v", stored.ReviewPlan, ok, err)
	}
	if updated, err := s.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, "provider failure", "", false); err != nil || !updated {
		t.Fatalf("fail incremental review: updated=%v err=%v", updated, err)
	}
	stored, ok, err = s.GetReviewRun(ctx, run.ID)
	if err != nil || !ok || stored.ReviewPlan == nil || stored.ReviewPlan.Impact == nil ||
		stored.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageFailed || stored.ReviewPlan.Impact.Digest != impact.Digest {
		t.Fatalf("failed incremental plan changed identity: plan=%+v found=%v err=%v", stored.ReviewPlan, ok, err)
	}
}

func TestStrictReviewAssessmentIsRunBoundAndIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	workerID := seedRoundBudgetPR(t, s, "strict-assessment-worker", "strict-assessment-head")
	now := time.Now().UTC().Truncate(time.Second)
	targetSHA := strings.Repeat("a", 40)
	planDigest := reviewcontract.TextDigest("strict-assessment-plan")
	run := domain.ReviewRun{
		ID: "strict-assessment-run", ReviewID: "review-" + string(workerID), SessionID: workerID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual,
		PRURL: roundBudgetPR, TargetSHA: targetSHA, Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, CreatedAt: now, StrictPlanDigest: planDigest,
		EvidencePlan: &domain.ReviewEvidencePlan{
			Version: 1, RunID: "strict-assessment-run", RunPRURL: roundBudgetPR, PRURL: roundBudgetPR,
			Provider: "github", Host: "github.com", Repository: "acme/repo", PRNumber: 41,
			HeadRepository: "contributor/repo", WorkspaceRepositoryPath: "modules/repo",
			BaseSHA: "base-commit", MergeBaseSHA: "merge-base-commit", TargetSHA: targetSHA,
			TargetTreeSHA: "target-tree", ArchiveSHA256: "archive-hash", SnapshotSHA256: "snapshot-hash",
			PatchSHA256: "patch-hash", EvidenceID: "strict-assessment-evidence",
		},
	}
	run.AssessmentAuthority = &reviewcontract.RunAuthority{
		Mode: reviewcontract.RunModeStrict, RunID: run.ID, TargetSHA: targetSHA, PlanDigest: planDigest,
	}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("insert strict review run: %v", err)
	}
	candidate := []byte(`{"version":1,"runId":"strict-assessment-run"}`)
	if stored, err := s.RecordReviewRunAssessment(ctx, run.ID, candidate); err != nil || !stored {
		t.Fatalf("record assessment: stored=%v err=%v", stored, err)
	}
	if stored, err := s.RecordReviewRunAssessment(ctx, run.ID, candidate); err != nil || !stored {
		t.Fatalf("repeat identical assessment: stored=%v err=%v", stored, err)
	}
	if stored, err := s.RecordReviewRunAssessment(ctx, run.ID, []byte(`{"version":1,"runId":"replacement"}`)); err != nil || stored {
		t.Fatalf("replace accepted assessment: stored=%v err=%v; want conflict", stored, err)
	}
	got, found, err := s.GetReviewRunAssessment(ctx, run.ID)
	if err != nil || !found || string(got) != string(candidate) {
		t.Fatalf("get assessment: found=%v value=%s err=%v", found, got, err)
	}
	storedRun, found, err := s.GetReviewRun(ctx, run.ID)
	if err != nil || !found || storedRun.Status != domain.ReviewRunRunning || storedRun.Verdict != domain.VerdictNone || storedRun.AssessmentAuthority == nil {
		t.Fatalf("assessment changed authoritative run state: found=%v run=%+v err=%v", found, storedRun, err)
	}
}

func TestRestoreReviewLaunchStateRecoversIdentifiersClearedForModeSwitch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "review-rollback")
	session, err := s.CreateSession(ctx, sampleRecord("review-rollback"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{ID: "review-rollback", SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, InterfaceMode: domain.ReviewerInterfaceChat,
		ReviewerHandleID: "review-chat:review-rollback", AgentSessionID: "provider-1",
		ReviewerLaunchID: "launch-1", ProviderConversationID: "provider-1", ControllerGeneration: "generation-1",
		ReviewerActivityState: domain.ActivityActive, CreatedAt: now, UpdatedAt: now}
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	if ok, err := s.SetReviewInterfaceMode(ctx, review.ID, domain.ReviewerInterfaceTUI, now.Add(time.Second)); err != nil || !ok {
		t.Fatalf("switch to terminal: ok=%v err=%v", ok, err)
	}
	if ok, err := s.RestoreReviewLaunchState(ctx, review, now.Add(2*time.Second)); err != nil || !ok {
		t.Fatalf("restore previous launch: ok=%v err=%v", ok, err)
	}
	got, ok, err := s.GetReviewByID(ctx, review.ID)
	if err != nil || !ok {
		t.Fatalf("get restored review: ok=%v err=%v", ok, err)
	}
	if got.InterfaceMode != review.InterfaceMode || got.ReviewerHandleID != review.ReviewerHandleID || got.AgentSessionID != review.AgentSessionID || got.ProviderConversationID != review.ProviderConversationID || got.ControllerGeneration != review.ControllerGeneration || got.ReviewerLaunchID != review.ReviewerLaunchID {
		t.Fatalf("restored launch = %+v, want %+v", got, review)
	}
	recoverable, err := s.ListRecoverableChatReviews(ctx)
	if err != nil || len(recoverable) != 1 || recoverable[0].ID != review.ID {
		t.Fatalf("recoverable chats = %+v, err=%v", recoverable, err)
	}
}

func TestCreateAndActivateReviewConversationBranchClaimsReview(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "review-branch")
	session, err := s.CreateSession(ctx, sampleRecord("review-branch"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{ID: "review-branch", SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now}
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	conversation, err := s.CreateReviewConversation(ctx, "review-branch-conversation", review.ID, session.ProjectID, session.ID, now)
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	branch := domain.ConversationBranch{
		ID: "fresh-review-branch", ConversationID: conversation.ID, SessionID: session.ID,
		ParentBranchID: conversation.ActiveBranchID, ProviderConversationID: "fresh-provider",
		ProviderScopeID: "fresh-review-branch", ProviderIDsScoped: true, CreatedAt: now,
	}
	if err := s.CreateAndActivateReviewConversationBranch(ctx, review.ID, branch, "review-generation", now.Add(time.Second)); err != nil {
		t.Fatalf("activate review branch: %v", err)
	}
	got, ok, err := s.GetReviewByID(ctx, review.ID)
	if err != nil || !ok || got.ProviderConversationID != "fresh-provider" || got.ControllerGeneration != "review-generation" {
		t.Fatalf("review controller = %+v, ok=%v err=%v", got, ok, err)
	}
	active, err := s.ConversationBranch(ctx, conversation.ID, branch.ID)
	if err != nil || active.ProviderConversationID != "fresh-provider" {
		t.Fatalf("active branch = %+v, err=%v", active, err)
	}
}

func TestReviewProviderEventsUseReviewControllerFence(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "review-events")
	session, err := s.CreateSession(ctx, sampleRecord("review-events"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{ID: "review-events", SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now}
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	conversation, err := s.CreateReviewConversation(ctx, "review-events-conversation", review.ID, session.ProjectID, session.ID, now)
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if claimed, err := s.ClaimReviewChatController(ctx, review.ID, "provider-1", "review-generation", now); err != nil || !claimed {
		t.Fatalf("claim reviewer controller: claimed=%v err=%v", claimed, err)
	}
	projected := 0
	project := func(context.Context) error { projected++; return nil }
	applied, err := s.ProjectReviewProviderEvent(ctx, conversation.ID, session.ID, review.ID,
		"review-generation", "event-1", "message.delta", `{}`, now, project)
	if err != nil || !applied || projected != 1 {
		t.Fatalf("review event: applied=%v projected=%d err=%v", applied, projected, err)
	}
	applied, err = s.ProjectReviewProviderEvent(ctx, conversation.ID, session.ID, review.ID,
		"stale-generation", "event-2", "message.delta", `{}`, now, project)
	if err != nil || applied || projected != 1 {
		t.Fatalf("stale review event: applied=%v projected=%d err=%v", applied, projected, err)
	}
	events, err := s.ProviderEventsSince(ctx, conversation.ID, 0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("review event archive = %+v, err=%v", events, err)
	}
	if events[0].BranchID != conversation.ActiveBranchID {
		t.Fatalf("review event archived on branch %q, want the reviewer conversation's %q",
			events[0].BranchID, conversation.ActiveBranchID)
	}
}

func TestCleanupOwnedReviewControllerWorkSettlesItsTurn(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "review-cleanup")
	session, err := s.CreateSession(ctx, sampleRecord("review-cleanup"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{
		ID: "review-cleanup", SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	conversation, err := s.CreateReviewConversation(ctx, "review-cleanup-conversation", review.ID, session.ProjectID, session.ID, now)
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if claimed, err := s.ClaimReviewChatController(ctx, review.ID, "provider-1", "review-generation", now); err != nil || !claimed {
		t.Fatalf("claim reviewer controller: claimed=%v err=%v", claimed, err)
	}
	if ok, err := s.SetReviewInterfaceMode(ctx, review.ID, domain.ReviewerInterfaceTUI, now.Add(time.Second)); err != nil || !ok {
		t.Fatalf("switch reviewer to terminal: ok=%v err=%v", ok, err)
	}
	switched, ok, err := s.GetReviewByID(ctx, review.ID)
	if err != nil || !ok || switched.ControllerGeneration != "review-generation" {
		t.Fatalf("switch cleared the old controller fence: review=%+v ok=%v err=%v", switched, ok, err)
	}
	created, err := s.AppendReviewUserMessage(ctx, conversation.ID, session.ID, review.ID, "review-generation", domain.ConversationMessage{
		ID: "review-message", Text: "Review the change", Origin: domain.MessageOriginHuman,
	}, "review-turn", now)
	if err != nil || !created {
		t.Fatalf("append review message: created=%v err=%v", created, err)
	}
	if err := s.BindTurnToProvider(ctx, "review-turn", "provider-turn", now); err != nil {
		t.Fatalf("bind turn: %v", err)
	}
	if err := s.UpsertActivity(ctx, conversation.ID, "provider-turn", domain.ConversationActivity{
		ID: "review-approval", Kind: domain.ActivityKindApproval, Status: domain.ActivityStatusPending,
		Summary: "Approve", RequestID: "request-1", ProviderItemID: "item-1",
	}, now); err != nil {
		t.Fatalf("upsert approval: %v", err)
	}

	owned, err := s.CleanupOwnedReviewControllerWork(ctx, review.ID, conversation.ID, "stale-generation", now.Add(time.Minute))
	if err != nil || owned {
		t.Fatalf("stale cleanup: owned=%v err=%v", owned, err)
	}
	owned, err = s.CleanupOwnedReviewControllerWork(ctx, review.ID, conversation.ID, "review-generation", now.Add(2*time.Minute))
	if err != nil || !owned {
		t.Fatalf("owned cleanup: owned=%v err=%v", owned, err)
	}
	snapshot, err := s.LoadConversationSnapshot(ctx, conversation.ID)
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != domain.TurnStateFailed {
		t.Fatalf("reviewer turns = %+v, want one failed turn", snapshot.Turns)
	}
	if len(snapshot.Activities) != 1 || snapshot.Activities[0].Status != domain.ActivityStatusFailed {
		t.Fatalf("reviewer activities = %+v, want one failed approval", snapshot.Activities)
	}
}

func TestInsertReviewRunDuplicatePRSHAMapsToSentinel(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	run := domain.ReviewRun{
		ID: "run-1", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://example/pr/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	// A second run for the same (session_id, pr_url, target_sha, harness) hits the
	// partial unique index (migration 0041) and must surface as the sentinel so
	// the engine can fall back to the existing run.
	dup := run
	dup.ID = "run-2"
	if err := s.InsertReviewRun(ctx, dup); !errors.Is(err, domain.ErrDuplicateReviewRun) {
		t.Fatalf("duplicate insert err = %v, want ErrDuplicateReviewRun", err)
	}

	otherPR := run
	otherPR.ID = "run-other-pr"
	otherPR.PRURL = "https://example/pr/2"
	if err := s.InsertReviewRun(ctx, otherPR); err != nil {
		t.Fatalf("same sha on different PR should insert: %v", err)
	}

	if ok, err := s.UpdateReviewRunResult(ctx, "run-1", domain.ReviewRunFailed, domain.VerdictNone, "claude: not found", "", true); err != nil {
		t.Fatalf("mark failed: %v", err)
	} else if !ok {
		t.Fatal("mark failed: got ok=false")
	}
	if err := s.InsertReviewRun(ctx, dup); err != nil {
		t.Fatalf("retry after failed insert: %v", err)
	}

	// An empty target_sha is excluded from the index, so two are allowed.
	for _, id := range []string{"run-empty-1", "run-empty-2"} {
		r := run
		r.ID, r.TargetSHA = id, ""
		if err := s.InsertReviewRun(ctx, r); err != nil {
			t.Fatalf("empty-sha insert %s: %v", id, err)
		}
	}
}

// Harness is part of the idempotency key, so a different reviewer on the same
// commit is a second opinion rather than a duplicate. Without this the reviewer
// picker is inert on an already-reviewed commit.
func TestInsertReviewRunAllowsADifferentHarnessForTheSameCommit(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	first := domain.ReviewRun{
		ID: "run-1", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://example/pr/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}
	if err := s.InsertReviewRun(ctx, first); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	other := first
	other.ID = "run-other-harness"
	other.Harness = domain.ReviewerCodex
	if err := s.InsertReviewRun(ctx, other); err != nil {
		t.Fatalf("a different harness on the same commit should insert: %v", err)
	}

	// ...but the same harness twice is still a duplicate.
	same := first
	same.ID = "run-same-harness"
	if err := s.InsertReviewRun(ctx, same); !errors.Is(err, domain.ErrDuplicateReviewRun) {
		t.Fatalf("same harness duplicate err = %v, want ErrDuplicateReviewRun", err)
	}
}

func TestInsertReviewRunAllowsRerunAfterChangesRequested(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	run := domain.ReviewRun{
		ID: "run-1", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://example/pr/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if ok, err := s.UpdateReviewRunResult(ctx, "run-1", domain.ReviewRunComplete, domain.VerdictChangesRequested, "please fix", "rev-1", true); err != nil {
		t.Fatalf("mark changes requested: %v", err)
	} else if !ok {
		t.Fatal("mark changes requested: got ok=false")
	}

	rerun := run
	rerun.ID = "run-2"
	rerun.CreatedAt = now.Add(time.Second)
	if err := s.InsertReviewRun(ctx, rerun); err != nil {
		t.Fatalf("rerun after changes_requested insert: %v", err)
	}
}

func TestUpdateReviewRunOutcomePersistsNativeRequestFingerprint(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "native-review-fingerprint")
	rec, err := s.CreateSession(ctx, sampleRecord("native-review-fingerprint"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "review-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	if err := s.InsertReviewRun(ctx, domain.ReviewRun{
		ID: "run-1", ReviewID: "review-1", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://github.com/org/repo/pull/7", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert review run: %v", err)
	}
	const fingerprint = "d7e7cb8869cb4af379e593778a9c8f6f7e8a32c00e99b67ba6b21e8eb247009d"
	if ok, err := s.UpdateReviewRunOutcome(ctx, "run-1", domain.ReviewRunComplete, domain.VerdictApproved,
		"Looks good.", "review-456", domain.GithubReviewStateApproved, "reviewer-app[bot]",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", fingerprint, true); err != nil || !ok {
		t.Fatalf("update review outcome: ok=%v err=%v", ok, err)
	}
	got, ok, err := s.GetReviewRun(ctx, "run-1")
	if err != nil || !ok {
		t.Fatalf("get review run: ok=%v err=%v", ok, err)
	}
	if got.GithubReviewRequestFingerprint != fingerprint || got.GithubReviewState != domain.GithubReviewStateApproved {
		t.Fatalf("review outcome = %+v; want persisted native request fingerprint and state", got)
	}
}

func TestNativeReviewSubmissionClaimWinsAgainstTerminalTransitions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "native-review-claim")
	rec, err := s.CreateSession(ctx, sampleRecord("native-review-claim"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "review-claim", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	if err := s.InsertReviewRun(ctx, domain.ReviewRun{
		ID: "run-claimed", ReviewID: "review-claim", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://github.com/org/repo/pull/7", TargetSHA: "old-sha",
		Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert claimed run: %v", err)
	}
	const fingerprint = "d7e7cb8869cb4af379e593778a9c8f6f7e8a32c00e99b67ba6b21e8eb247009d"
	if claimed, err := s.ClaimReviewRunForNativeSubmission(ctx, "run-claimed", fingerprint); err != nil || !claimed {
		t.Fatalf("claim native submission: claimed=%v err=%v", claimed, err)
	}
	if claimed, err := s.ClaimReviewRunForNativeSubmission(ctx, "run-claimed", fingerprint); err != nil || !claimed {
		t.Fatalf("reclaim same native submission: claimed=%v err=%v; want idempotent recovery", claimed, err)
	}
	if n, err := s.SupersedeStaleRunningReviewRuns(ctx, rec.ID, "https://github.com/org/repo/pull/7", "new-sha", "superseded"); err != nil || n != 0 {
		t.Fatalf("supersede claimed run: updated=%d err=%v; want claim to prevent superseding", n, err)
	}
	if n, err := s.CancelRunningReviewRunsBySession(ctx, rec.ID, "cancelled"); err != nil || n != 0 {
		t.Fatalf("cancel claimed run by session: updated=%d err=%v; want claim to prevent cancellation", n, err)
	}
	if n, err := s.CancelRunningReviewRunsBySessionAndHarness(ctx, rec.ID, domain.ReviewerClaudeCode, "cancelled"); err != nil || n != 0 {
		t.Fatalf("cancel claimed run by harness: updated=%d err=%v; want claim to prevent cancellation", n, err)
	}
	if updated, err := s.UpdateReviewRunResult(ctx, "run-claimed", domain.ReviewRunFailed, domain.VerdictNone, "failed", "", true); err != nil || updated {
		t.Fatalf("fail claimed run: updated=%v err=%v; want claim to prevent terminal failure", updated, err)
	}
	got, ok, err := s.GetReviewRun(ctx, "run-claimed")
	if err != nil || !ok {
		t.Fatalf("get claimed run: ok=%v err=%v", ok, err)
	}
	if got.Status != domain.ReviewRunRunning || got.GithubReviewRequestFingerprint != fingerprint {
		t.Fatalf("claimed run = %+v; want running with durable request fingerprint", got)
	}
	if updated, err := s.UpdateReviewRunOutcome(ctx, "run-claimed", domain.ReviewRunComplete, domain.VerdictApproved,
		"Looks good.", "review-456", domain.GithubReviewStateApproved, "reviewer-app[bot]", "old-sha", "", fingerprint, true); err != nil || !updated {
		t.Fatalf("complete claimed run: updated=%v err=%v", updated, err)
	}
}

func TestCancellationWinningBeforeNativeReviewClaimPreventsClaim(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "native-review-claim-cancel")
	rec, err := s.CreateSession(ctx, sampleRecord("native-review-claim-cancel"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "review-cancel", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	run := domain.ReviewRun{
		ID: "run-cancel-first", ReviewID: "review-cancel", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://github.com/org/repo/pull/8", TargetSHA: "head-sha",
		Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}
	run.EvidencePlan = storageReviewPlanEvidence(run)
	run.ReviewPlan = storageReviewPlan(run, domain.ReviewPlanModeFull, "", domain.ReviewPlanCoveragePending)
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("insert running run: %v", err)
	}
	if n, err := s.CancelRunningReviewRunsBySessionAndHarness(ctx, rec.ID, domain.ReviewerClaudeCode, "cancelled"); err != nil || n != 1 {
		t.Fatalf("cancel before claim: updated=%d err=%v", n, err)
	}
	const fingerprint = "d7e7cb8869cb4af379e593778a9c8f6f7e8a32c00e99b67ba6b21e8eb247009d"
	if claimed, err := s.ClaimReviewRunForNativeSubmission(ctx, "run-cancel-first", fingerprint); err != nil || claimed {
		t.Fatalf("claim cancelled run: claimed=%v err=%v; want provider submission refused", claimed, err)
	}
	got, ok, err := s.GetReviewRun(ctx, "run-cancel-first")
	if err != nil || !ok {
		t.Fatalf("get cancelled run: ok=%v err=%v", ok, err)
	}
	if got.Status != domain.ReviewRunCancelled || got.GithubReviewRequestFingerprint != "" || got.ReviewPlan == nil || got.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageCancelled {
		t.Fatalf("cancelled run = %+v; want no native submission claim", got)
	}
}

func TestSupersedeWinningBeforeNativeReviewClaimPreventsClaim(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "native-review-claim-supersede")
	rec, err := s.CreateSession(ctx, sampleRecord("native-review-claim-supersede"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "review-supersede", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	const prURL = "https://github.com/org/repo/pull/9"
	run := domain.ReviewRun{
		ID: "run-supersede-first", ReviewID: "review-supersede", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: prURL, TargetSHA: "old-sha", Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, CreatedAt: now,
	}
	run.EvidencePlan = storageReviewPlanEvidence(run)
	run.ReviewPlan = storageReviewPlan(run, domain.ReviewPlanModeFull, "", domain.ReviewPlanCoveragePending)
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("insert running run: %v", err)
	}
	if n, err := s.SupersedeStaleRunningReviewRuns(ctx, rec.ID, prURL, "new-sha", "superseded"); err != nil || n != 1 {
		t.Fatalf("supersede before claim: updated=%d err=%v", n, err)
	}
	const fingerprint = "d7e7cb8869cb4af379e593778a9c8f6f7e8a32c00e99b67ba6b21e8eb247009d"
	if claimed, err := s.ClaimReviewRunForNativeSubmission(ctx, "run-supersede-first", fingerprint); err != nil || claimed {
		t.Fatalf("claim superseded run: claimed=%v err=%v; want provider submission refused", claimed, err)
	}
	got, ok, err := s.GetReviewRun(ctx, "run-supersede-first")
	if err != nil || !ok {
		t.Fatalf("get superseded run: ok=%v err=%v", ok, err)
	}
	if got.Status != domain.ReviewRunFailed || got.GithubReviewRequestFingerprint != "" || got.ReviewPlan == nil || got.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageFailed {
		t.Fatalf("superseded run = %+v; want no native submission claim", got)
	}
}

func storageReviewPlanEvidence(run domain.ReviewRun) *domain.ReviewEvidencePlan {
	pr, _ := domain.ParseChangeRequestURL(run.PRURL)
	return &domain.ReviewEvidencePlan{Version: 1, RunID: run.ID, RunPRURL: run.PRURL, PRURL: run.PRURL,
		Provider: pr.Provider, Host: pr.Host, Repository: pr.Repository, HeadRepository: pr.Repository,
		WorkspaceRepositoryPath: ".", PRNumber: pr.Number, BaseSHA: "base-sha", MergeBaseSHA: "merge-base-sha",
		TargetSHA: run.TargetSHA, TargetTreeSHA: "target-tree", ArchiveSHA256: "archive-hash",
		SnapshotSHA256: "snapshot-hash", PatchSHA256: "patch-hash", EvidenceID: "evidence-" + run.ID}
}

func storageReviewPlan(run domain.ReviewRun, mode domain.ReviewPlanMode, fallback string, outcome domain.ReviewPlanCoverageOutcome) *domain.ReviewPlan {
	evidence := run.EvidencePlan
	return &domain.ReviewPlan{Version: 1, Mode: mode, BaseSHA: evidence.BaseSHA, MergeBaseSHA: evidence.MergeBaseSHA,
		TargetSHA: evidence.TargetSHA, PolicyHash: "policy-1", FallbackReason: fallback, CoverageOutcome: outcome}
}

func TestInsertReviewRunAllowsRerunAfterTerminalEmptyVerdict(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	run := domain.ReviewRun{
		ID: "run-1", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://example/pr/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictNone, CreatedAt: now,
	}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	rerun := run
	rerun.ID = "run-2"
	rerun.Status = domain.ReviewRunRunning
	rerun.CreatedAt = now.Add(time.Second)
	if err := s.InsertReviewRun(ctx, rerun); err != nil {
		t.Fatalf("rerun after terminal empty-verdict insert: %v", err)
	}
}

func TestReviewUpsertReusesRowAndRunRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	// First upsert creates the review row.
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, PRURL: "https://example/pr/1",
		ReviewerHandleID: "review-mer-1",
		CreatedAt:        now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	// A different harness gets its own row for the same worker session.
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-2", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerHarness("greptile"), PRURL: "https://example/pr/2",
		ReviewerHandleID: "review-mer-1b",
		ReviewerLaunchID: "launch-2",
		CreatedAt:        now, UpdatedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("upsert review (second harness): %v", err)
	}
	got, ok, err := s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerClaudeCode)
	if err != nil || !ok {
		t.Fatalf("get claude review: ok=%v err=%v", ok, err)
	}
	if got.ID != "rev-1" {
		t.Fatalf("claude review id = %q, want rev-1", got.ID)
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get greptile review: ok=%v err=%v", ok, err)
	}
	if got.ID != "rev-2" {
		t.Fatalf("greptile review id = %q, want rev-2", got.ID)
	}
	if got.Harness != domain.ReviewerHarness("greptile") || got.PRURL != "https://example/pr/2" || got.ReviewerHandleID != "review-mer-1b" {
		t.Fatalf("second harness fields: %+v", got)
	}
	// A same-harness upsert reuses that row and records the native session id.
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-3", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerHarness("greptile"), PRURL: "https://example/pr/2",
		ReviewerHandleID: "review-mer-1b",
		AgentSessionID:   "reviewer-native-1",
		CreatedAt:        now, UpdatedAt: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("upsert review (agent session): %v", err)
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get review after agent session update: ok=%v err=%v", ok, err)
	}
	if got.ID != "rev-2" {
		t.Fatalf("same-harness upsert changed row id = %q, want rev-2", got.ID)
	}
	if got.AgentSessionID != "reviewer-native-1" {
		t.Fatalf("agent session id = %q, want reviewer-native-1", got.AgentSessionID)
	}
	updated, err := s.UpdateReviewActivity(ctx, "rev-1", domain.ActivityIdle, "claude-native-1", "")
	if err != nil || !updated {
		t.Fatalf("update claude activity/native session: updated=%v err=%v", updated, err)
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerClaudeCode)
	if err != nil || !ok {
		t.Fatalf("get claude review after native update: ok=%v err=%v", ok, err)
	}
	if got.AgentSessionID != "claude-native-1" {
		t.Fatalf("claude agent session id = %q, want claude-native-1", got.AgentSessionID)
	}
	if got.ReviewerActivityState != domain.ActivityIdle {
		t.Fatalf("claude reviewer activity state = %q, want idle", got.ReviewerActivityState)
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get greptile review after claude update: ok=%v err=%v", ok, err)
	}
	if got.AgentSessionID != "reviewer-native-1" {
		t.Fatalf("greptile agent session id = %q, want reviewer-native-1", got.AgentSessionID)
	}
	if got.ReviewerLaunchID != "launch-2" {
		t.Fatalf("greptile reviewer launch id = %q, want launch-2", got.ReviewerLaunchID)
	}
	updated, err = s.UpdateReviewActivity(ctx, "rev-2", domain.ActivityIdle, "", "stale-launch")
	if err != nil {
		t.Fatalf("stale launch update: %v", err)
	}
	if updated {
		t.Fatal("stale launch update unexpectedly succeeded")
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get greptile review after stale launch update: ok=%v err=%v", ok, err)
	}
	if got.ReviewerActivityState != "" {
		t.Fatalf("stale launch update changed activity state = %q, want empty", got.ReviewerActivityState)
	}
	updated, err = s.UpdateReviewActivity(ctx, "rev-2", domain.ActivityBlocked, "legacy-native", "")
	if err != nil {
		t.Fatalf("empty launch update against claimed generation: %v", err)
	}
	if updated {
		t.Fatal("empty launch update unexpectedly succeeded against claimed generation")
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get greptile review after empty launch update: ok=%v err=%v", ok, err)
	}
	if got.ReviewerActivityState != "" || got.AgentSessionID != "reviewer-native-1" {
		t.Fatalf("empty launch update changed review = %+v", got)
	}
	updated, err = s.UpdateReviewActivity(ctx, "rev-2", domain.ActivityIdle, "", "launch-2")
	if err != nil || !updated {
		t.Fatalf("matching launch update: updated=%v err=%v", updated, err)
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get greptile review after matching launch update: ok=%v err=%v", ok, err)
	}
	if got.ReviewerActivityState != domain.ActivityIdle {
		t.Fatalf("matching launch update changed activity state = %q, want idle", got.ReviewerActivityState)
	}
	if err := s.ClearReviewerHandle(ctx, rec.ID); err != nil {
		t.Fatalf("clear reviewer handle: %v", err)
	}
	got, ok, err = s.GetReviewBySessionAndHarness(ctx, rec.ID, domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("get review after clear: ok=%v err=%v", ok, err)
	}
	if got.ReviewerHandleID != "" {
		t.Fatalf("reviewer handle after clear = %q, want empty", got.ReviewerHandleID)
	}

	// A run inserts running and updates to complete/changes_requested.
	if err := s.InsertReviewRun(ctx, domain.ReviewRun{
		ID: "run-1", ReviewID: got.ID, SessionID: rec.ID, BatchID: "batch-1", Harness: domain.ReviewerHarness("greptile"),
		PRURL: got.PRURL, TargetSHA: "sha1", Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if ok, err := s.UpdateReviewRunResult(ctx, "run-1", domain.ReviewRunComplete, domain.VerdictChangesRequested, "please fix", "rev-987", false); err != nil {
		t.Fatalf("update run: %v", err)
	} else if !ok {
		t.Fatal("update run: got ok=false")
	}

	gotRun, ok, err := s.GetReviewRun(ctx, "run-1")
	if err != nil || !ok {
		t.Fatalf("get run: ok=%v err=%v", ok, err)
	}
	if gotRun.ID != "run-1" || gotRun.SessionID != rec.ID || gotRun.BatchID != "batch-1" || gotRun.TargetSHA != "sha1" {
		t.Fatalf("get run = %+v", gotRun)
	}

	bySHA, ok, err := s.GetReviewRunBySessionPRAndSHA(ctx, rec.ID, got.PRURL, "sha1")
	if err != nil || !ok {
		t.Fatalf("by sha: ok=%v err=%v", ok, err)
	}
	if bySHA.Status != domain.ReviewRunComplete || bySHA.Verdict != domain.VerdictChangesRequested || bySHA.Body != "please fix" || bySHA.GithubReviewID != "rev-987" {
		t.Fatalf("run result not persisted: %+v", bySHA)
	}
	byHarness, ok, err := s.GetReviewRunBySessionPRSHAAndHarness(ctx, rec.ID, got.PRURL, "sha1", domain.ReviewerHarness("greptile"))
	if err != nil || !ok {
		t.Fatalf("by harness: ok=%v err=%v", ok, err)
	}
	if byHarness.ID != "run-1" {
		t.Fatalf("by harness = %+v, want run-1", byHarness)
	}
	if _, ok, _ := s.GetReviewRunBySessionPRSHAAndHarness(ctx, rec.ID, got.PRURL, "sha1", domain.ReviewerCodex); ok {
		t.Fatal("unexpected run for a different harness")
	}
	if _, ok, _ := s.GetReviewRunBySessionPRAndSHA(ctx, rec.ID, got.PRURL, "other"); ok {
		t.Fatal("unexpected run for a different sha")
	}

	runs, err := s.ListReviewRunsBySession(ctx, rec.ID)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "run-1" || runs[0].AutoInjectReview {
		t.Fatalf("list runs = %+v", runs)
	}
	batchRuns, err := s.ListReviewRunsByBatch(ctx, rec.ID, "batch-1")
	if err != nil {
		t.Fatalf("list batch runs: %v", err)
	}
	if len(batchRuns) != 1 || batchRuns[0].ID != "run-1" || batchRuns[0].BatchID != "batch-1" {
		t.Fatalf("batch runs = %+v", batchRuns)
	}

	if ok, err := s.UpdateReviewRunResult(ctx, "run-1", domain.ReviewRunComplete, domain.VerdictApproved, "again", "", true); err != nil {
		t.Fatalf("second update: %v", err)
	} else if ok {
		t.Fatal("second update completed an already-complete run")
	}
}

func TestCancelRunningReviewRunsBySession(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	for _, run := range []domain.ReviewRun{
		{ID: "run-1", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerCodex, PRURL: "https://example/pr/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, CreatedAt: now},
		{ID: "run-2", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerCodex, PRURL: "https://example/pr/2", TargetSHA: "sha2", Status: domain.ReviewRunRunning, CreatedAt: now.Add(time.Second)},
		{ID: "run-3", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerCodex, PRURL: "https://example/pr/3", TargetSHA: "sha3", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: now.Add(2 * time.Second)},
	} {
		if err := s.InsertReviewRun(ctx, run); err != nil {
			t.Fatalf("insert %s: %v", run.ID, err)
		}
	}
	running, err := s.ListRunningReviewRunsBySession(ctx, rec.ID)
	if err != nil {
		t.Fatalf("list running: %v", err)
	}
	if len(running) != 2 || running[0].ID != "run-2" || running[1].ID != "run-1" {
		t.Fatalf("running = %+v", running)
	}
	n, err := s.CancelRunningReviewRunsBySession(ctx, rec.ID, "cancelled by user")
	if err != nil {
		t.Fatalf("cancel running: %v", err)
	}
	if n != 2 {
		t.Fatalf("cancelled rows = %d, want 2", n)
	}
	runs, err := s.ListReviewRunsBySession(ctx, rec.ID)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	byID := map[string]domain.ReviewRun{}
	for _, run := range runs {
		byID[run.ID] = run
	}
	if byID["run-1"].Status != domain.ReviewRunCancelled || byID["run-2"].Status != domain.ReviewRunCancelled {
		t.Fatalf("running runs not cancelled: %+v", byID)
	}
	if byID["run-3"].Status != domain.ReviewRunComplete {
		t.Fatalf("complete run changed: %+v", byID["run-3"])
	}
}

func TestReviewGettersMissing(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, ok, err := s.GetReviewBySession(ctx, "mer-1"); err != nil || ok {
		t.Fatalf("missing review: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.GetReviewRunBySessionPRAndSHA(ctx, "mer-1", "pr1", "sha1"); err != nil || ok {
		t.Fatalf("missing run: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.GetReviewRun(ctx, "run-missing"); err != nil || ok {
		t.Fatalf("missing run by id: ok=%v err=%v", ok, err)
	}
}

func TestSettleReviewChatWorkClearsOrphanedEpoch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "review-cleanup")
	session, err := s.CreateSession(ctx, sampleRecord("review-cleanup"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	review := domain.Review{
		ID: "review-cleanup", SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.UpsertReview(ctx, review); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	conversation, err := s.CreateReviewConversation(ctx, "review-cleanup-conversation", review.ID, session.ProjectID, session.ID, now)
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if claimed, err := s.ClaimReviewChatController(ctx, review.ID, "provider-1", "review-generation", now); err != nil || !claimed {
		t.Fatalf("claim reviewer controller: claimed=%v err=%v", claimed, err)
	}
	created, err := s.AppendReviewUserMessage(ctx, conversation.ID, session.ID, review.ID, "review-generation", domain.ConversationMessage{
		ID: "review-message", Text: "Review the change", Origin: domain.MessageOriginHuman,
	}, "review-turn", now)
	if err != nil || !created {
		t.Fatalf("append review message: created=%v err=%v", created, err)
	}
	if err := s.BindTurnToProvider(ctx, "review-turn", "provider-turn", now); err != nil {
		t.Fatalf("bind turn: %v", err)
	}
	if err := s.UpsertActivity(ctx, conversation.ID, "provider-turn", domain.ConversationActivity{
		ID: "review-approval", Kind: domain.ActivityKindApproval, Status: domain.ActivityStatusPending,
		Summary: "Approve", RequestID: "request-1", ProviderItemID: "item-1",
	}, now); err != nil {
		t.Fatalf("upsert approval: %v", err)
	}

	if err := s.SettleReviewChatWork(ctx, review.ID, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetReviewByID(ctx, review.ID)
	if err != nil || !ok || got.ControllerGeneration != "" {
		t.Fatalf("old epoch remained: review=%+v err=%v", got, err)
	}
	snapshot, err := s.LoadConversationSnapshot(ctx, conversation.ID)
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != domain.TurnStateFailed {
		t.Fatalf("reviewer turns = %+v, want one failed turn", snapshot.Turns)
	}
	if len(snapshot.Activities) != 1 || snapshot.Activities[0].Status != domain.ActivityStatusFailed {
		t.Fatalf("reviewer activities = %+v, want one failed approval", snapshot.Activities)
	}
}

func TestReviewerChatCompletionSettlesOnlyItsUnsubmittedBatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state domain.TurnState
		stale bool
		human bool
	}{
		{name: "completed", state: domain.TurnStateCompleted},
		{name: "failed", state: domain.TurnStateFailed},
		{name: "interrupted", state: domain.TurnStateInterrupted},
		{name: "obsolete controller", state: domain.TurnStateCompleted, stale: true},
		{name: "human chat", state: domain.TurnStateCompleted, human: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := context.Background()
			seedProject(t, s, "batch-review")
			session, err := s.CreateSession(ctx, sampleRecord("batch-review"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			review := domain.Review{ID: "batch-review", SessionID: session.ID, ProjectID: session.ProjectID, Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now}
			if err := s.UpsertReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			conversation, err := s.CreateReviewConversation(ctx, "batch-conversation", review.ID, session.ProjectID, session.ID, now)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := s.ClaimReviewChatController(ctx, review.ID, "provider", "generation", now); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			for _, run := range []domain.ReviewRun{
				{ID: "missing", BatchID: "batch-1", Status: domain.ReviewRunRunning},
				{ID: "submitted", BatchID: "batch-1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, Body: "submitted result"},
				{ID: "next", BatchID: "batch-2", Status: domain.ReviewRunRunning},
			} {
				run.ReviewID, run.SessionID, run.Harness, run.CreatedAt = review.ID, session.ID, domain.ReviewerCodex, now
				if err := s.InsertReviewRun(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			origin := domain.MessageOriginDaemon
			if tc.human {
				origin = domain.MessageOriginHuman
			}
			if ok, err := s.AppendReviewUserMessage(ctx, conversation.ID, session.ID, review.ID, "generation", domain.ConversationMessage{ID: "batch-message", ClientMessageID: "review-batch:batch-1", Text: "Review this batch", Origin: origin}, "batch-turn", now); err != nil || !ok {
				t.Fatalf("append: %v %v", ok, err)
			}
			if err := s.BindTurnToProvider(ctx, "batch-turn", "provider-turn", now); err != nil {
				t.Fatal(err)
			}
			if tc.stale {
				if ok, err := s.ClaimReviewChatController(ctx, review.ID, "provider", "replacement-generation", now); err != nil || !ok {
					t.Fatalf("replacement: %v %v", ok, err)
				}
			}
			if err := s.SettleTurn(ctx, conversation.ID, "provider-turn", tc.state, "", now.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			missing, _, err := s.GetReviewRun(ctx, "missing")
			if err != nil {
				t.Fatal(err)
			}
			want := domain.ReviewRunFailed
			if tc.stale || tc.human {
				want = domain.ReviewRunRunning
			}
			if missing.Status != want {
				t.Fatalf("unsubmitted status = %s, want %s", missing.Status, want)
			}
			if want == domain.ReviewRunFailed && missing.Body != "reviewer Chat turn ended without submitting a result" {
				t.Fatalf("failure explanation = %q", missing.Body)
			}
			submitted, _, err := s.GetReviewRun(ctx, "submitted")
			if err != nil || submitted.Status != domain.ReviewRunComplete || submitted.Verdict != domain.VerdictApproved || submitted.Body != "submitted result" {
				t.Fatalf("submitted result changed: %+v %v", submitted, err)
			}
			next, _, err := s.GetReviewRun(ctx, "next")
			if err != nil || next.Status != domain.ReviewRunRunning {
				t.Fatalf("new batch changed: %+v %v", next, err)
			}
		})
	}
}

func TestInsertReviewRunAllowsRerunAfterApproval(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: rec.ID, ProjectID: rec.ProjectID,
		Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert review: %v", err)
	}
	run := domain.ReviewRun{
		ID: "run-1", ReviewID: "rev-1", SessionID: rec.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://example/pr/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now,
	}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if ok, err := s.UpdateReviewRunResult(ctx, "run-1", domain.ReviewRunComplete, domain.VerdictApproved, "approved", "rev-1", true); err != nil {
		t.Fatalf("mark approved: %v", err)
	} else if !ok {
		t.Fatal("mark approved: got ok=false")
	}

	rerun := run
	rerun.ID = "run-2"
	rerun.CreatedAt = now.Add(time.Second)
	if err := s.InsertReviewRun(ctx, rerun); err != nil {
		t.Fatalf("rerun after approval insert: %v", err)
	}

	duplicate := rerun
	duplicate.ID = "run-3"
	if err := s.InsertReviewRun(ctx, duplicate); !errors.Is(err, domain.ErrDuplicateReviewRun) {
		t.Fatalf("concurrent rerun = %v, want duplicate", err)
	}
	if ok, err := s.UpdateReviewRunResult(ctx, rerun.ID, domain.ReviewRunComplete, domain.VerdictApproved, "approved again", "rev-2", true); err != nil || !ok {
		t.Fatalf("finish rerun = %v, %v", ok, err)
	}
	runs, err := s.ListReviewRunsBySession(ctx, rec.ID)
	if err != nil || len(runs) != 2 || runs[0].Verdict != domain.VerdictApproved || runs[1].Verdict != domain.VerdictApproved {
		t.Fatalf("approval history = %+v, %v", runs, err)
	}
}

func TestReviewEvidenceCaptureStateLifecycleAndCurrentHeadMerge(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	prURL := "https://github.com/o/r/pull/10"
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{
		URL: prURL, SessionID: rec.ID, Number: 10, HeadSHA: "sha1", BaseSHA: "base1", UpdatedAt: now, ObservedAt: now,
	}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatalf("write PR observation: %v", err)
	}

	nextRetry := now.Add(30 * time.Second)
	saved, err := s.UpsertReviewEvidenceCaptureState(ctx, domain.ReviewEvidenceCaptureState{
		SessionID:      rec.ID,
		PRURL:          prURL,
		TargetSHA:      "sha1",
		BaseSHA:        "base1",
		Classification: domain.EvidenceCaptureTransient,
		ReasonCode:     "capture_error",
		Reason:         "transient git failure",
		Blocked:        false,
		LastFailedAt:   now,
		NextRetryAt:    &nextRetry,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("first UpsertReviewEvidenceCaptureState: %v", err)
	}
	if saved.AttemptCount != 1 || saved.Blocked {
		t.Fatalf("first upsert = %+v, want attempt=1 blocked=false", saved)
	}

	// Second transient failure on the same target/base increments attemptCount.
	saved, err = s.UpsertReviewEvidenceCaptureState(ctx, domain.ReviewEvidenceCaptureState{
		SessionID:      rec.ID,
		PRURL:          prURL,
		TargetSHA:      "sha1",
		BaseSHA:        "base1",
		Classification: domain.EvidenceCaptureTransient,
		ReasonCode:     "capture_error",
		Reason:         "transient git failure",
		LastFailedAt:   now.Add(30 * time.Second),
		UpdatedAt:      now.Add(30 * time.Second),
	})
	if err != nil {
		t.Fatalf("second transient UpsertReviewEvidenceCaptureState: %v", err)
	}
	if saved.AttemptCount != 2 || saved.Blocked || saved.NextRetryAt == nil {
		t.Fatalf("second transient upsert = %+v, want attempt=2 blocked=false non-nil nextRetryAt", saved)
	}

	// Deterministic failure blocks immediately with nextRetryAt cleared.
	saved, err = s.UpsertReviewEvidenceCaptureState(ctx, domain.ReviewEvidenceCaptureState{
		SessionID:      rec.ID,
		PRURL:          prURL,
		TargetSHA:      "sha1",
		BaseSHA:        "base1",
		Classification: domain.EvidenceCaptureDeterministic,
		ReasonCode:     "gitlink_changed",
		Reason:         "git submodule changed",
		LastFailedAt:   now.Add(time.Minute),
		UpdatedAt:      now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("deterministic UpsertReviewEvidenceCaptureState: %v", err)
	}
	if saved.AttemptCount != 1 || !saved.Blocked || saved.NextRetryAt != nil {
		t.Fatalf("deterministic upsert = %+v, want attempt=1 blocked=true nextRetryAt=nil", saved)
	}

	// ListCurrentHeadReviewRunsForSession & batched sibling synthesize EvidenceCaptureFailed/Blocked for matching head.
	perSession, err := s.ListCurrentHeadReviewRunsForSession(ctx, rec.ID)
	if err != nil {
		t.Fatalf("ListCurrentHeadReviewRunsForSession: %v", err)
	}
	if len(perSession) != 1 || !perSession[0].EvidenceCaptureFailed || !perSession[0].EvidenceCaptureBlocked || perSession[0].PRURL != prURL {
		t.Fatalf("current head runs = %+v, want synthesized blocked capture state", perSession)
	}
	batched, err := s.ListCurrentHeadReviewRunsForSessions(ctx, []domain.SessionID{rec.ID})
	if err != nil {
		t.Fatalf("ListCurrentHeadReviewRunsForSessions: %v", err)
	}
	if got := batched[rec.ID]; len(got) != 1 || !got[0].EvidenceCaptureFailed || !got[0].EvidenceCaptureBlocked {
		t.Fatalf("batched current head runs = %+v", got)
	}

	// Moving PR HeadSHA invalidates the stale capture state for current head derivation.
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{
		URL: prURL, SessionID: rec.ID, Number: 10, HeadSHA: "sha2", BaseSHA: "base1", UpdatedAt: now, ObservedAt: now,
	}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatalf("advance PR head: %v", err)
	}
	perSession, err = s.ListCurrentHeadReviewRunsForSession(ctx, rec.ID)
	if err != nil || len(perSession) != 0 {
		t.Fatalf("stale sha1 capture state leaked onto sha2: %+v err=%v", perSession, err)
	}

	if err := s.ClearReviewEvidenceCaptureState(ctx, rec.ID, prURL); err != nil {
		t.Fatalf("ClearReviewEvidenceCaptureState: %v", err)
	}
	states, err := s.ListReviewEvidenceCaptureStatesBySession(ctx, rec.ID)
	if err != nil || len(states) != 0 {
		t.Fatalf("states after clear = %+v err=%v", states, err)
	}
}

func TestCountResidentReviewers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "mer")
	rec, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if n, err := s.CountResidentReviewers(ctx); err != nil || n != 0 {
		t.Fatalf("empty = %d, %v", n, err)
	}
	// A reviewer row with no handle or controller holds nothing.
	idle := domain.Review{ID: "r-none", SessionID: rec.ID, ProjectID: rec.ProjectID, Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now}
	live := domain.Review{ID: "r-live", SessionID: rec.ID, ProjectID: rec.ProjectID, Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "h1", CreatedAt: now, UpdatedAt: now}
	for _, r := range []domain.Review{idle, live} {
		if err := s.UpsertReview(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.CountResidentReviewers(ctx); n != 1 {
		t.Fatalf("one live TUI reviewer, got %d", n)
	}
	if _, err := s.CreateReviewConversation(ctx, "conv", idle.ID, rec.ProjectID, rec.ID, now); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimReviewChatController(ctx, idle.ID, "p", "gen", now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if n, _ := s.CountResidentReviewers(ctx); n != 2 {
		t.Fatalf("chat reviewer with controller must count, got %d", n)
	}
	// A TUI reviewer confirmed dead keeps its handle id for restore but no
	// longer holds a process, so it must not hold a slot.
	dead := domain.Review{ID: "r-dead", SessionID: rec.ID, ProjectID: rec.ProjectID, Harness: domain.ReviewerCursor, ReviewerHandleID: "h-dead", ReviewerActivityState: domain.ActivityExited, CreatedAt: now, UpdatedAt: now}
	if err := s.UpsertReview(ctx, dead); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountResidentReviewers(ctx); n != 2 {
		t.Fatalf("exited TUI reviewer must not count, got %d", n)
	}
}
