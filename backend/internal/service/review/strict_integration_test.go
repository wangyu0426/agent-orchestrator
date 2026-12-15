package review

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type strictIntegrationPRRefresher struct{}

func (strictIntegrationPRRefresher) RefreshPR(context.Context, domain.SessionID, string) error {
	return nil
}

type strictIntegrationNativeReviewer struct {
	validations      int
	submissions      int
	externalWrites   int
	loseFirstReceipt bool
	published        map[string]githubreview.Result
}

func (p *strictIntegrationNativeReviewer) Validate(context.Context, githubreview.Request) (githubreview.Target, error) {
	p.validations++
	return githubreview.Target{Author: "worker[bot]", Reviewer: "reviewer[bot]"}, nil
}

func (p *strictIntegrationNativeReviewer) Submit(ctx context.Context, req githubreview.Request) (githubreview.Result, error) {
	if req.BeforePost != nil {
		if err := req.BeforePost(ctx); err != nil {
			return githubreview.Result{}, err
		}
	}
	p.submissions++
	state := domain.GithubReviewStateApproved
	if req.Event == githubreview.EventRequestChanges {
		state = domain.GithubReviewStateChangesRequested
	}
	if p.published == nil {
		p.published = make(map[string]githubreview.Result)
	}
	result, exists := p.published[req.RunID]
	if !exists {
		result = githubreview.Result{ID: "provider-review-1", State: state,
			CommitSHA: req.ExpectedHeadSHA, Author: req.ExpectedReviewer}
		p.published[req.RunID] = result
		p.externalWrites++
	}
	if p.loseFirstReceipt && p.submissions == 1 {
		return githubreview.Result{}, githubreview.ErrReviewLookupUncertain
	}
	return result, nil
}

func TestStrictSubmissionCommitsQualifiedApprovalThroughSQLiteAndReplaysOnce(t *testing.T) {
	ctx := context.Background()
	qualifier := newFullQualifierFixture(t, false)
	store, owner, service := newSQLiteStrictSubmissionFixture(t, qualifier)
	provider := service.nativeReviewer.(*strictIntegrationNativeReviewer)
	notifications := service.notifications.(*fakeNotificationSink)

	assessment := qualifier.assessment
	finding := reviewcontract.Finding{
		ID: "candidate-advisory", RuleID: reviewcontract.RuleCorrectness, CoverageUnitID: "component:implementation",
		Origin: reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalAdvisory,
		RepairAuthorization: reviewcontract.RepairNone, OwnerAttention: reviewcontract.AttentionNone,
		Obligation: reviewcontract.ObligationOptionalGoal, Consequence: reviewcontract.ConsequenceS2,
		Reachability: reviewcontract.ReachSupported, EvidenceStrength: reviewcontract.EvidenceCurrentStatic,
		Urgency: reviewcontract.UrgencyNone, Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{Title: "Optional polish can improve readability."}, EvidenceIDs: []string{"static-span", "receipt-advisory"},
	}
	assessment.Findings = []reviewcontract.Finding{finding}
	receiptSHA := receiptDigest("advisory claim")
	subjectSHA := digestText("trusted advisory finding subject")
	assessment.Evidence = append(assessment.Evidence, reviewcontract.EvidenceReference{
		ID: "receipt-advisory", Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
		HeadSHA: qualifier.run.TargetSHA, ProducerID: "coverage-producer", ReceiptSHA256: receiptSHA, SubjectSHA256: subjectSHA,
	})
	findingJSON, err := json.Marshal(finding)
	if err != nil {
		t.Fatal(err)
	}
	qualifier.provider.receipts[receiptSHA] = reviewcore.TrustedReceipt{
		RunID: qualifier.run.ID, PRURL: qualifier.run.PRURL, TargetSHA: qualifier.run.TargetSHA,
		PlanDigest: qualifier.run.StrictPlanDigest, PolicyDigest: assessment.Policy.Digest,
		ProducerID: "coverage-producer", ProducerKind: "test-observer", ReceiptSHA256: receiptSHA,
		SubjectSHA256: subjectSHA, FindingDigest: reviewcontract.TextDigest(string(findingJSON)),
	}
	if err := reviewcontract.ValidateAssessment(qualifier.authority, &assessment); err != nil {
		t.Fatalf("advisory assessment fixture: %v", err)
	}
	proposed := SubmittedReview{RunID: qualifier.run.ID, Verdict: domain.VerdictChangesRequested,
		Event: "REQUEST_CHANGES", Body: "untrusted summary must not become the decision",
		GithubReviewID: "reviewer-selected-id", Comments: []githubreview.Comment{{Path: "attacker.go", Line: 1, Side: "RIGHT", Body: "untrusted inline comment"}},
		Assessment: &assessment}
	first, err := service.SubmitMany(ctx, qualifier.run.SessionID, []SubmittedReview{proposed})
	if err != nil {
		qualified, qualifyErr := service.QualifyFullAssessment(ctx, qualifier.run.SessionID, qualifier.run.ID)
		_, reduceErr := reviewledger.EvaluateFull(qualified.Ledger, reviewledger.CommitInput{Run: qualified.Run,
			Authority: qualified.Authority, Assessment: &qualified.Assessment, Full: &qualified.Record,
			ExpectedRevision: qualified.Ledger.Revision, CoverageRevision: qualified.Ledger.CoverageRevision + 1,
			LatestHeadSHA: qualified.CurrentPR.HeadSHA, CurrentPolicyRevision: qualified.PolicyPin.Snapshot.Policy.Revision,
			CurrentPolicyDigest: qualified.PolicyPin.PolicyDigest}, reviewledger.Usage{RoundsLeft: 3})
		t.Fatalf("SubmitMany(strict): %v (record=%+v qualification-error=%v reducer-error=%v)", err, qualified.Record, qualifyErr, reduceErr)
	}
	if len(first) != 1 || first[0].Verdict != domain.VerdictApproved || first[0].Status != domain.ReviewRunComplete {
		t.Fatalf("qualified advisory-only result=%+v, want complete approval", first)
	}
	committed, found, err := store.GetReviewRun(ctx, qualifier.run.ID)
	if err != nil || !found {
		t.Fatalf("read committed strict run: found=%v err=%v", found, err)
	}
	if committed.Verdict != domain.VerdictApproved || committed.GithubReviewEvent != githubreview.EventApprove ||
		committed.GithubReviewState != domain.GithubReviewStateApproved || strings.Contains(committed.Body, "untrusted") || committed.GithubReviewID != "provider-review-1" {
		t.Fatalf("strict decision used reviewer-proposed outcome or failed publication: %+v", committed)
	}
	if committed.GithubReviewExpectedActor != "reviewer[bot]" || committed.GithubReviewPRAuthor != "worker[bot]" {
		t.Fatalf("strict commit omitted provider-verified actors: reviewer=%q author=%q", committed.GithubReviewExpectedActor, committed.GithubReviewPRAuthor)
	}
	if provider.submissions != 1 || provider.validations == 0 || len(notifications.intents) != 1 {
		t.Fatalf("first strict commit effects: submissions=%d validations=%d notifications=%d", provider.submissions, provider.validations, len(notifications.intents))
	}
	ledger, found, err := store.GetReviewFindingLedger(ctx, committed.PRURL)
	if err != nil || !found || ledger.CoverageRevision != 1 {
		t.Fatalf("strict coverage ledger=%+v found=%v err=%v", ledger, found, err)
	}
	if len(ledger.Findings) != 1 {
		t.Fatalf("advisory finding was not assigned a durable identity: %+v", ledger.Findings)
	}
	for id, finding := range ledger.Findings {
		if id == "candidate-advisory" || !strings.HasPrefix(id, "finding-") || finding.FindingJSON == "" {
			t.Fatalf("reviewer candidate ID became authoritative: id=%q finding=%+v", id, finding)
		}
	}
	budget, err := store.GetStoredAutoReviewRoundBudget(ctx, committed.PRURL, committed.TargetSHA)
	if err != nil || budget.RoundsUsed != 1 {
		t.Fatalf("strict approval allowance debit=%+v err=%v", budget, err)
	}

	const concurrentRetries = 2
	retryErrors := make(chan error, concurrentRetries)
	for range concurrentRetries {
		retry := proposed
		encoded, err := json.Marshal(*proposed.Assessment)
		if err != nil {
			t.Fatal(err)
		}
		var assessmentCopy reviewcontract.Assessment
		if err := json.Unmarshal(encoded, &assessmentCopy); err != nil {
			t.Fatal(err)
		}
		retry.Assessment = &assessmentCopy
		go func() {
			_, err := service.SubmitMany(ctx, qualifier.run.SessionID, []SubmittedReview{retry})
			retryErrors <- err
		}()
	}
	for range concurrentRetries {
		if err := <-retryErrors; err != nil {
			t.Fatalf("SubmitMany(strict concurrent replay): %v", err)
		}
	}
	ledgerAfterReplay, _, err := store.GetReviewFindingLedger(ctx, committed.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	budgetAfterReplay, err := store.GetStoredAutoReviewRoundBudget(ctx, committed.PRURL, committed.TargetSHA)
	if err != nil {
		t.Fatal(err)
	}
	if provider.submissions != 1 || len(notifications.intents) != 1 || ledgerAfterReplay.Revision != ledger.Revision ||
		budgetAfterReplay.RoundsUsed != 1 || budgetAfterReplay.RoundsUsed != budget.RoundsUsed {
		t.Fatalf("strict replay duplicated effects: submissions=%d notifications=%d ledger=%+v budget=%+v", provider.submissions, len(notifications.intents), ledgerAfterReplay, budgetAfterReplay)
	}
	if _, err := owner.RevalidateRun(ctx, qualifier.run.ID); err != nil {
		t.Fatalf("owner authority changed during strict commit: %v", err)
	}
}

func TestStrictSubmissionRecoversAmbiguousProviderEffectAfterRestart(t *testing.T) {
	ctx := context.Background()
	qualifier := newFullQualifierFixture(t, false)
	dataDir := t.TempDir()
	store, _, service := newSQLiteStrictSubmissionFixtureAt(t, qualifier, dataDir)
	native := service.nativeReviewer.(*strictIntegrationNativeReviewer)
	native.loseFirstReceipt = true
	notifications := service.notifications.(*fakeNotificationSink)
	assessment := qualifier.assessment
	result, err := service.SubmitMany(ctx, qualifier.run.SessionID, []SubmittedReview{{
		RunID: qualifier.run.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Assessment: &assessment,
	}})
	if err != nil || len(result) != 1 || result[0].Verdict != domain.VerdictApproved ||
		result[0].GithubReviewState != domain.GithubReviewStateDegraded || native.externalWrites != 1 {
		t.Fatalf("ambiguous strict publication result=%+v externalWrites=%d err=%v", result, native.externalWrites, err)
	}
	if len(notifications.intents) != 1 {
		t.Fatalf("strict verdict notification count=%d, want one", len(notifications.intents))
	}
	budget, err := store.GetStoredAutoReviewRoundBudget(ctx, qualifier.run.PRURL, qualifier.run.TargetSHA)
	if err != nil || budget.RoundsUsed != 1 {
		t.Fatalf("strict debit before recovery=%+v err=%v", budget, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := sqlite.OpenPreMigrated(dataDir)
	if err != nil {
		t.Fatalf("reopen strict review store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	owner := reviewauthority.NewProvider(reopened, nil)
	recovered := New(nil, reopened, WithReviewEvidenceStore(qualifier.evidence),
		WithReviewPolicyRunProvider(owner), WithTrustedReviewReceiptProvider(qualifier.provider),
		WithNativeReviewSubmitter(native), WithNotificationSink(notifications))
	if err := recovered.ReconcileNativeReviews(ctx, true); err != nil {
		t.Fatalf("recover ambiguous strict publication: %v", err)
	}
	if err := recovered.ReconcileNativeReviews(ctx, true); err != nil {
		t.Fatalf("repeat strict publication reconciliation: %v", err)
	}
	committed, found, err := reopened.GetReviewRun(ctx, qualifier.run.ID)
	if err != nil || !found || committed.Verdict != domain.VerdictApproved ||
		committed.GithubReviewState != domain.GithubReviewStateApproved || committed.GithubReviewID != "provider-review-1" {
		t.Fatalf("recovered strict publication=%+v found=%v err=%v", committed, found, err)
	}
	budget, err = reopened.GetStoredAutoReviewRoundBudget(ctx, qualifier.run.PRURL, qualifier.run.TargetSHA)
	if err != nil || budget.RoundsUsed != 1 || native.externalWrites != 1 || native.submissions != 2 || len(notifications.intents) != 1 {
		t.Fatalf("strict recovery duplicated effects: budget=%+v externalWrites=%d attempts=%d notifications=%d err=%v",
			budget, native.externalWrites, native.submissions, len(notifications.intents), err)
	}
}

func TestStrictSubmissionMissingTrustedCoverageCommitsHoldWithoutDebit(t *testing.T) {
	ctx := context.Background()
	qualifier := newFullQualifierFixture(t, false)
	delete(qualifier.provider.receipts, receiptDigest("component:implementation"))
	store, _, service := newSQLiteStrictSubmissionFixture(t, qualifier)
	assessment := qualifier.assessment
	result, err := service.SubmitMany(ctx, qualifier.run.SessionID, []SubmittedReview{{
		RunID: qualifier.run.ID, Verdict: domain.VerdictApproved, Event: "APPROVE", Body: "reviewer requested approval", Assessment: &assessment,
	}})
	if err != nil {
		t.Fatalf("SubmitMany(missing trusted coverage): %v", err)
	}
	if len(result) != 1 || result[0].Verdict != domain.VerdictNone || result[0].Status != domain.ReviewRunComplete {
		t.Fatalf("missing trusted coverage result=%+v, want non-verdict hold", result)
	}
	ledger, found, err := store.GetReviewFindingLedger(ctx, qualifier.run.PRURL)
	if err != nil || !found || !ledger.HoldActive || strings.TrimSpace(ledger.HoldReason) == "" {
		t.Fatalf("missing trusted coverage ledger=%+v found=%v err=%v", ledger, found, err)
	}
	budget, err := store.GetStoredAutoReviewRoundBudget(ctx, qualifier.run.PRURL, qualifier.run.TargetSHA)
	if err != nil || budget.RoundsUsed != 0 {
		t.Fatalf("held strict assessment debited a verdict: budget=%+v err=%v", budget, err)
	}
	if native := service.nativeReviewer.(*strictIntegrationNativeReviewer); native.submissions != 0 {
		t.Fatalf("held assessment caused provider submission: %d", native.submissions)
	}
}

func TestStrictSubmissionAdmitsOnlyBoundedBlockerFeedback(t *testing.T) {
	ctx := context.Background()
	qualifier := newFullQualifierFixture(t, false)
	enableStrictBoundedRepair(t, qualifier)
	store, _, service := newSQLiteStrictSubmissionFixture(t, qualifier)
	assessment := qualifier.assessment
	blocker := reviewcontract.Finding{
		ID: "reviewer-blocker-label", RuleID: reviewcontract.RuleAcceptanceViolation,
		CoverageUnitID: "acceptance:AC-1", AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginFirstPass,
		Disposition: reviewcontract.ApprovalBlocking, RepairAuthorization: reviewcontract.RepairBounded,
		RepairBoundaryID: "local", RepairScope: &reviewcontract.RepairScope{Files: []string{qualifierPath}, ChangedLines: 2},
		OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
		Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
		EvidenceStrength: reviewcontract.EvidenceCurrentStatic, Urgency: reviewcontract.UrgencyBeforeAcceptance,
		Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{
			Title: "The required guard accepts an invalid state.", Trigger: "The caller supplies an empty value.",
			Preconditions: "A supported caller reaches the reviewed function.", Expected: "The invalid state is rejected.",
			Oracle: "The pinned acceptance clause requires an error.", Actual: "The function returns success.",
			Impact: "Invalid data can be committed.", Affected: "All callers that pass an empty value.",
			ConsideredGuards: "No caller-side guard exists.", WhyDeferralFails: "The pinned acceptance clause is mandatory.",
			ProposedRepair: "Reject the empty value at the shared boundary.", RepairBoundary: "Local validation in the reviewed source file.",
			Verification: "Add a focused rejecting case.",
		},
		EvidenceIDs: []string{"static-span", "static-branch", "static-output", "repair", "receipt-blocker"},
	}
	branch := assessment.Evidence[0]
	branch.ID, branch.Role = "static-branch", reviewcontract.EvidenceBranch
	output := assessment.Evidence[0]
	output.ID, output.Role = "static-output", reviewcontract.EvidenceOutput
	repair := assessment.Evidence[0]
	repair.ID, repair.Role = "repair", reviewcontract.EvidenceRepair
	assessment.Evidence = append(assessment.Evidence, branch, output, repair)
	blockerReceiptSHA := receiptDigest("blocker claim")
	blockerSubjectSHA := digestText("trusted blocker subject")
	assessment.Evidence = append(assessment.Evidence, reviewcontract.EvidenceReference{
		ID: "receipt-blocker", Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
		HeadSHA: qualifier.run.TargetSHA, ProducerID: "coverage-producer", ReceiptSHA256: blockerReceiptSHA, SubjectSHA256: blockerSubjectSHA,
	})
	blockerJSON, err := json.Marshal(blocker)
	if err != nil {
		t.Fatal(err)
	}
	qualifier.provider.receipts[blockerReceiptSHA] = reviewcore.TrustedReceipt{
		RunID: qualifier.run.ID, PRURL: qualifier.run.PRURL, TargetSHA: qualifier.run.TargetSHA,
		PlanDigest: qualifier.run.StrictPlanDigest, PolicyDigest: assessment.Policy.Digest,
		ProducerID: "coverage-producer", ProducerKind: "test-observer", ReceiptSHA256: blockerReceiptSHA,
		SubjectSHA256: blockerSubjectSHA, FindingDigest: reviewcontract.TextDigest(string(blockerJSON)),
	}
	assessment.Findings = []reviewcontract.Finding{blocker}
	if err := reviewcontract.ValidateAssessment(qualifier.authority, &assessment); err != nil {
		t.Fatalf("blocker assessment fixture: %v", err)
	}
	var delivered int
	service.handoff = func(ctx context.Context, run domain.ReviewRun, message string, admit func(context.Context, bool) error) (string, error) {
		if !strings.Contains(message, "finding-") || !strings.Contains(message, "acceptance_violation") ||
			strings.Contains(message, "reviewer-blocker-label") || strings.Contains(message, "untrusted summary") || strings.Contains(message, "attacker.go") {
			t.Fatalf("worker received unbounded or reviewer-authored feedback: %q", message)
		}
		if err := admit(ctx, false); err != nil {
			return "", err
		}
		delivered++
		return "delivered", nil
	}
	result, err := service.SubmitMany(ctx, qualifier.run.SessionID, []SubmittedReview{{
		RunID: qualifier.run.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "untrusted summary must not become worker feedback", GithubReviewID: "reviewer-selected-id",
		Comments:   []githubreview.Comment{{Path: "attacker.go", Line: 1, Side: "RIGHT", Body: "untrusted inline comment"}},
		Assessment: &assessment,
	}})
	if err != nil {
		t.Fatalf("SubmitMany(strict blocker): %v", err)
	}
	if len(result) != 1 || result[0].Verdict != domain.VerdictChangesRequested || result[0].GithubReviewEvent != githubreview.EventRequestChanges ||
		result[0].GithubReviewState != domain.GithubReviewStateChangesRequested || result[0].WorkerHandoff != handoffDelivered || delivered != 1 {
		t.Fatalf("strict blocker outcome=%+v handoffs=%d", result, delivered)
	}
	if result[0].GithubReviewID != "provider-review-1" {
		t.Fatalf("provider used reviewer-selected review ID: %+v", result[0])
	}
	ledger, found, err := store.GetReviewFindingLedger(ctx, qualifier.run.PRURL)
	if err != nil || !found || len(ledger.Findings) != 1 {
		t.Fatalf("blocker ledger=%+v found=%v err=%v", ledger, found, err)
	}
	for id := range ledger.Findings {
		if id == blocker.ID || !strings.HasPrefix(id, "finding-") {
			t.Fatalf("reviewer-controlled finding ID became durable: %q", id)
		}
	}
	budget, err := store.GetStoredAutoReviewRoundBudget(ctx, qualifier.run.PRURL, qualifier.run.TargetSHA)
	if err != nil || budget.RoundsUsed != 1 {
		t.Fatalf("strict blocker round debit=%+v err=%v", budget, err)
	}
}

func enableStrictBoundedRepair(t *testing.T, qualifier *fullQualifierFixture) {
	t.Helper()
	qualifier.authority.Policy.RepairBoundaries = []reviewcontract.RepairBoundary{{
		ID: "local", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation},
		PathPatterns: []string{qualifierPath}, MaxFiles: 1, MaxChangedLines: 10, Verification: "Add a focused rejecting case.",
	}}
	policyPin, err := qualifier.authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	qualifier.assessment.Policy = policyPin
	qualifier.authority.PlanDigest = ""
	planDigest := reviewledger.FullPlanDigest(reviewledger.CommitInput{
		Run: qualifier.run, Authority: qualifier.authority,
		ExpectedRevision: qualifier.store.ledger.Revision, CoverageRevision: qualifier.store.ledger.CoverageRevision + 1,
	})
	qualifier.authority.PlanDigest = planDigest
	qualifier.run.StrictPlanDigest, qualifier.run.AssessmentAuthority = planDigest, &qualifier.authority
	qualifier.assessment.PlanDigest = planDigest
	acceptanceDigest, err := reviewcontract.SnapshotDigest(qualifier.authority.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range qualifier.assessment.Coverage {
		digest := coverageQualifierDigest(qualifier.run, qualifier.authority, policyPin.Digest, unit)
		for i := range qualifier.assessment.Evidence {
			ref := &qualifier.assessment.Evidence[i]
			if ref.Kind != reviewcontract.EvidenceReceipt || !containsString(unit.EvidenceIDs, ref.ID) {
				continue
			}
			receipt, found := qualifier.provider.receipts[ref.ReceiptSHA256]
			if !found || len(receipt.CoverageUnitIDs) != 1 || receipt.CoverageUnitIDs[0] != unit.ID {
				continue
			}
			receipt.PlanDigest, receipt.PolicyDigest = planDigest, policyPin.Digest
			receipt.SubjectSHA256 = digest
			qualifier.provider.receipts[ref.ReceiptSHA256] = receipt
			ref.SubjectSHA256 = digest
		}
	}
	pin := qualifier.policyProvider.pin
	pin.PolicyDigest, pin.AcceptanceDigest = policyPin.Digest, acceptanceDigest
	pin.Snapshot.Policy, pin.Snapshot.PolicyPin, pin.Snapshot.AcceptanceDigest = qualifier.authority.Policy, policyPin, acceptanceDigest
	pin.LineageDigest = reviewauthority.NewRevisionDigest(pin.ProjectID, pin.SourceID, pin.Sequence, pin.Snapshot.PreviousDigest,
		policyPin.Digest, acceptanceDigest, pin.Snapshot.Authorization)
	pin.Snapshot.LineageDigest = pin.LineageDigest
	pin.PinDigest = reviewauthority.NewRunPinDigest(pin.RunID, pin.PRURL, pin.TargetSHA, pin.ProjectID, pin.SourceID,
		pin.Sequence, pin.PolicyDigest, pin.AcceptanceDigest, pin.LineageDigest)
	qualifier.policyProvider.pin, qualifier.policyPin = pin, pin
}

func newSQLiteStrictSubmissionFixture(t *testing.T, qualifier *fullQualifierFixture) (*sqlite.Store, *reviewauthority.Provider, *Service) {
	return newSQLiteStrictSubmissionFixtureAt(t, qualifier, t.TempDir())
}

func newSQLiteStrictSubmissionFixtureAt(t *testing.T, qualifier *fullQualifierFixture, dataDir string) (*sqlite.Store, *reviewauthority.Provider, *Service) {
	t.Helper()
	ctx := context.Background()
	store := sqlitetest.MustOpenAt(t, dataDir)
	t.Cleanup(func() { _ = store.Close() })
	const projectID = "project-test"
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	session := domain.SessionRecord{ProjectID: projectID, Kind: domain.KindWorker, AutoInjectReview: true,
		Harness: domain.HarnessFake, Metadata: domain.SessionMetadata{WorkspacePath: t.TempDir()},
		Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, CreatedAt: now, UpdatedAt: now}
	session, err := store.CreateSession(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	const reviewID = "strict-integration-review"
	if err := store.UpsertReview(ctx, domain.Review{ID: reviewID, SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, PRURL: qualifier.run.PRURL, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	pr := qualifier.currentPR
	pr.SessionID = session.ID
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	owner := reviewauthority.NewProvider(store, nil)
	if _, err := owner.RegisterOwnerPolicy(ctx, projectID, qualifier.authority.Policy.SourceID, qualifier.authority.Policy, "", "owner approved strict submission integration policy"); err != nil {
		t.Fatal(err)
	}
	run := qualifier.run
	run.SessionID = session.ID
	run.ReviewID, run.Harness, run.AutoInjectReview = reviewID, domain.ReviewerCodex, false
	run.AssessmentAuthority = &qualifier.authority
	ledger, _, err := store.GetReviewFindingLedger(ctx, run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewledger.FullPlanDigest(reviewledger.CommitInput{Run: run, Authority: qualifier.authority,
		ExpectedRevision: ledger.Revision, CoverageRevision: ledger.CoverageRevision + 1}); got != run.StrictPlanDigest {
		t.Fatalf("fixture full plan digest=%q, actual SQLite plan digest=%q", run.StrictPlanDigest, got)
	}
	if _, admitted, reason, err := store.TryInsertAutomaticReviewRun(ctx, run, 3, "integration-test"); err != nil || !admitted {
		t.Fatalf("insert strict automatic run admitted=%v reason=%q err=%v", admitted, reason, err)
	}
	if _, err := owner.PinRun(ctx, run.ID, projectID, qualifier.authority.Policy.SourceID); err != nil {
		t.Fatalf("pin strict run authority: %v", err)
	}
	qualifier.run = run
	qualifier.authority.PlanDigest = run.StrictPlanDigest
	qualifier.run.AssessmentAuthority = &qualifier.authority
	qualifier.store.run = run
	prRefresher := strictIntegrationPRRefresher{}
	native := &strictIntegrationNativeReviewer{}
	notifications := &fakeNotificationSink{}
	service := New(nil, store, WithReviewEvidenceStore(qualifier.evidence), WithReviewPolicyRunProvider(owner),
		WithTrustedReviewReceiptProvider(qualifier.provider), WithPRRefresher(prRefresher),
		WithNativeReviewSubmitter(native), WithNotificationSink(notifications))
	return store, owner, service
}
