package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestStrictPilotControlPersistsAcrossReopenAndRejectsBlankInput(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)

	ctrl, err := s.GetStrictPilotControl(ctx)
	if err != nil {
		t.Fatalf("GetStrictPilotControl initial: %v", err)
	}
	if ctrl.EnrollmentPaused {
		t.Fatalf("initial EnrollmentPaused = true, want false")
	}

	if _, err := s.SetStrictPilotEnrollmentPaused(ctx, true, "", "pause", time.Now()); !errors.Is(err, reviewauthority.ErrInvalid) {
		t.Fatalf("empty actor error = %v, want ErrInvalid", err)
	}
	if _, err := s.SetStrictPilotEnrollmentPaused(ctx, true, "owner_capability", "   ", time.Now()); !errors.Is(err, reviewauthority.ErrInvalid) {
		t.Fatalf("empty reason error = %v, want ErrInvalid", err)
	}

	ts := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	paused, err := s.SetStrictPilotEnrollmentPaused(ctx, true, "owner_capability", "operator pause for eval check", ts)
	if err != nil {
		t.Fatalf("SetStrictPilotEnrollmentPaused stop: %v", err)
	}
	if !paused.EnrollmentPaused || paused.Reason != "operator pause for eval check" || paused.Actor != "owner_capability" || paused.UpdatedAt == nil {
		t.Fatalf("paused control = %+v", paused)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := sqlite.Open(dir)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	afterRestart, err := reopened.GetStrictPilotControl(ctx)
	if err != nil {
		t.Fatalf("GetStrictPilotControl after reopen: %v", err)
	}
	if !afterRestart.EnrollmentPaused || afterRestart.Reason != "operator pause for eval check" || afterRestart.Actor != "owner_capability" {
		t.Fatalf("control after reopen = %+v", afterRestart)
	}

	resumed, err := reopened.SetStrictPilotEnrollmentPaused(ctx, false, "owner_capability", "resume cohort", ts.Add(time.Minute))
	if err != nil {
		t.Fatalf("SetStrictPilotEnrollmentPaused resume: %v", err)
	}
	if resumed.EnrollmentPaused {
		t.Fatalf("resumed EnrollmentPaused = true, want false")
	}
}

func TestHasStrictReviewContinuityAndDiagnosticsHoldFields(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpenAt(t, t.TempDir())
	strictPR := "https://github.com/acme/ledger-repo/pull/47"
	legacyPR := "https://github.com/acme/ledger-repo/pull/48"

	has, err := s.HasStrictReviewContinuity(ctx, legacyPR)
	if err != nil || has {
		t.Fatalf("fresh legacy PR continuity = (%v, %v), want false/nil", has, err)
	}

	fixture := seedLedgerRun(t, s, "diag", strictPR, strings.Repeat("b", 40), false)
	input := ledgerCommitInput(t, fixture, "", false)
	input.Assessment.Consistency = reviewcontract.ConsistencyUncertain
	heldFinding := storageTestFinding()
	heldFinding.Disposition = reviewcontract.ApprovalHold
	heldFinding.EvidenceStrength = reviewcontract.EvidenceAnchoredIncomplete
	heldFinding.Claim.UncertaintyReason = "The current witness is incomplete."
	input.Assessment.Findings = []reviewcontract.Finding{heldFinding}
	input.Assessment.Uncertainty = []string{"trusted_receipt_unavailable"}
	if fixture.run.ReviewPlan != nil {
		plan := *fixture.run.ReviewPlan
		plan.CoverageOutcome = domain.ReviewPlanCoverageHeld
		input.Run.ReviewPlan = &plan
	}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatalf("CommitReviewFindingAssessment hold: %v", err)
	}

	has, err = s.HasStrictReviewContinuity(ctx, strictPR)
	if err != nil || !has {
		t.Fatalf("strict PR continuity after ledger commit = (%v, %v), want true/nil", has, err)
	}

	run, found, err := s.GetReviewRun(ctx, fixture.run.ID)
	if err != nil || !found {
		t.Fatalf("GetReviewRun: found=%v err=%v", found, err)
	}
	diag, err := s.GetReviewRunDiagnostics(ctx, run)
	if err != nil {
		t.Fatalf("GetReviewRunDiagnostics: %v", err)
	}
	if !diag.ReviewHoldActive || diag.HoldReason == "" {
		t.Fatalf("hold diagnostics = active:%v reason:%q", diag.ReviewHoldActive, diag.HoldReason)
	}
}
