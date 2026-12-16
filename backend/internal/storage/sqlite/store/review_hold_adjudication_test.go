package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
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
