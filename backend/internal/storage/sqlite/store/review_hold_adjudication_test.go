package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestHoldInspectionAndRecoveryInvariants(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	head1 := strings.Repeat("1", 40)
	fixture := seedLedgerRun(t, s, "hold-recovery", "https://github.com/acme/ledger-repo/pull/41", head1, true)
	input := ledgerCommitInput(t, fixture, "", false)
	input.Body = ""
	input.Verdict = ""
	fHeld := storageTestFinding()
	fHeld.Disposition = reviewcontract.ApprovalHold
	fHeld.Claim.UncertaintyReason = "needs owner hold review"
	fHeld.RepairScope = nil
	input.Assessment.Findings = []reviewcontract.Finding{fHeld}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatalf("CommitReviewFindingAssessment: %v", err)
	}

	snap, err := s.InspectReviewHold(ctx, fixture.run.PRURL)
	if err != nil || !snap.LedgerExists || !snap.Ledger.HoldActive || snap.Ledger.HoldReason != "needs owner hold review" {
		t.Fatalf("InspectReviewHold = %+v err=%v", snap, err)
	}
	ev := []reviewcontract.EvidenceReference{input.Assessment.Evidence[0]}
	var heldID string
	for id, f := range snap.Ledger.Findings {
		heldID = id
		if f.State != reviewledger.StateHeld {
			t.Fatalf("committed held finding state = %q, want StateHeld", f.State)
		}
	}

	// Same-commit hold recovery must fail while StateHeld findings remain unadjudicated.
	preDispRecover := reviewledger.HoldRecoveryInput{
		AdjudicationID:     "adj-blocked",
		ExpectedRevision:   snap.Ledger.Revision,
		TargetSHA:          head1,
		CurrentHeadSHA:     head1,
		ExpectedHoldReason: snap.Ledger.HoldReason,
		PolicyOwnerID:      snap.Ledger.PolicyOwnerID,
		PolicyRevision:     snap.Ledger.PolicyRevision,
		PolicyDigest:       snap.Ledger.PolicyDigest,
		CoverageRevision:   snap.Ledger.CoverageRevision,
		PlanDigest:         snap.Ledger.PlanDigest,
		Evidence:           ev,
		DecisionBasisJSON:  `{}`,
		Reason:             "premature recover",
		Actor:              "owner_capability",
	}
	if _, _, err := s.RecoverReviewHold(ctx, fixture.run.PRURL, preDispRecover); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("same-head recovery with unadjudicated held finding = %v, want ErrConflict", err)
	}

	// Open grouped request and confirm the held finding so it remains tracked in StateConfirmed.
	req, _, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, reviewledger.DecisionRequestInput{
		ExpectedRevision:  snap.Ledger.Revision,
		TargetSHA:         head1,
		PolicyOwnerID:     snap.Ledger.PolicyOwnerID,
		PolicyRevision:    snap.Ledger.PolicyRevision,
		PolicyDigest:      snap.Ledger.PolicyDigest,
		CoverageRevision:  snap.Ledger.CoverageRevision,
		PlanDigest:        snap.Ledger.PlanDigest,
		Payload:           []byte(`{"findingIds":["` + heldID + `"]}`),
		DecisionBasisJSON: `{}`,
	})
	if err != nil {
		t.Fatalf("RecordReviewFindingDecisionRequest: %v", err)
	}
	disp, _, err := s.ApplyReviewFindingOwnerDisposition(ctx, fixture.run.PRURL, reviewledger.OwnerDispositionInput{
		DispositionID:     "disp-confirm-1",
		FindingID:         heldID,
		RequestRevision:   req.Revision,
		ExpectedRevision:  req.LedgerRevision,
		TargetSHA:         head1,
		CurrentHeadSHA:    head1,
		PolicyOwnerID:     snap.Ledger.PolicyOwnerID,
		PolicyRevision:    snap.Ledger.PolicyRevision,
		PolicyDigest:      snap.Ledger.PolicyDigest,
		CoverageRevision:  snap.Ledger.CoverageRevision,
		PlanDigest:        snap.Ledger.PlanDigest,
		Disposition:       "confirmed",
		Evidence:          ev,
		DecisionBasisJSON: `{}`,
		RequestDigest:     req.PayloadDigest,
		Reason:            "confirmed for tracked fix",
		Actor:             "owner_capability",
		Now:               time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("ApplyReviewFindingOwnerDisposition: %v", err)
	}
	lookedUp, found, err := s.LookupReviewFindingOwnerDisposition(ctx, disp.ID)
	if err != nil || !found || lookedUp.Disposition.ID != disp.ID || lookedUp.RequestExpectedRevision != snap.Ledger.Revision || lookedUp.RequestPayloadDigest != req.PayloadDigest {
		t.Fatalf("LookupReviewFindingOwnerDisposition = (%+v, %v, %v)", lookedUp, found, err)
	}

	snapAfterDisp, err := s.InspectReviewHold(ctx, fixture.run.PRURL)
	if err != nil || !snapAfterDisp.Ledger.HoldActive {
		t.Fatalf("snapAfterDisp = %+v err=%v, want HoldActive preserved", snapAfterDisp, err)
	}

	// Stale revision fails recovery.
	recIn := reviewledger.HoldRecoveryInput{
		AdjudicationID:     "adj-1",
		ExpectedRevision:   snapAfterDisp.Ledger.Revision - 1,
		TargetSHA:          head1,
		CurrentHeadSHA:     head1,
		ExpectedHoldReason: snapAfterDisp.Ledger.HoldReason,
		PolicyOwnerID:      snapAfterDisp.Ledger.PolicyOwnerID,
		PolicyRevision:     snapAfterDisp.Ledger.PolicyRevision,
		PolicyDigest:       snapAfterDisp.Ledger.PolicyDigest,
		CoverageRevision:   snapAfterDisp.Ledger.CoverageRevision,
		PlanDigest:         snapAfterDisp.Ledger.PlanDigest,
		Evidence:           ev,
		DecisionBasisJSON:  `{}`,
		Reason:             "owner authorizes strict re-review while confirmed finding remains tracked",
		Actor:              "owner_capability",
	}
	if _, _, err := s.RecoverReviewHold(ctx, fixture.run.PRURL, recIn); !errors.Is(err, reviewledger.ErrStale) && !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("stale recovery err = %v", err)
	}

	// Wrong expected hold reason fails recovery.
	recIn.ExpectedRevision = snapAfterDisp.Ledger.Revision
	badReason := recIn
	badReason.ExpectedHoldReason = "other"
	if _, _, err := s.RecoverReviewHold(ctx, fixture.run.PRURL, badReason); !errors.Is(err, reviewledger.ErrStale) {
		t.Fatalf("wrong hold reason err = %v", err)
	}

	// Valid recovery clears hold_active while preserving confirmed finding obligation and writes immutable audit row.
	adj, replay, err := s.RecoverReviewHold(ctx, fixture.run.PRURL, recIn)
	if err != nil || replay || adj.Action != reviewledger.ActionRecoverForRereview {
		t.Fatalf("RecoverReviewHold = (%+v, %v, %v)", adj, replay, err)
	}
	if _, replayAgain, err := s.RecoverReviewHold(ctx, fixture.run.PRURL, recIn); err != nil || !replayAgain {
		t.Fatalf("RecoverReviewHold replay = (%v, %v)", replayAgain, err)
	}
	conflictRec := recIn
	conflictRec.Reason = "mutated reason"
	if _, _, err := s.RecoverReviewHold(ctx, fixture.run.PRURL, conflictRec); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("conflicting replay err = %v", err)
	}

	postRecover, err := s.InspectReviewHold(ctx, fixture.run.PRURL)
	if err != nil || postRecover.Ledger.HoldActive || postRecover.Ledger.HoldReason != "" {
		t.Fatalf("postRecover = %+v err=%v", postRecover, err)
	}
	if postRecover.Ledger.Findings[heldID].State != reviewledger.StateConfirmed {
		t.Fatalf("confirmed finding obligation lost across recovery: %+v", postRecover.Ledger.Findings[heldID])
	}
	if len(postRecover.Adjudications) != 1 || postRecover.Adjudications[0].ID != "adj-1" {
		t.Fatalf("adjudication audit missing: %+v", postRecover.Adjudications)
	}

	// Append-only trigger prevents UPDATE/DELETE on pr_review_hold_adjudication.
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+failureStorePragmas)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, `UPDATE pr_review_hold_adjudication SET reason = 'tampered' WHERE adjudication_id = 'adj-1'`); err == nil {
		t.Fatal("UPDATE on pr_review_hold_adjudication must abort via trigger")
	}
	if _, err := raw.ExecContext(ctx, `DELETE FROM pr_review_hold_adjudication WHERE adjudication_id = 'adj-1'`); err == nil {
		t.Fatal("DELETE on pr_review_hold_adjudication must abort via trigger")
	}
}

func TestVerifiedCoverageBaselineSurvivesHoldAdjudicationAndRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlitetest.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var owner *reviewauthority.Provider
	reopen := func() {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = sqlite.OpenPreMigrated(dataDir)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		owner = reviewauthority.NewProvider(s, nil)
	}
	t.Cleanup(func() {
		if s != nil {
			_ = s.Close()
		}
	})

	headA := strings.Repeat("a", 40)
	headB := strings.Repeat("b", 40)
	headC := strings.Repeat("c", 40)
	const prURL = "https://github.com/acme/ledger-repo/pull/41"

	// Seed project, session, PR, and owner policy; cancel the seeded placeholder run so strict auto runs can admit cleanly.
	fixtureA := seedLedgerRun(t, s, "cov-a", prURL, headA, false)
	if updated, err := s.UpdateReviewRunOutcome(ctx, fixtureA.run.ID, domain.ReviewRunCancelled,
		domain.VerdictNone, "", "", domain.GithubReviewStateNotPosted, "", "", "", "", false); err != nil || !updated {
		t.Fatalf("cancel seeded placeholder run: updated=%v err=%v", updated, err)
	}
	session, found, err := s.GetSession(ctx, fixtureA.sessionID)
	if err != nil || !found {
		t.Fatalf("GetSession: found=%v err=%v", found, err)
	}
	policy := fixtureA.authority.Policy
	policy.RepairBoundaries = []reviewcontract.RepairBoundary{{
		ID:              "local",
		RuleIDs:         []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleRegression},
		PathPatterns:    []string{"backend/internal/storage/sqlite/store/review_finding_ledger.go"},
		MaxFiles:        1,
		MaxChangedLines: 10,
		Verification:    "go test ./...",
	}}
	owner = reviewauthority.NewProvider(s, nil)
	if _, err := owner.RegisterOwnerPolicy(ctx, string(session.ProjectID), policy.SourceID, policy, "", "verified coverage baseline test"); err != nil {
		t.Fatalf("RegisterOwnerPolicy: %v", err)
	}
	policyPin, err := policy.Pin()
	if err != nil {
		t.Fatal(err)
	}

	buildFullCommit := func(runID, head string, expectedRev, covRev int64, findings []reviewcontract.Finding, extraEvidence []reviewcontract.EvidenceReference, holdReasons []string, disputed bool) reviewledger.CommitInput {
		t.Helper()
		auth := reviewcontract.RunAuthority{
			Mode:             reviewcontract.RunModeStrict,
			RunID:            runID,
			TargetSHA:        head,
			Policy:           policy,
			Acceptance:       append([]reviewcontract.AcceptanceClause(nil), policy.Acceptance...),
			RequiredCoverage: []string{"component:review-ledger"},
		}
		run := domain.ReviewRun{
			ID:            runID,
			ReviewID:      fixtureA.run.ReviewID,
			SessionID:     session.ID,
			Harness:       domain.ReviewerCodex,
			TriggerSource: domain.ReviewTriggerAuto,
			PRURL:         prURL,
			TargetSHA:     head,
			Status:        domain.ReviewRunRunning,
			Verdict:       domain.VerdictNone,
			CreatedAt:     time.Now().UTC().Truncate(time.Second),
			EvidencePlan: &domain.ReviewEvidencePlan{
				Version: 1, RunID: runID, RunPRURL: prURL, PRURL: prURL,
				Provider: "github", Host: "github.com", Repository: "acme/ledger-repo", HeadRepository: "fork/ledger-repo",
				WorkspaceRepositoryPath: ".", PRNumber: 41,
				BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40),
				TargetSHA: head, TargetTreeSHA: strings.Repeat("3", 40),
				ArchiveSHA256: strings.Repeat("4", 64), SnapshotSHA256: strings.Repeat("5", 64),
				PatchSHA256: strings.Repeat("6", 64), EvidenceID: "evidence-" + runID,
			},
			ReviewPlan: &domain.ReviewPlan{
				Version: 1, Mode: domain.ReviewPlanModeFull,
				BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40), TargetSHA: head,
				PolicyHash: policyPin.Digest, CoverageOutcome: domain.ReviewPlanCoveragePending,
			},
		}
		acceptanceDigest, err := reviewcontract.SnapshotDigest(auth.Acceptance)
		if err != nil {
			t.Fatal(err)
		}
		evidence := []reviewcontract.EvidenceReference{
			storageTestSpan("entry", head, reviewcontract.EvidenceEntry, 10),
			storageTestSpan("branch", head, reviewcontract.EvidenceBranch, 20),
			storageTestSpan("output", head, reviewcontract.EvidenceOutput, 30),
		}
		evidence = append(evidence, extraEvidence...)
		assessment := &reviewcontract.Assessment{
			Version:          reviewcontract.Version,
			RunID:            runID,
			TargetSHA:        head,
			Policy:           policyPin,
			Acceptance:       append([]reviewcontract.AcceptanceClause(nil), auth.Acceptance...),
			AcceptanceDigest: acceptanceDigest,
			Completion:       reviewcontract.CompletionComplete,
			Consistency:      reviewcontract.ConsistencyChecked,
			Coverage: []reviewcontract.CoverageUnit{{
				ID: "component:review-ledger", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"},
			}},
			Evidence: evidence,
			Prior:    []reviewcontract.PriorFinding{},
			Findings: findings,
		}
		digest := sha256.Sum256([]byte(runID + head))
		in := reviewledger.CommitInput{
			Run:                   run,
			Authority:             auth,
			Assessment:            assessment,
			ExpectedRevision:      expectedRev,
			CoverageRevision:      covRev,
			RequestDigest:         hex.EncodeToString(digest[:]),
			LatestHeadSHA:         head,
			CurrentPolicyRevision: policy.Revision,
			CurrentPolicyDigest:   policyPin.Digest,
			DecisionBasisJSON:     `{"basis":"verified coverage baseline test"}`,
			GithubReviewState:     domain.GithubReviewStateNotPosted,
			AutoInjectReview:      true,
		}
		planDigest := reviewledger.FullPlanDigest(in)
		in.Run.StrictPlanDigest = planDigest
		in.Authority.PlanDigest = planDigest
		in.Assessment.PlanDigest = planDigest
		in.Run.AssessmentAuthority = &in.Authority

		witnesses := make([]reviewledger.Witness, len(findings))
		for i, f := range findings {
			witnesses[i] = reviewledger.Witness{
				Key:      runID + "-" + string(rune('a'+i)),
				Material: f.Disposition == reviewcontract.ApprovalBlocking,
				Disputed: disputed,
			}
		}
		rawAssessment, _ := json.Marshal(in.Assessment)
		fullRec := &reviewledger.FullRecord{
			Scope:                "full",
			VerifiedAssessment:   reviewcontract.TextDigest(string(rawAssessment)),
			QualificationVersion: 1,
			EvidencePlanID:       in.Run.EvidencePlan.EvidenceID,
			PolicyDigest:         in.Assessment.Policy.Digest,
			VerifiedCoverage:     []string{"component:review-ledger"},
			HoldReasons:          holdReasons,
			Witnesses:            witnesses,
			At:                   time.Now().UTC(),
			Reviewer:             "reviewer[bot]",
			Author:               "worker[bot]",
		}
		for _, ref := range in.Assessment.Evidence {
			encoded, _ := json.Marshal(ref)
			fullRec.VerifiedEvidence = append(fullRec.VerifiedEvidence, reviewledger.EvidenceQualification{
				ID: ref.ID, Digest: reviewcontract.TextDigest(string(encoded)),
			})
		}
		sealed := reviewledger.SealFullRecord(*fullRec)
		in.Full = &sealed
		return in
	}

	// 1. Establish verified coverage at head A (advisory-only full approval).
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: prURL, SessionID: session.ID, Number: 41, HeadSHA: headA}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	advisory := storageTestFinding()
	advisory.RuleID, advisory.Obligation, advisory.AcceptanceClauseID, advisory.Disposition = reviewcontract.RuleCorrectness, reviewcontract.ObligationOptionalGoal, "", reviewcontract.ApprovalAdvisory
	advisory.Claim = reviewcontract.SemanticClaim{Title: "Optional polish"}
	inA := buildFullCommit("run-full-a", headA, 0, 1, []reviewcontract.Finding{advisory}, nil, nil, false)
	if _, ok, reason, err := s.TryInsertAutomaticReviewRun(ctx, inA.Run, 5, "project"); err != nil || !ok {
		t.Fatalf("admit run A: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := owner.PinRun(ctx, inA.Run.ID, string(session.ProjectID), policy.SourceID); err != nil {
		t.Fatalf("pin run A: %v", err)
	}
	if _, replay, err := s.CommitReviewFindingAssessment(ctx, inA); err != nil || replay {
		t.Fatalf("commit run A: replay=%v err=%v", replay, err)
	}

	ledgerA, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledgerA.HoldActive || ledgerA.CoverageRevision != 1 || ledgerA.VerifiedCoverageHeadSHA != headA || ledgerA.TargetSHA != headA {
		t.Fatalf("ledger after A = %+v found=%v err=%v", ledgerA, found, err)
	}
	baselineA, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledgerA)
	if err != nil || !found || baselineA.ID != inA.Run.ID {
		t.Fatalf("baseline after A = (%+v, %v, %v), want %q", baselineA.ID, found, err, inA.Run.ID)
	}

	// 2. Push head B and hold an incomplete/uncertain full assessment at head B.
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: prURL, SessionID: session.ID, Number: 41, HeadSHA: headB}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	inB := buildFullCommit("run-full-b", headB, ledgerA.Revision, ledgerA.CoverageRevision+1, []reviewcontract.Finding{advisory}, nil, []string{"trusted_receipt_unavailable"}, false)
	if _, ok, reason, err := s.TryInsertAutomaticReviewRun(ctx, inB.Run, 5, "project"); err != nil || !ok {
		t.Fatalf("admit run B: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := owner.PinRun(ctx, inB.Run.ID, string(session.ProjectID), policy.SourceID); err != nil {
		t.Fatalf("pin run B: %v", err)
	}
	receiptB, replayB, err := s.CommitReviewFindingAssessment(ctx, inB)
	if err != nil || replayB {
		t.Fatalf("commit run B hold: replay=%v err=%v", replayB, err)
	}
	// Retry commit B -> idempotent replay, B still not promoted.
	if againB, replayAgainB, err := s.CommitReviewFindingAssessment(ctx, inB); err != nil || !replayAgainB || againB != receiptB {
		t.Fatalf("replay run B hold = (%q, %v, %v)", againB, replayAgainB, err)
	}

	// Reload across store restart -> B is TargetSHA, but CoverageRevision=1 and VerifiedCoverageHeadSHA=headA.
	reopen()
	ledgerB, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || !ledgerB.HoldActive || ledgerB.TargetSHA != headB || ledgerB.CoverageRevision != 1 || ledgerB.VerifiedCoverageHeadSHA != headA {
		t.Fatalf("ledger after held B + restart = %+v found=%v err=%v", ledgerB, found, err)
	}
	if _, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledgerB); err != nil || found {
		t.Fatalf("held ledger must not return baseline: found=%v err=%v", found, err)
	}
	budgetB, err := s.GetStoredAutoReviewRoundBudget(ctx, prURL, headB)
	if err != nil || budgetB.RoundsUsed != 1 || budgetB.LatestReviewRunID != inA.Run.ID {
		t.Fatalf("held run B debited round budget: %+v err=%v", budgetB, err)
	}

	// 3. Recover the hold via owner hold adjudication (same commit B, no held findings), retry, and restart.
	recIn := reviewledger.HoldRecoveryInput{
		AdjudicationID:     "adj-cov-b",
		ExpectedRevision:   ledgerB.Revision,
		TargetSHA:          headB,
		CurrentHeadSHA:     headB,
		ExpectedHoldReason: ledgerB.HoldReason,
		PolicyOwnerID:      ledgerB.PolicyOwnerID,
		PolicyRevision:     ledgerB.PolicyRevision,
		PolicyDigest:       ledgerB.PolicyDigest,
		CoverageRevision:   ledgerB.CoverageRevision,
		PlanDigest:         ledgerB.PlanDigest,
		Evidence:           []reviewcontract.EvidenceReference{storageTestSpan("recover", headB, reviewcontract.EvidenceRepair, 40)},
		DecisionBasisJSON:  `{}`,
		Reason:             "owner authorizes strict re-review after transient receipt hold",
		Actor:              "owner_capability",
	}
	adj, replayAdj, err := s.RecoverReviewHold(ctx, prURL, recIn)
	if err != nil || replayAdj {
		t.Fatalf("RecoverReviewHold = (%+v, %v, %v)", adj, replayAdj, err)
	}
	if _, replayAdjAgain, err := s.RecoverReviewHold(ctx, prURL, recIn); err != nil || !replayAdjAgain {
		t.Fatalf("RecoverReviewHold replay = (%v, %v)", replayAdjAgain, err)
	}

	reopen()
	ledgerRecovered, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledgerRecovered.HoldActive || ledgerRecovered.TargetSHA != headB ||
		ledgerRecovered.CoverageRevision != 1 || ledgerRecovered.VerifiedCoverageHeadSHA != headA {
		t.Fatalf("ledger after hold recovery + restart = %+v found=%v err=%v", ledgerRecovered, found, err)
	}
	// Baseline lookup after hold clear MUST return head A (run-full-a), never head B.
	baselineAfterRecover, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledgerRecovered)
	if err != nil || !found || baselineAfterRecover.ID != inA.Run.ID || baselineAfterRecover.TargetSHA != headA {
		t.Fatalf("baseline after recovery = (%q/%q, %v, %v), want %q/%q", baselineAfterRecover.ID, baselineAfterRecover.TargetSHA, found, err, inA.Run.ID, headA)
	}

	// 4. At head C, regression comparison against uncovered B must hold without bounded repair authority,
	// while regression comparison against verified A passes.
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: prURL, SessionID: session.ID, Number: 41, HeadSHA: headC}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	repairC := storageTestSpan("repair", headC, reviewcontract.EvidenceRepair, 40)
	regFinding := storageTestFinding()
	regFinding.RuleID = reviewcontract.RuleRegression
	regFinding.Obligation = reviewcontract.ObligationContract
	regFinding.AcceptanceClauseID = ""
	regFinding.RepairAuthorization = reviewcontract.RepairBounded
	regFinding.EvidenceStrength = reviewcontract.EvidencePairedRegression
	regFinding.RepairBoundaryID = "local"
	regFinding.RepairScope = &reviewcontract.RepairScope{Files: []string{repairC.Path}, ChangedLines: 2}
	regFinding.EvidenceIDs = append(regFinding.EvidenceIDs, "before", "repair")

	makeRegressionInput := func(runID, baselineSHA string) reviewledger.CommitInput {
		f := regFinding
		f.Comparison = &reviewcontract.ComparisonEvidence{
			Kind: reviewcontract.ComparisonStaticPair, BaselineSHA: baselineSHA, TargetSHA: headC,
			InputSHA256: reviewcontract.TextDigest("in"), FixtureSHA256: reviewcontract.TextDigest("fix"),
			EnvironmentSHA256: reviewcontract.TextDigest("env"), OracleSHA256: reviewcontract.TextDigest("ora"),
		}
		beforeSpan := storageTestSpan("before", baselineSHA, reviewcontract.EvidenceBranch, 20)
		return buildFullCommit(runID, headC, ledgerRecovered.Revision, ledgerRecovered.CoverageRevision+1,
			[]reviewcontract.Finding{f}, []reviewcontract.EvidenceReference{beforeSpan, repairC}, nil, false)
	}

	uncoveredC := makeRegressionInput("run-full-c-bad", headB)
	evalUncovered, err := reviewledger.EvaluateFull(ledgerRecovered, uncoveredC, reviewledger.Usage{RoundsLeft: 2})
	if err != nil {
		t.Fatalf("EvaluateFull(uncovered baseline B): %v", err)
	}
	if !evalUncovered.HoldActive || evalUncovered.Verdict != "" || evalUncovered.Decision.Reason != "unverified regression baseline" {
		t.Fatalf("uncovered head B acquired bounded repair authority: %+v", evalUncovered)
	}

	verifiedC := makeRegressionInput("run-full-c-good", headA)
	evalVerified, err := reviewledger.EvaluateFull(ledgerRecovered, verifiedC, reviewledger.Usage{RoundsLeft: 2})
	if err != nil {
		t.Fatalf("EvaluateFull(verified baseline A): %v", err)
	}
	if evalVerified.HoldActive || evalVerified.Verdict != string(domain.VerdictChangesRequested) || len(evalVerified.Decision.IDs) != 1 || len(evalVerified.Decision.LateIDs) != 0 {
		t.Fatalf("verified baseline A failed bounded regression admission: %+v", evalVerified)
	}
	if _, ok, reason, err := s.TryInsertAutomaticReviewRun(ctx, verifiedC.Run, 5, "project"); err != nil || !ok {
		t.Fatalf("admit run C: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := owner.PinRun(ctx, verifiedC.Run.ID, string(session.ProjectID), policy.SourceID); err != nil {
		t.Fatalf("pin run C: %v", err)
	}
	if _, replayC, err := s.CommitReviewFindingAssessment(ctx, verifiedC); err != nil || replayC {
		t.Fatalf("commit run C: replay=%v err=%v", replayC, err)
	}
	ledgerC, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledgerC.HoldActive || ledgerC.CoverageRevision != 2 || ledgerC.VerifiedCoverageHeadSHA != headC || ledgerC.TargetSHA != headC {
		t.Fatalf("ledger after C = %+v found=%v err=%v", ledgerC, found, err)
	}
}

func TestUnqualifiedAcceptedSubmissionDoesNotBecomeVerifiedBaseline(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	headA := strings.Repeat("a", 40)
	headB := strings.Repeat("b", 40)
	headC := strings.Repeat("c", 40)
	const prURL = "https://github.com/acme/ledger-repo/pull/41"

	// 1. Commit a non-full Prepare() accepted submission at headA.
	fixtureA := seedLedgerRun(t, s, "unqual-a", prURL, headA, false)
	inUnqualA := ledgerCommitInput(t, fixtureA, "approved", false)
	if _, _, err := s.CommitReviewFindingAssessment(ctx, inUnqualA); err != nil {
		t.Fatalf("commit unqualified accepted A: %v", err)
	}
	ledgerA, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledgerA.HoldActive || ledgerA.TargetSHA != headA ||
		ledgerA.CoverageRevision != 0 || ledgerA.VerifiedCoverageHeadSHA != "" {
		t.Fatalf("unqualified accepted A promoted coverage: %+v found=%v err=%v", ledgerA, found, err)
	}
	if _, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledgerA); err != nil || found {
		t.Fatalf("unqualified accepted submission selected as baseline: found=%v err=%v", found, err)
	}
	// Even if a caller queries with synthetic CoverageRevision=1 and VerifiedCoverageHeadSHA=headA,
	// GetLatestAcceptedReviewBaseline must not return the unqualified submission.
	forgedQuery := ledgerA
	forgedQuery.CoverageRevision = 1
	forgedQuery.VerifiedCoverageHeadSHA = headA
	if _, found, err := s.GetLatestAcceptedReviewBaseline(ctx, forgedQuery); err != nil || found {
		t.Fatalf("baseline lookup selected unqualified submission: found=%v err=%v", found, err)
	}

	// Regression comparison against headA must fail closed (unverified regression baseline).
	regPolicy := fixtureA.authority.Policy
	regPolicy.RepairBoundaries = []reviewcontract.RepairBoundary{{
		ID: "local", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleRegression},
		PathPatterns: []string{"backend/internal/storage/sqlite/store/review_finding_ledger.go"},
		MaxFiles:     1, MaxChangedLines: 10, Verification: "go test ./...",
	}}
	regPolicyPin, err := regPolicy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	regAuth := reviewcontract.RunAuthority{
		Mode: reviewcontract.RunModeStrict, RunID: "run-reg-c", TargetSHA: headC,
		Policy: regPolicy, Acceptance: append([]reviewcontract.AcceptanceClause(nil), regPolicy.Acceptance...),
		RequiredCoverage: []string{"component:review-ledger"},
	}
	regRun := domain.ReviewRun{
		ID: "run-reg-c", ReviewID: fixtureA.run.ReviewID, SessionID: fixtureA.sessionID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto,
		PRURL: prURL, TargetSHA: headC, Status: domain.ReviewRunRunning, CreatedAt: time.Now().UTC(),
		EvidencePlan: &domain.ReviewEvidencePlan{
			Version: 1, RunID: "run-reg-c", RunPRURL: prURL, PRURL: prURL,
			Provider: "github", Host: "github.com", Repository: "acme/ledger-repo", HeadRepository: "fork/ledger-repo",
			WorkspaceRepositoryPath: ".", PRNumber: 41, BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40),
			TargetSHA: headC, TargetTreeSHA: strings.Repeat("3", 40), ArchiveSHA256: strings.Repeat("4", 64),
			SnapshotSHA256: strings.Repeat("5", 64), PatchSHA256: strings.Repeat("6", 64), EvidenceID: "ev-reg-c",
		},
	}
	regFinding := storageTestFinding()
	regFinding.RuleID = reviewcontract.RuleRegression
	regFinding.Obligation = reviewcontract.ObligationContract
	regFinding.AcceptanceClauseID = ""
	regFinding.RepairAuthorization = reviewcontract.RepairBounded
	regFinding.EvidenceStrength = reviewcontract.EvidencePairedRegression
	regFinding.RepairBoundaryID = "local"
	regFinding.RepairScope = &reviewcontract.RepairScope{Files: []string{"backend/internal/storage/sqlite/store/review_finding_ledger.go"}, ChangedLines: 2}
	regFinding.Comparison = &reviewcontract.ComparisonEvidence{
		Kind: reviewcontract.ComparisonStaticPair, BaselineSHA: headA, TargetSHA: headC,
		InputSHA256: reviewcontract.TextDigest("in"), FixtureSHA256: reviewcontract.TextDigest("fix"),
		EnvironmentSHA256: reviewcontract.TextDigest("env"), OracleSHA256: reviewcontract.TextDigest("ora"),
	}
	beforeSpan := storageTestSpan("before", headA, reviewcontract.EvidenceBranch, 20)
	repairSpan := storageTestSpan("repair", headC, reviewcontract.EvidenceRepair, 40)
	regFinding.EvidenceIDs = append(regFinding.EvidenceIDs, "before", "repair")
	accDigest, err := reviewcontract.SnapshotDigest(regAuth.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	regAssess := &reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: regRun.ID, TargetSHA: headC,
		Policy: regPolicyPin, Acceptance: regAuth.Acceptance, AcceptanceDigest: accDigest,
		Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: []reviewcontract.CoverageUnit{{ID: "component:review-ledger", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"}}},
		Evidence: []reviewcontract.EvidenceReference{
			storageTestSpan("entry", headC, reviewcontract.EvidenceEntry, 10),
			storageTestSpan("branch", headC, reviewcontract.EvidenceBranch, 20),
			storageTestSpan("output", headC, reviewcontract.EvidenceOutput, 30),
			beforeSpan, repairSpan,
		},
		Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{regFinding},
	}
	regIn := reviewledger.CommitInput{
		Run: regRun, Authority: regAuth, Assessment: regAssess,
		ExpectedRevision: ledgerA.Revision, CoverageRevision: ledgerA.CoverageRevision + 1,
		LatestHeadSHA: headC, CurrentPolicyRevision: regPolicy.Revision, CurrentPolicyDigest: regPolicyPin.Digest,
	}
	planDig := reviewledger.FullPlanDigest(regIn)
	regIn.Run.StrictPlanDigest, regIn.Authority.PlanDigest, regIn.Assessment.PlanDigest = planDig, planDig, planDig
	rawAssess, _ := json.Marshal(regIn.Assessment)
	fullRec := reviewledger.SealFullRecord(reviewledger.FullRecord{
		Scope: "full", VerifiedAssessment: reviewcontract.TextDigest(string(rawAssess)),
		QualificationVersion: 1, EvidencePlanID: regRun.EvidencePlan.EvidenceID, PolicyDigest: regPolicyPin.Digest,
		VerifiedCoverage: []string{"component:review-ledger"},
		Witnesses:        []reviewledger.Witness{{Key: "reg-c", Material: true}},
		At:               time.Now().UTC(), Reviewer: "reviewer[bot]", Author: "worker[bot]",
		VerifiedEvidence: func() []reviewledger.EvidenceQualification {
			out := make([]reviewledger.EvidenceQualification, 0, len(regIn.Assessment.Evidence))
			for _, ref := range regIn.Assessment.Evidence {
				enc, _ := json.Marshal(ref)
				out = append(out, reviewledger.EvidenceQualification{ID: ref.ID, Digest: reviewcontract.TextDigest(string(enc))})
			}
			return out
		}(),
	})
	regIn.Full = &fullRec
	evalReg, err := reviewledger.EvaluateFull(ledgerA, regIn, reviewledger.Usage{RoundsLeft: 2})
	if err != nil {
		t.Fatalf("EvaluateFull against unqualified headA: %v", err)
	}
	if !evalReg.HoldActive || evalReg.Verdict != "" || evalReg.Decision.Reason != "unverified regression baseline" {
		t.Fatalf("regression against unqualified headA gained authority: %+v", evalReg)
	}

	// 2. Establish a genuine qualified full baseline at headB, then commit an
	// unqualified Prepare() accepted submission at headC: the qualified headB
	// identity must remain intact and GetLatestAcceptedReviewBaseline must
	// select the qualified run at headB (never headC or unqualified headA).
	session, _, err := s.GetSession(ctx, fixtureA.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	owner := reviewauthority.NewProvider(s, nil)
	if _, err := owner.RegisterOwnerPolicy(ctx, string(session.ProjectID), regPolicy.SourceID, regPolicy, "", "register policy"); err != nil {
		t.Fatalf("RegisterOwnerPolicy: %v", err)
	}
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: prURL, SessionID: session.ID, Number: 41, HeadSHA: headB}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	qualRunB := domain.ReviewRun{
		ID: "run-qual-b", ReviewID: fixtureA.run.ReviewID, SessionID: session.ID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto,
		PRURL: prURL, TargetSHA: headB, Status: domain.ReviewRunRunning, CreatedAt: time.Now().UTC(),
		EvidencePlan: &domain.ReviewEvidencePlan{
			Version: 1, RunID: "run-qual-b", RunPRURL: prURL, PRURL: prURL,
			Provider: "github", Host: "github.com", Repository: "acme/ledger-repo", HeadRepository: "fork/ledger-repo",
			WorkspaceRepositoryPath: ".", PRNumber: 41, BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40),
			TargetSHA: headB, TargetTreeSHA: strings.Repeat("3", 40), ArchiveSHA256: strings.Repeat("4", 64),
			SnapshotSHA256: strings.Repeat("5", 64), PatchSHA256: strings.Repeat("6", 64), EvidenceID: "ev-qual-b",
		},
		ReviewPlan: &domain.ReviewPlan{
			Version: 1, Mode: domain.ReviewPlanModeFull,
			BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40), TargetSHA: headB,
			PolicyHash: regPolicyPin.Digest, CoverageOutcome: domain.ReviewPlanCoveragePending,
		},
	}
	qualAuthB := regAuth
	qualAuthB.RunID, qualAuthB.TargetSHA = qualRunB.ID, headB
	qualAssessB := &reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: qualRunB.ID, TargetSHA: headB,
		Policy: regPolicyPin, Acceptance: qualAuthB.Acceptance, AcceptanceDigest: accDigest,
		Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: []reviewcontract.CoverageUnit{{ID: "component:review-ledger", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"}}},
		Evidence: []reviewcontract.EvidenceReference{
			storageTestSpan("entry", headB, reviewcontract.EvidenceEntry, 10),
			storageTestSpan("branch", headB, reviewcontract.EvidenceBranch, 20),
			storageTestSpan("output", headB, reviewcontract.EvidenceOutput, 30),
		},
		Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{},
	}
	qualInB := reviewledger.CommitInput{
		Run: qualRunB, Authority: qualAuthB, Assessment: qualAssessB,
		ExpectedRevision: ledgerA.Revision, CoverageRevision: ledgerA.CoverageRevision + 1,
		LatestHeadSHA: headB, CurrentPolicyRevision: regPolicy.Revision, CurrentPolicyDigest: regPolicyPin.Digest,
		GithubReviewState: domain.GithubReviewStateNotPosted, AutoInjectReview: true,
	}
	planDigB := reviewledger.FullPlanDigest(qualInB)
	qualInB.Run.StrictPlanDigest, qualInB.Authority.PlanDigest, qualInB.Assessment.PlanDigest = planDigB, planDigB, planDigB
	qualInB.Run.AssessmentAuthority = &qualInB.Authority
	rawB, _ := json.Marshal(qualInB.Assessment)
	fullRecB := reviewledger.SealFullRecord(reviewledger.FullRecord{
		Scope: "full", VerifiedAssessment: reviewcontract.TextDigest(string(rawB)),
		QualificationVersion: 1, EvidencePlanID: qualRunB.EvidencePlan.EvidenceID, PolicyDigest: regPolicyPin.Digest,
		VerifiedCoverage: []string{"component:review-ledger"}, Witnesses: []reviewledger.Witness{},
		At: time.Now().UTC(), Reviewer: "reviewer[bot]", Author: "worker[bot]",
		VerifiedEvidence: func() []reviewledger.EvidenceQualification {
			out := make([]reviewledger.EvidenceQualification, 0, len(qualInB.Assessment.Evidence))
			for _, ref := range qualInB.Assessment.Evidence {
				enc, _ := json.Marshal(ref)
				out = append(out, reviewledger.EvidenceQualification{ID: ref.ID, Digest: reviewcontract.TextDigest(string(enc))})
			}
			return out
		}(),
	})
	qualInB.Full = &fullRecB
	if _, ok, reason, err := s.TryInsertAutomaticReviewRun(ctx, qualInB.Run, 5, "project"); err != nil || !ok {
		t.Fatalf("admit qualB: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := owner.PinRun(ctx, qualInB.Run.ID, string(session.ProjectID), regPolicy.SourceID); err != nil {
		t.Fatalf("pin qualB: %v", err)
	}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, qualInB); err != nil {
		t.Fatalf("commit qualB: %v", err)
	}

	// Follow with an unqualified Prepare() accepted run at headC.
	fixtureC := seedLedgerRun(t, s, "unqual-c", prURL, headC, false)
	inUnqualC := ledgerCommitInput(t, fixtureC, "approved", false)
	inUnqualC.ExpectedRevision = 2
	inUnqualC.CoverageRevision = 2
	if _, _, err := s.CommitReviewFindingAssessment(ctx, inUnqualC); err != nil {
		t.Fatalf("commit unqualified accepted C: %v", err)
	}
	ledgerAfterC, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledgerAfterC.TargetSHA != headC ||
		ledgerAfterC.CoverageRevision != 1 || ledgerAfterC.VerifiedCoverageHeadSHA != headB {
		t.Fatalf("ledger after unqualified C = %+v found=%v err=%v", ledgerAfterC, found, err)
	}
	baseline, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledgerAfterC)
	if err != nil || !found || baseline.ID != qualRunB.ID || baseline.TargetSHA != headB {
		t.Fatalf("baseline after unqualified C = (%q/%q, %v, %v), want %q/%q",
			baseline.ID, baseline.TargetSHA, found, err, qualRunB.ID, headB)
	}
}
