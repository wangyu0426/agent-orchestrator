package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestCommitReviewFindingAssessmentIsAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	fixture := seedLedgerRun(t, s, "atomic", "https://github.com/acme/ledger-repo/pull/41", strings.Repeat("a", 40), false)
	input := ledgerCommitInput(t, fixture, "changes_requested", false)
	input.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	receipt, replay, err := s.CommitReviewFindingAssessment(ctx, input)
	if err != nil || replay || receipt == "" {
		t.Fatalf("commit assessment: receipt=%q replay=%v err=%v", receipt, replay, err)
	}
	ledger, found, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil || !found || ledger.Revision != 1 || len(ledger.Findings) != 1 || ledger.LegacyHistoryUnknown {
		t.Fatalf("committed ledger = %+v found=%v err=%v", ledger, found, err)
	}
	policyJSON, err := json.Marshal(input.Authority.Policy)
	if err != nil || ledger.PolicyJSON != string(policyJSON) {
		t.Fatalf("persisted pinned policy = %q, want %q (marshal error %v)", ledger.PolicyJSON, policyJSON, err)
	}
	var finding reviewledger.Finding
	for _, finding = range ledger.Findings {
		break
	}
	if finding.ID == "" || !strings.HasPrefix(finding.ID, "finding-") || finding.Origin != reviewcontract.OriginFirstPass {
		t.Fatalf("new finding identity/origin = %+v", finding)
	}
	run, ok, err := s.GetReviewRun(ctx, fixture.run.ID)
	if err != nil || !ok || run.Status != domain.ReviewRunComplete || run.Verdict != domain.VerdictChangesRequested {
		t.Fatalf("run result = %+v ok=%v err=%v", run, ok, err)
	}
	page, err := s.ListReviewFindingTransitions(ctx, fixture.run.PRURL, 1, nil)
	if err != nil || len(page.Items) != 1 || !page.HasMore || page.Items[0].Actor != "reviewer:codex" ||
		page.NextCursor == nil || page.Items[0].BaseSHA != fixture.run.EvidencePlan.BaseSHA || page.Items[0].HeadSHA != fixture.run.TargetSHA {
		t.Fatalf("bounded history page = %+v err=%v", page, err)
	}
	older, err := s.ListReviewFindingTransitions(ctx, fixture.run.PRURL, 1, page.NextCursor)
	if err != nil || len(older.Items) != 1 || older.HasMore || older.Items[0].LedgerRevision != page.Items[0].LedgerRevision ||
		older.Items[0].Ordinal >= page.Items[0].Ordinal {
		t.Fatalf("older history page = %+v err=%v", older, err)
	}
	if _, replay, err := s.CommitReviewFindingAssessment(ctx, input); err != nil || !replay {
		t.Fatalf("same submission replay: replay=%v err=%v", replay, err)
	}
	changed := input
	changed.Body = "same run, conflicting result body"
	if _, _, err := s.CommitReviewFindingAssessment(ctx, changed); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("conflicting replay error = %v", err)
	}

	rollback := seedLedgerRun(t, s, "rollback", "https://github.com/acme/ledger-repo/pull/42", strings.Repeat("b", 40), false)
	rollbackInput := ledgerCommitInput(t, rollback, "changes_requested", false)
	rollbackInput.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+failureStorePragmas)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, `UPDATE pr_review_finding SET origin = 'late_discovery' WHERE id = ?`, finding.ID); err == nil {
		t.Fatal("immutable finding origin was updated")
	}
	if _, err := raw.ExecContext(ctx, `UPDATE pr_review_finding_transition SET reason = 'rewritten' WHERE run_id = ?`, fixture.run.ID); err == nil {
		t.Fatal("append-only transition history was updated")
	}
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER fail_ledger_result BEFORE UPDATE ON review_run
		WHEN OLD.id = 'run-rollback' BEGIN SELECT RAISE(ABORT, 'injected result failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, rollbackInput); err == nil {
		t.Fatal("injected run result failure was ignored")
	}
	rolledBack, found, err := s.GetReviewFindingLedger(ctx, rollback.run.PRURL)
	if err != nil || found || rolledBack.Revision != 0 {
		t.Fatalf("ledger survived failed result write: %+v found=%v err=%v", rolledBack, found, err)
	}
	var submissions int
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM pr_review_finding_submission WHERE run_id = ?`, rollback.run.ID).Scan(&submissions); err != nil || submissions != 0 {
		t.Fatalf("submission rows after rollback = %d err=%v", submissions, err)
	}
}

func TestReviewFindingLedgerFailsClosedOnUnreadableStoredProfileHistory(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	fixture := seedLedgerRun(t, s, "corrupt-profile-history", "https://github.com/acme/ledger-repo/pull/47", strings.Repeat("e", 40), false)
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+failureStorePragmas)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, `UPDATE review_run SET review_evidence_json = ? WHERE id = ?`, `{"strictPlanDigest":`, fixture.run.ID); err != nil {
		t.Fatal(err)
	}
	ledger, found, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err == nil || found {
		t.Fatalf("unreadable profile history returned ledger=%+v found=%v err=%v, want fail closed", ledger, found, err)
	}
}

func TestDecisionHistoryAndAllowanceReservationUseLedgerCAS(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	fixture := seedLedgerRun(t, s, "decision", "https://github.com/acme/ledger-repo/pull/43", strings.Repeat("c", 40), false)
	input := ledgerCommitInput(t, fixture, "changes_requested", false)
	input.Assessment.Findings = []reviewcontract.Finding{storageTestFinding(), storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatal(err)
	}
	ledger, _, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	var findingIDs []string
	for id := range ledger.Findings {
		findingIDs = append(findingIDs, id)
	}
	sort.Strings(findingIDs)
	if len(findingIDs) != 2 {
		t.Fatalf("stored findings = %v, want two", findingIDs)
	}
	payload := []byte(`{"findingIds":["` + findingIDs[0] + `","` + findingIDs[1] + `"],"decision":"confirm or resolve"}`)
	requestInput := reviewledger.DecisionRequestInput{ExpectedRevision: ledger.Revision, TargetSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest, Payload: payload,
		DecisionBasisJSON: `{"basis":"grouped owner decision"}`}
	request, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput)
	if err != nil || replay || request.Revision != 1 {
		t.Fatalf("record owner request: %+v replay=%v err=%v", request, replay, err)
	}
	if again, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput); err != nil || !replay || again.Revision != request.Revision {
		t.Fatalf("owner request replay: %+v replay=%v err=%v", again, replay, err)
	}
	ledger, _, _ = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	ownerInput := reviewledger.OwnerDispositionInput{DispositionID: "owner-decision-1", FindingID: findingIDs[0],
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: ledger.Revision,
		TargetSHA: ledger.TargetSHA, CurrentHeadSHA: ledger.TargetSHA, PolicyOwnerID: ledger.PolicyOwnerID,
		PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest, CoverageRevision: ledger.CoverageRevision,
		PlanDigest: ledger.PlanDigest, Disposition: "confirmed", Evidence: []reviewcontract.EvidenceReference{
			storageTestSpan("owner-evidence", ledger.TargetSHA, reviewcontract.EvidenceOutput, 60)},
		DecisionBasisJSON: `{"basis":"reviewed current evidence"}`, Reason: "Confirmed against the current head.",
		Actor: "project-owner", Now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	disposition, replay, err := s.ApplyReviewFindingOwnerDisposition(ctx, fixture.run.PRURL, ownerInput)
	if err != nil || replay || disposition.LedgerRevision != ledger.Revision+1 {
		t.Fatalf("owner disposition: %+v replay=%v err=%v", disposition, replay, err)
	}
	if _, replay, err := s.ApplyReviewFindingOwnerDisposition(ctx, fixture.run.PRURL, ownerInput); err != nil || !replay {
		t.Fatalf("owner disposition replay: replay=%v err=%v", replay, err)
	}
	conflictingOwnerInput := ownerInput
	conflictingOwnerInput.Reason = "A different owner decision reused the same ID."
	if _, _, err := s.ApplyReviewFindingOwnerDisposition(ctx, fixture.run.PRURL, conflictingOwnerInput); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("conflicting owner disposition error = %v", err)
	}
	ledger, _, _ = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	secondOwnerInput := ownerInput
	secondOwnerInput.DispositionID, secondOwnerInput.FindingID = "owner-decision-2", findingIDs[1]
	secondOwnerInput.ExpectedRevision = ledger.Revision
	if _, replay, err := s.ApplyReviewFindingOwnerDisposition(ctx, fixture.run.PRURL, secondOwnerInput); err != nil || replay {
		t.Fatalf("second grouped owner decision: replay=%v err=%v", replay, err)
	}

	ledger, _, _ = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	reservation := reviewledger.AdmissionInput{ReservationID: "packet-reservation-1", AllowanceID: "late-packet",
		Ordinal: 1, ConfiguredLimit: 4, RunID: fixture.run.ID, TargetSHA: ledger.TargetSHA, CurrentHeadSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest, PacketDigest: strings.Repeat("d", 64), ExpectedRevision: ledger.Revision}
	admission, replay, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, reservation)
	if err != nil || replay || admission.Ordinal != 1 {
		t.Fatalf("reserve first allowance: %+v replay=%v err=%v", admission, replay, err)
	}
	changedRetry := reservation
	changedRetry.TargetSHA, changedRetry.CurrentHeadSHA, changedRetry.PolicyRevision = strings.Repeat("e", 40), strings.Repeat("e", 40), "new-policy"
	if got, replay, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, changedRetry); err != nil || !replay || got.ReservationID != admission.ReservationID {
		t.Fatalf("reservation retry after head/policy change: %+v replay=%v err=%v", got, replay, err)
	}
	ledger, _, _ = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	outOfOrder := reservation
	outOfOrder.ReservationID, outOfOrder.Ordinal, outOfOrder.ExpectedRevision = "packet-reservation-4", 4, ledger.Revision
	if _, _, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, outOfOrder); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("out-of-order allowance error = %v", err)
	}
	second := reservation
	second.ReservationID, second.Ordinal, second.ExpectedRevision = "packet-reservation-2", 2, ledger.Revision
	second.PacketDigest = strings.Repeat("f", 64)
	if _, _, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, second); err != nil {
		t.Fatalf("second configured use: %v", err)
	}
	ledger, _, err = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	independentAllowance := reservation
	independentAllowance.ReservationID = "other-allowance-reservation-1"
	independentAllowance.AllowanceID = "other-allowance"
	independentAllowance.Ordinal = 1
	independentAllowance.ConfiguredLimit = 1
	independentAllowance.PacketDigest = reservation.PacketDigest
	independentAllowance.ExpectedRevision = ledger.Revision
	if got, replay, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, independentAllowance); err != nil || replay ||
		got.AllowanceID != independentAllowance.AllowanceID || got.Ordinal != 1 {
		t.Fatalf("independent allowance ordinal: %+v replay=%v err=%v", got, replay, err)
	}
}

func TestReviewFindingAdmissionIdentityAndReplaySurviveRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlitetest.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	fixture := seedLedgerRun(t, s, "admission-replay", "https://github.com/acme/ledger-repo/pull/41", strings.Repeat("a", 40), false)
	commit := ledgerCommitInput(t, fixture, "changes_requested", false)
	commit.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, commit); err != nil {
		t.Fatal(err)
	}
	ledger, _, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	reservation := reviewledger.AdmissionInput{ReservationID: "packet-reservation-a", AllowanceID: "late-packet",
		Ordinal: 1, ConfiguredLimit: 4, RunID: fixture.run.ID, TargetSHA: ledger.TargetSHA, CurrentHeadSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest,
		PacketDigest: strings.Repeat("d", 64), ExpectedRevision: ledger.Revision}
	var wg sync.WaitGroup
	admissions := make([]reviewledger.Admission, 2)
	replays := make([]bool, 2)
	errs := make([]error, 2)
	for i := range admissions {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			admissions[i], replays[i], errs[i] = s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, reservation)
		}(i)
	}
	wg.Wait()
	created, replayed := 0, 0
	for i := range admissions {
		if errs[i] != nil {
			t.Fatalf("concurrent reservation %d: %v", i, errs[i])
		}
		if admissions[i].Revision != ledger.Revision+1 || admissions[i].ReservationID != reservation.ReservationID {
			t.Fatalf("concurrent reservation %d lost its original receipt: %+v", i, admissions[i])
		}
		if replays[i] {
			replayed++
		} else {
			created++
		}
	}
	if created != 1 || replayed != 1 {
		t.Fatalf("concurrent exact retry outcomes: created=%d replayed=%d", created, replayed)
	}
	first := admissions[0]
	alias := reservation
	alias.ReservationID, alias.Ordinal, alias.ExpectedRevision = "packet-reservation-b", 2, first.Revision
	if _, _, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, alias); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("same packet with another reservation ID error = %v", err)
	}
	conflicting := reservation
	conflicting.PacketDigest = strings.Repeat("e", 64)
	if _, _, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, conflicting); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("reservation ID with different packet error = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.OpenPreMigrated(dataDir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	replayedAdmission, replay, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, reservation)
	if err != nil || !replay || replayedAdmission.ReservationID != first.ReservationID || replayedAdmission.Revision != first.Revision {
		t.Fatalf("replay after restart: %+v replay=%v err=%v; original=%+v", replayedAdmission, replay, err, first)
	}
}

func TestGroupedOwnerRequestReplayAndRenewalAtCurrentRevision(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	fixture := seedLedgerRun(t, s, "request-renewal", "https://github.com/acme/ledger-repo/pull/41", strings.Repeat("b", 40), false)
	commit := ledgerCommitInput(t, fixture, "changes_requested", false)
	commit.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, commit); err != nil {
		t.Fatal(err)
	}
	ledger, _, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	var findingID string
	for findingID = range ledger.Findings {
		break
	}
	requestInput := reviewledger.DecisionRequestInput{ExpectedRevision: ledger.Revision, TargetSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest,
		Payload:           []byte(`{"findingIds":["` + findingID + `"],"decision":"resolve"}`),
		DecisionBasisJSON: `{"basis":"reviewed current evidence"}`}
	first, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput)
	if err != nil || replay || first.ExpectedRevision != ledger.Revision {
		t.Fatalf("first grouped request: %+v replay=%v err=%v", first, replay, err)
	}
	if got, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput); err != nil || !replay || got.Revision != first.Revision {
		t.Fatalf("exact grouped request replay: %+v replay=%v err=%v", got, replay, err)
	}
	conflictingBasis := requestInput
	conflictingBasis.DecisionBasisJSON = `{"basis":"a different decision"}`
	if _, _, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, conflictingBasis); !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("same CAS revision with different basis error = %v", err)
	}

	intervening := seedLedgerRun(t, s, "request-renewal-next", fixture.run.PRURL, fixture.run.TargetSHA, false)
	intervening.authority.PlanDigest = ledger.PlanDigest
	intervening.authority.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: findingID,
		RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking}}
	assessment := ledgerCommitInput(t, intervening, "changes_requested", false)
	assessment.ExpectedRevision = ledger.Revision + 1
	assessment.Assessment.Prior = []reviewcontract.PriorFinding{{ID: findingID, Transition: reviewcontract.PriorRetained,
		Reason: "The obligation remains outstanding."}}
	updatedFinding := storageTestFinding()
	updatedFinding.ID, updatedFinding.PriorID = findingID, findingID
	assessment.Assessment.Findings = []reviewcontract.Finding{updatedFinding}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, assessment); err != nil {
		t.Fatalf("intervening same-lineage assessment: %v", err)
	}
	if got, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput); err != nil || !replay || got.Revision != first.Revision {
		t.Fatalf("old exact request retry after assessment: %+v replay=%v err=%v", got, replay, err)
	}
	ledger, _, err = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	renewedInput := requestInput
	renewedInput.ExpectedRevision = ledger.Revision
	renewed, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, renewedInput)
	if err != nil || replay || renewed.Revision != first.Revision+1 || renewed.ExpectedRevision != ledger.Revision {
		t.Fatalf("renew grouped request after assessment: %+v replay=%v err=%v", renewed, replay, err)
	}
	if got, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput); err != nil || !replay || got.Revision != first.Revision {
		t.Fatalf("old request replay after renewal: %+v replay=%v err=%v", got, replay, err)
	}
	if got, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, renewedInput); err != nil || !replay || got.Revision != renewed.Revision {
		t.Fatalf("renewed request exact replay: %+v replay=%v err=%v", got, replay, err)
	}
}

func TestHistoricalFindingsDoNotLockOutAssessmentOrOwnerDecision(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlitetest.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	prURL := "https://github.com/acme/ledger-repo/pull/41"
	fixture := seedLedgerRun(t, s, "historical-bound", prURL, strings.Repeat("c", 40), false)
	commit := ledgerCommitInput(t, fixture, "changes_requested", false)
	commit.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, commit); err != nil {
		t.Fatal(err)
	}
	ledger, _, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil {
		t.Fatal(err)
	}
	var outstandingID string
	for outstandingID = range ledger.Findings {
		break
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+failureStorePragmas)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := func() error {
		insert, err := tx.PrepareContext(ctx, `INSERT INTO pr_review_finding (
			id, provider, host, repository, pr_number, origin, origin_run_id, origin_head_sha,
			origin_policy_owner_id, origin_policy_revision, origin_policy_digest, rule_id, state, disposition,
			finding_json, evidence_json, resolution_evidence_json, previous_finding_id, recurrence_count,
			latest_run_id, latest_head_sha, latest_policy_revision, latest_policy_digest, updated_at
		) VALUES (?, ?, ?, ?, ?, 'first_pass', ?, ?, ?, ?, ?, ?, 'resolved', 'blocking', '{}', '[]', '[]', '', 0, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insert.Close()
		for i := 0; i < 501; i++ {
			id := fmt.Sprintf("history-%04d", i)
			if _, err := insert.ExecContext(ctx, id, ledger.Key.Provider, ledger.Key.Host, ledger.Key.Repository, ledger.Key.Number,
				fixture.run.ID, fixture.run.TargetSHA, ledger.PolicyOwnerID, ledger.PolicyRevision, ledger.PolicyDigest,
				string(reviewcontract.RuleAcceptanceViolation), fixture.run.ID, fixture.run.TargetSHA,
				ledger.PolicyRevision, ledger.PolicyDigest, "2000-01-01 00:00:00"); err != nil {
				return fmt.Errorf("insert historical finding %s: %w", id, err)
			}
		}
		return nil
	}(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	ledger, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledger.FindingCount != 502 || !ledger.FindingsTruncated || len(ledger.Findings) != reviewledger.MaxFindingsInPlanContext {
		t.Fatalf("bounded ledger view = count:%d truncated:%v findings:%d found:%v err:%v",
			ledger.FindingCount, ledger.FindingsTruncated, len(ledger.Findings), found, err)
	}
	if _, ok := ledger.Findings[outstandingID]; !ok {
		t.Fatalf("outstanding finding %q was omitted from bounded context", outstandingID)
	}
	if _, ok := ledger.Findings["history-0500"]; ok {
		t.Fatal("oldest historical finding unexpectedly occupied bounded context")
	}
	run, found, err := s.GetReviewRun(ctx, fixture.run.ID)
	if err != nil || !found {
		t.Fatalf("get run for bounded diagnostics: found=%v err=%v", found, err)
	}
	diagnostics, err := s.GetReviewRunDiagnostics(ctx, run)
	if err != nil || diagnostics.LedgerState != "recorded" || !diagnostics.FindingHistoryTruncated ||
		diagnostics.OutstandingFindings != 1 || diagnostics.FindingStates.Open != 1 || diagnostics.FindingStates.Resolved != 501 {
		t.Fatalf("bounded diagnostics = %+v err=%v", diagnostics, err)
	}
	historical, found, err := s.GetReviewFindingByID(ctx, prURL, "history-0500")
	if err != nil || !found || historical.State != reviewledger.StateResolved {
		t.Fatalf("explicit historical lookup = %+v found=%v err=%v", historical, found, err)
	}

	intervening := seedLedgerRun(t, s, "historical-next", prURL, fixture.run.TargetSHA, false)
	intervening.authority.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: outstandingID,
		RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking}}
	assessment := ledgerCommitInput(t, intervening, "changes_requested", false)
	assessment.ExpectedRevision = ledger.Revision
	assessment.Assessment.Prior = []reviewcontract.PriorFinding{{ID: outstandingID, Transition: reviewcontract.PriorRetained,
		Reason: "The obligation remains outstanding."}}
	updatedFinding := storageTestFinding()
	updatedFinding.ID, updatedFinding.PriorID = outstandingID, outstandingID
	assessment.Assessment.Findings = []reviewcontract.Finding{updatedFinding}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, assessment); err != nil {
		t.Fatalf("assessment with bounded historical context: %v", err)
	}
	ledger, _, err = s.GetReviewFindingLedger(ctx, prURL)
	if err != nil {
		t.Fatal(err)
	}
	requestInput := reviewledger.DecisionRequestInput{ExpectedRevision: ledger.Revision, TargetSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest,
		Payload:           []byte(`{"findingIds":["` + outstandingID + `"],"decision":"resolve"}`),
		DecisionBasisJSON: `{"basis":"verified the remaining finding"}`}
	request, replay, err := s.RecordReviewFindingDecisionRequest(ctx, prURL, requestInput)
	if err != nil || replay {
		t.Fatalf("owner request with bounded history: %+v replay=%v err=%v", request, replay, err)
	}
	ledger, _, err = s.GetReviewFindingLedger(ctx, prURL)
	if err != nil {
		t.Fatal(err)
	}
	ownerInput := reviewledger.OwnerDispositionInput{DispositionID: "resolve-after-history-bound", FindingID: outstandingID,
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: ledger.Revision,
		TargetSHA: ledger.TargetSHA, CurrentHeadSHA: ledger.TargetSHA, PolicyOwnerID: ledger.PolicyOwnerID,
		PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest, CoverageRevision: ledger.CoverageRevision,
		PlanDigest: ledger.PlanDigest, Disposition: "resolved", Evidence: []reviewcontract.EvidenceReference{
			storageTestSpan("history-owner-evidence", ledger.TargetSHA, reviewcontract.EvidenceOutput, 60)},
		DecisionBasisJSON: `{"basis":"verified the remaining finding"}`, Reason: "The remaining blocker is repaired.",
		Actor: "project-owner", Now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	if _, replay, err := s.ApplyReviewFindingOwnerDisposition(ctx, prURL, ownerInput); err != nil || replay {
		t.Fatalf("owner disposition with bounded history: replay=%v err=%v", replay, err)
	}
	resolved, found, err := s.GetReviewFindingByID(ctx, prURL, outstandingID)
	if err != nil || !found || resolved.State != reviewledger.StateResolved {
		t.Fatalf("remaining finding after owner decision = %+v found=%v err=%v", resolved, found, err)
	}
	retainedHistory, found, err := s.GetReviewFindingByID(ctx, prURL, "history-0500")
	if err != nil || !found || retainedHistory.State != reviewledger.StateResolved {
		t.Fatalf("historical finding after assessment/decision = %+v found=%v err=%v", retainedHistory, found, err)
	}
}

func TestOwnerDispositionKeepsAssessmentHoldFenceUntilCompleteRecheck(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	fixture := seedLedgerRun(t, s, "hold-disposition", "https://github.com/acme/ledger-repo/pull/47", strings.Repeat("7", 40), false)
	input := ledgerCommitInput(t, fixture, "", false)
	assessment := input.Assessment
	assessment.Consistency = reviewcontract.ConsistencyUncertain
	finding := storageTestFinding()
	finding.Disposition, finding.EvidenceStrength = reviewcontract.ApprovalHold, reviewcontract.EvidenceAnchoredIncomplete
	finding.Claim.UncertaintyReason = "The current witness is incomplete."
	assessment.Findings = []reviewcontract.Finding{finding}
	assessment.Uncertainty = []string{"Could not establish complete review coverage."}
	input.Assessment = assessment
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatalf("commit assessment hold: %v", err)
	}
	ledger, found, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil || !found || !ledger.HoldActive {
		t.Fatalf("held ledger = %+v found=%v err=%v", ledger, found, err)
	}
	var findingID string
	for findingID = range ledger.Findings {
		break
	}
	requestInput := reviewledger.DecisionRequestInput{ExpectedRevision: ledger.Revision, TargetSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest,
		Payload:           []byte(`{"findingIds":["` + findingID + `"],"decision":"resolve"}`),
		DecisionBasisJSON: `{"basis":"owner reviewed current evidence"}`}
	request, replay, err := s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, requestInput)
	if err != nil || replay {
		t.Fatalf("record owner request: %+v replay=%v err=%v", request, replay, err)
	}
	ledger, _, err = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	ownerInput := reviewledger.OwnerDispositionInput{DispositionID: "resolve-held-finding", FindingID: findingID,
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: ledger.Revision,
		TargetSHA: ledger.TargetSHA, CurrentHeadSHA: ledger.TargetSHA, PolicyOwnerID: ledger.PolicyOwnerID,
		PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest, CoverageRevision: ledger.CoverageRevision,
		PlanDigest: ledger.PlanDigest, Disposition: "resolved", Evidence: []reviewcontract.EvidenceReference{
			storageTestSpan("owner-hold-evidence", ledger.TargetSHA, reviewcontract.EvidenceOutput, 60)},
		DecisionBasisJSON: `{"basis":"owner reviewed current evidence"}`, Reason: "The specific finding is repaired.",
		Actor: "project-owner", Now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	if _, replay, err := s.ApplyReviewFindingOwnerDisposition(ctx, fixture.run.PRURL, ownerInput); err != nil || replay {
		t.Fatalf("resolve held finding: replay=%v err=%v", replay, err)
	}
	ledger, _, err = s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil || !ledger.HoldActive {
		t.Fatalf("owner disposition cleared assessment hold: ledger=%+v err=%v", ledger, err)
	}
	admission := reviewledger.AdmissionInput{ReservationID: "blocked-by-assessment-hold", AllowanceID: "late-packet",
		Ordinal: 1, ConfiguredLimit: 1, RunID: fixture.run.ID, TargetSHA: ledger.TargetSHA, CurrentHeadSHA: ledger.TargetSHA,
		PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
		CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest, PacketDigest: strings.Repeat("f", 64),
		ExpectedRevision: ledger.Revision}
	if _, _, err := s.ReserveReviewFindingAdmission(ctx, fixture.run.PRURL, admission); !errors.Is(err, reviewledger.ErrInvalid) {
		t.Fatalf("assessment-wide hold did not fence admission: %v", err)
	}
}

func TestHeldFindingSurvivesStoreRestartWithoutVerdictDebit(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlitetest.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	fixture := seedLedgerRun(t, s, "hold", "https://github.com/acme/ledger-repo/pull/44", strings.Repeat("4", 40), true)
	input := ledgerCommitInput(t, fixture, "", true)
	assessment := input.Assessment
	assessment.Consistency = reviewcontract.ConsistencyUncertain
	finding := storageTestFinding()
	finding.Disposition, finding.EvidenceStrength = reviewcontract.ApprovalHold, reviewcontract.EvidenceAnchoredIncomplete
	finding.Claim.UncertaintyReason = "The current witness is incomplete."
	assessment.Findings = []reviewcontract.Finding{finding}
	assessment.Uncertainty = []string{"Could not verify the branch result."}
	input.Assessment = assessment
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatalf("commit hold: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.OpenPreMigrated(dataDir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ledger, found, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil || !found || !ledger.HoldActive || ledger.Revision != 1 {
		t.Fatalf("reopened hold ledger=%+v found=%v err=%v", ledger, found, err)
	}
	storedRun, ok, err := s.GetReviewRun(ctx, fixture.run.ID)
	if err != nil || !ok || storedRun.Verdict != domain.VerdictNone {
		t.Fatalf("held run=%+v ok=%v err=%v", storedRun, ok, err)
	}
	diagnostics, err := s.GetReviewRunDiagnostics(ctx, storedRun)
	if err != nil || diagnostics.TransitionStates.Held != 1 || diagnostics.Transitions.New != 1 {
		t.Fatalf("held finding transition diagnostics = %+v err=%v", diagnostics, err)
	}
	budget, err := s.GetAutoReviewRoundBudget(ctx, fixture.run.PRURL, fixture.run.TargetSHA, 3, "global")
	if err != nil || budget.RoundsUsed != 0 {
		t.Fatalf("hold spent a verdict round: %+v err=%v", budget, err)
	}
}

func TestConcurrentGroupedOwnerRequestsHaveOneCASWinner(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	fixture := seedLedgerRun(t, s, "concurrent", "https://github.com/acme/ledger-repo/pull/45", strings.Repeat("5", 40), false)
	input := ledgerCommitInput(t, fixture, "changes_requested", false)
	input.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatal(err)
	}
	ledger, _, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil {
		t.Fatal(err)
	}
	var findingID string
	for id := range ledger.Findings {
		findingID = id
	}
	makeInput := func(option string) reviewledger.DecisionRequestInput {
		return reviewledger.DecisionRequestInput{ExpectedRevision: ledger.Revision, TargetSHA: ledger.TargetSHA,
			PolicyOwnerID: ledger.PolicyOwnerID, PolicyRevision: ledger.PolicyRevision, PolicyDigest: ledger.PolicyDigest,
			CoverageRevision: ledger.CoverageRevision, PlanDigest: ledger.PlanDigest,
			Payload:           []byte(`{"findingIds":["` + findingID + `"],"option":"` + option + `"}`),
			DecisionBasisJSON: `{"basis":"concurrent owner checkpoint"}`}
	}
	inputs := []reviewledger.DecisionRequestInput{makeInput("confirm"), makeInput("resolve")}
	var wg sync.WaitGroup
	errs := make([]error, len(inputs))
	for i := range inputs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, errs[i] = s.RecordReviewFindingDecisionRequest(ctx, fixture.run.PRURL, inputs[i])
		}(i)
	}
	wg.Wait()
	winners, stale := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, reviewledger.ErrStale), errors.Is(err, reviewledger.ErrConflict):
			stale++
		default:
			t.Fatalf("unexpected concurrent request error: %v", err)
		}
	}
	if winners != 1 || stale != 1 {
		t.Fatalf("CAS outcomes: winners=%d stale=%d errors=%v", winners, stale, errs)
	}
}

func TestCommitRejectsCurrentHeadChange(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	fixture := seedLedgerRun(t, s, "stale-head", "https://github.com/acme/ledger-repo/pull/46", strings.Repeat("6", 40), false)
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: fixture.run.PRURL, SessionID: fixture.sessionID,
		Number: 46, HeadSHA: strings.Repeat("7", 40)}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	input := ledgerCommitInput(t, fixture, "changes_requested", false)
	input.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); !errors.Is(err, reviewledger.ErrStale) {
		t.Fatalf("stale head error = %v", err)
	}
	ledger, found, err := s.GetReviewFindingLedger(ctx, fixture.run.PRURL)
	if err != nil || found || ledger.Revision != 0 {
		t.Fatalf("stale commit changed ledger: %+v found=%v err=%v", ledger, found, err)
	}
}

func TestLegacyReviewHistoryRemainsUnknown(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	const prURL = "https://github.com/acme/ledger-repo/pull/47"
	legacy := seedLedgerRun(t, s, "legacy-old", prURL, strings.Repeat("8", 40), false)
	if updated, err := s.UpdateReviewRunOutcome(ctx, legacy.run.ID, domain.ReviewRunComplete,
		domain.VerdictChangesRequested, "legacy prose only", "", domain.GithubReviewStateNotPosted,
		"", "", "", "", false); err != nil || !updated {
		t.Fatalf("store legacy review history: updated=%v err=%v", updated, err)
	}
	current := seedLedgerRun(t, s, "legacy-new", prURL, strings.Repeat("9", 40), false)
	input := ledgerCommitInput(t, current, "changes_requested", false)
	input.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	if _, _, err := s.CommitReviewFindingAssessment(ctx, input); err != nil {
		t.Fatal(err)
	}
	ledger, found, err := s.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || !ledger.LegacyHistoryUnknown {
		t.Fatalf("legacy ledger history unknown=%v found=%v err=%v", ledger.LegacyHistoryUnknown, found, err)
	}
	for _, finding := range ledger.Findings {
		if finding.Origin != reviewcontract.OriginUnknown {
			t.Fatalf("legacy prose was assigned a known origin: %+v", finding)
		}
	}
}

type ledgerRunFixture struct {
	run       domain.ReviewRun
	authority reviewcontract.RunAuthority
	sessionID domain.SessionID
}

func seedLedgerRun(t *testing.T, s *sqlite.Store, suffix, prURL, head string, auto bool) ledgerRunFixture {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	projectID := "ledger-" + suffix
	if err := s.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	record := domain.SessionRecord{ProjectID: domain.ProjectID(projectID), Kind: domain.KindWorker, Harness: domain.HarnessFake,
		Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, Metadata: domain.SessionMetadata{WorkspacePath: t.TempDir()},
		CreatedAt: now, UpdatedAt: now, AutoInjectReview: true}
	session, err := s.CreateSession(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	reviewID := "review-ledger-" + suffix
	if err := s.UpsertReview(ctx, domain.Review{ID: reviewID, SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, PRURL: prURL, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	prNumber := 41
	if strings.HasSuffix(prURL, "/42") {
		prNumber = 42
	}
	if strings.HasSuffix(prURL, "/43") {
		prNumber = 43
	}
	if strings.HasSuffix(prURL, "/44") {
		prNumber = 44
	}
	if strings.HasSuffix(prURL, "/45") {
		prNumber = 45
	}
	if strings.HasSuffix(prURL, "/46") {
		prNumber = 46
	}
	if strings.HasSuffix(prURL, "/47") {
		prNumber = 47
	}
	if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: prURL, SessionID: session.ID, Number: prNumber, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	policy := storageTestPolicy()
	authority := reviewcontract.RunAuthority{Mode: reviewcontract.RunModeStrict, RunID: "run-" + suffix, TargetSHA: head,
		Policy: policy, Acceptance: append([]reviewcontract.AcceptanceClause(nil), policy.Acceptance...),
		PlanDigest: reviewcontract.TextDigest("plan/" + suffix), RequiredCoverage: []string{"component:review-ledger"}}
	run := domain.ReviewRun{ID: authority.RunID, ReviewID: reviewID, SessionID: session.ID, Harness: domain.ReviewerCodex,
		TriggerSource: domain.ReviewTriggerManual, PRURL: prURL, TargetSHA: head, Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, CreatedAt: now}
	if auto {
		run.TriggerSource = domain.ReviewTriggerAuto
	}
	run.EvidencePlan = &domain.ReviewEvidencePlan{Version: 1, RunID: run.ID, RunPRURL: prURL, PRURL: prURL,
		Provider: "github", Host: "github.com", Repository: "acme/ledger-repo", HeadRepository: "fork/ledger-repo",
		WorkspaceRepositoryPath: ".", PRNumber: prNumber, BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40),
		TargetSHA: head, TargetTreeSHA: strings.Repeat("3", 40), ArchiveSHA256: strings.Repeat("4", 64),
		SnapshotSHA256: strings.Repeat("5", 64), PatchSHA256: strings.Repeat("6", 64), EvidenceID: "evidence-" + suffix}
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	return ledgerRunFixture{run: run, authority: authority, sessionID: session.ID}
}

func ledgerCommitInput(t *testing.T, fixture ledgerRunFixture, verdict string, autoInject bool) reviewledger.CommitInput {
	t.Helper()
	pin, err := fixture.authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(fixture.authority.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	assessment := &reviewcontract.Assessment{Version: reviewcontract.Version, RunID: fixture.run.ID,
		TargetSHA: fixture.run.TargetSHA, Policy: pin, Acceptance: append([]reviewcontract.AcceptanceClause(nil), fixture.authority.Acceptance...),
		AcceptanceDigest: acceptanceDigest, PlanDigest: fixture.authority.PlanDigest, Completion: reviewcontract.CompletionComplete,
		Consistency: reviewcontract.ConsistencyChecked, Coverage: []reviewcontract.CoverageUnit{{ID: "component:review-ledger",
			Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"}}}, Evidence: []reviewcontract.EvidenceReference{
			storageTestSpan("entry", fixture.run.TargetSHA, reviewcontract.EvidenceEntry, 10),
			storageTestSpan("branch", fixture.run.TargetSHA, reviewcontract.EvidenceBranch, 20),
			storageTestSpan("output", fixture.run.TargetSHA, reviewcontract.EvidenceOutput, 30)}, Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{}}
	digest := sha256.Sum256([]byte(fixture.run.ID + fixture.run.TargetSHA))
	return reviewledger.CommitInput{Run: fixture.run, Authority: fixture.authority, Assessment: assessment, ExpectedRevision: 0,
		CoverageRevision: 1, RequestDigest: hex.EncodeToString(digest[:]), Verdict: verdict,
		CurrentPolicyRevision: fixture.authority.Policy.Revision, CurrentPolicyDigest: pin.Digest,
		DecisionBasisJSON: `{"basis":"synthetic store test"}`, GithubReviewState: domain.GithubReviewStateNotPosted,
		AutoInjectReview: autoInject}
}

func storageTestPolicy() reviewcontract.Policy {
	text := "A mandatory check rejects an invalid state."
	acceptance := reviewcontract.AcceptanceClause{ID: "AC-1", Text: text, TextSHA256: reviewcontract.TextDigest(text)}
	rules := []reviewcontract.RuleDefinition{}
	for _, id := range []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleCorrectness,
		reviewcontract.RuleRegression, reviewcontract.RuleSecurityIntegrity, reviewcontract.RuleAPIArchitecture,
		reviewcontract.RuleEssentialTests, reviewcontract.RuleMandatoryProject} {
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-selected rule " + string(id)})
	}
	return reviewcontract.Policy{Version: reviewcontract.Version, OwnerID: "project-owner", Revision: "policy-v1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig, SourceID: "project-settings/review-policy", TaskClass: "backend",
		Rules: rules, Acceptance: []reviewcontract.AcceptanceClause{acceptance},
		SupportedInputs: []reviewcontract.PolicyEntry{{ID: "go-backend", Text: "Go backend code."}},
		ExcludedInputs:  []reviewcontract.PolicyEntry{{ID: "generated", Text: "Generated code follows its source."}},
		ProtectedInvariants: []reviewcontract.PolicyEntry{{ID: "integrity", Text: "Preserve durable integrity.",
			TextSHA256: reviewcontract.TextDigest("Preserve durable integrity."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity}}},
		MandatoryRules: []reviewcontract.PolicyEntry{{ID: "thin-cli", Text: "CLI remains a daemon client.",
			TextSHA256: reviewcontract.TextDigest("CLI remains a daemon client."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleMandatoryProject}}},
		EvidenceProducers: []reviewcontract.EvidenceProducer{}, RepairBoundaries: []reviewcontract.RepairBoundary{},
		Deferrals: []reviewcontract.DeferralPolicy{{ID: "bounded-preview-deferral", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleCorrectness},
			Predicate: "The feature remains disabled by default.", Containment: "Keep the preview path disabled.",
			ExpiryEvent: "Recheck when preview support is enabled.", AccountableRole: "desktop-owner"}}, AttentionRules: []reviewcontract.AttentionRule{}}
}

func storageTestFinding() reviewcontract.Finding {
	return reviewcontract.Finding{RuleID: reviewcontract.RuleAcceptanceViolation, CoverageUnitID: "component:review-ledger",
		AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalBlocking,
		RepairAuthorization: reviewcontract.RepairNone, OwnerAttention: reviewcontract.AttentionNone,
		Obligation: reviewcontract.ObligationAcceptance, Consequence: reviewcontract.ConsequenceS4,
		Reachability: reviewcontract.ReachSupported, EvidenceStrength: reviewcontract.EvidenceCurrentStatic,
		Urgency: reviewcontract.UrgencyBeforeAcceptance, Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{Title: "The mandatory check accepts an invalid state.", Trigger: "The invalid input is passed.",
			Preconditions: "A supported caller reaches the check.", Expected: "The input is rejected.", Oracle: "The pinned acceptance clause.",
			Actual: "The check accepts the input.", Impact: "Invalid state may be stored.", Affected: "The caller using this input.",
			ConsideredGuards: "No earlier guard applies.", WhyDeferralFails: "This is a mandatory acceptance rule.",
			ProposedRepair: "Reject at the shared boundary.", RepairBoundary: "Local input validation.", Verification: "Add a rejecting case."},
		EvidenceIDs: []string{"entry", "branch", "output"}}
}

func storageTestSpan(id, head string, role reviewcontract.EvidenceRole, line int) reviewcontract.EvidenceReference {
	return reviewcontract.EvidenceReference{ID: id, Kind: reviewcontract.EvidenceSourceSpan, Role: role, HeadSHA: head,
		Path: "backend/internal/storage/sqlite/store/review_finding_ledger.go", BlobSHA: strings.Repeat("7", 40),
		StartLine: line, EndLine: line + 2, ContentSHA256: "sha256:" + strings.Repeat("8", 64)}
}

func TestFullAdmissionCommitsNativeEffectsOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   int
		handoff string
	}{
		{"last round", 1, "round_limit_exhausted"},
		{"disputed", 2, ""},
		{"rework", 3, "pending"},
		{"approval", 3, "not_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.limit
			ctx := context.Background()
			dir := t.TempDir()
			s := sqlitetest.MustOpenAt(t, dir)
			fixture := seedLedgerRun(t, s, "full", "https://github.com/acme/ledger-repo/pull/41", strings.Repeat("a", 40), false)
			run := &fixture.run
			run.ID = "strict"
			run.TriggerSource = domain.ReviewTriggerAuto
			run.TargetSHA = strings.Repeat("b", 40)
			run.EvidencePlan.RunID, run.EvidencePlan.TargetSHA = run.ID, run.TargetSHA
			fixture.authority.RunID, fixture.authority.TargetSHA = run.ID, run.TargetSHA
			repair := storageTestSpan("repair", run.TargetSHA, reviewcontract.EvidenceRepair, 40)
			fixture.authority.Policy.RepairBoundaries = []reviewcontract.RepairBoundary{{ID: "local", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation}, PathPatterns: []string{repair.Path}, MaxFiles: 1, MaxChangedLines: 3, Verification: "verify"}}
			policyPin, err := fixture.authority.Policy.Pin()
			if err != nil {
				t.Fatal(err)
			}
			run.ReviewPlan = &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFull,
				BaseSHA: run.EvidencePlan.BaseSHA, MergeBaseSHA: run.EvidencePlan.MergeBaseSHA, TargetSHA: run.TargetSHA,
				PolicyHash: policyPin.Digest, CoverageOutcome: domain.ReviewPlanCoveragePending}
			if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: run.PRURL, SessionID: run.SessionID, Number: 41, HeadSHA: run.TargetSHA}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
				t.Fatal(err)
			}
			in := ledgerCommitInput(t, fixture, "", true)
			in.Body = "raw summary"
			owner := reviewauthority.NewProvider(s, nil)
			session, found, err := s.GetSession(ctx, run.SessionID)
			if err != nil || !found {
				t.Fatalf("read full review session: found=%v err=%v", found, err)
			}
			if _, err := owner.RegisterOwnerPolicy(ctx, string(session.ProjectID), in.Authority.Policy.SourceID, in.Authority.Policy, "", "owner approved full review test policy"); err != nil {
				t.Fatalf("register full review owner policy: %v", err)
			}
			in.Run.StrictPlanDigest = reviewledger.FullPlanDigest(in)
			in.Authority.PlanDigest, in.Assessment.PlanDigest = in.Run.StrictPlanDigest, in.Run.StrictPlanDigest
			in.Run.AssessmentAuthority = &in.Authority
			in.CurrentPolicyRevision = in.Authority.Policy.Revision
			f := storageTestFinding()
			f.RepairAuthorization, f.RepairBoundaryID = reviewcontract.RepairBounded, "local"
			f.RepairScope = &reviewcontract.RepairScope{Files: []string{repair.Path}, ChangedLines: 1}
			f.EvidenceIDs = append(f.EvidenceIDs, "repair")
			advisory := storageTestFinding()
			advisory.RuleID, advisory.Obligation, advisory.AcceptanceClauseID, advisory.Disposition = reviewcontract.RuleCorrectness, reviewcontract.ObligationOptionalGoal, "", reviewcontract.ApprovalAdvisory
			advisory.Claim = reviewcontract.SemanticClaim{Title: "Optional polish"}
			in.Assessment.Findings = []reviewcontract.Finding{f, advisory}
			in.Assessment.Evidence = append(in.Assessment.Evidence, repair)
			if tc.handoff == "not_required" {
				in.Assessment.Findings = []reviewcontract.Finding{advisory}
			}
			raw, _ := json.Marshal(in.Assessment)
			in.Full = &reviewledger.FullRecord{Scope: "full", VerifiedAssessment: reviewcontract.TextDigest(string(raw)),
				QualificationVersion: 1, EvidencePlanID: in.Run.EvidencePlan.EvidenceID, PolicyDigest: in.Assessment.Policy.Digest,
				VerifiedCoverage: append([]string(nil), in.Authority.RequiredCoverage...),
				Witnesses:        []reviewledger.Witness{{Key: "one", Material: true}, {Key: "two"}}, At: time.Now().UTC(), Reviewer: "reviewer[bot]", Author: "worker[bot]"}
			for _, ref := range in.Assessment.Evidence {
				encoded, _ := json.Marshal(ref)
				in.Full.VerifiedEvidence = append(in.Full.VerifiedEvidence, reviewledger.EvidenceQualification{ID: ref.ID, Digest: reviewcontract.TextDigest(string(encoded))})
			}
			if tc.handoff == "not_required" {
				in.Full.Witnesses = in.Full.Witnesses[1:]
			}
			if limit == 2 {
				in.Full.Witnesses[0].Disputed = true
			}
			in.Full = func() *reviewledger.FullRecord { sealed := reviewledger.SealFullRecord(*in.Full); return &sealed }()
			if _, ok, reason, err := s.TryInsertAutomaticReviewRun(ctx, in.Run, limit, "project"); err != nil || !ok {
				t.Fatalf("reserve %s %v", reason, err)
			}
			if _, err := owner.PinRun(ctx, in.Run.ID, string(session.ProjectID), in.Authority.Policy.SourceID); err != nil {
				t.Fatalf("pin full review owner authority: %v", err)
			}
			if _, err := s.CommitNativeReviewVerdict(ctx, in.Run); err == nil {
				t.Fatal("legacy bypass")
			}
			receipt, replay, err := s.CommitReviewFindingAssessment(ctx, in)
			if err != nil || replay {
				t.Fatalf("commit %v replay %v", err, replay)
			}
			in.Verdict = "approved"
			in.Body = "ignored on retry"
			if again, replay, err := s.CommitReviewFindingAssessment(ctx, in); err != nil || !replay || again != receipt {
				t.Fatalf("replay %v %v", replay, err)
			}
			saved, _, err := s.GetReviewRun(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantCoverageOutcome := domain.ReviewPlanCoverageComplete
			if tc.limit == 2 {
				wantCoverageOutcome = domain.ReviewPlanCoverageHeld
			}
			if saved.ReviewPlan == nil || saved.ReviewPlan.CoverageOutcome != wantCoverageOutcome {
				t.Fatalf("durable review plan outcome = %+v, want %q", saved.ReviewPlan, wantCoverageOutcome)
			}
			db := openRawDB(t, dir)
			if count := countRows(t, db, "SELECT count(*) FROM review_run_shadow_evaluation"); count != 0 {
				t.Fatalf("strict full verdict recorded a legacy shadow missingness row: %d", count)
			}
			legacy := in.Run
			legacy.StrictPlanDigest = ""
			legacy.AssessmentAuthority = nil
			legacy.ReviewPlan = nil
			legacy.ID = "legacy"
			if _, ok, _, err := s.TryInsertAutomaticReviewRun(ctx, legacy, 3, "project"); ok || !errors.Is(err, reviewledger.ErrConflict) {
				t.Fatalf("unsafe rollback %v", err)
			}
			if limit == 2 {
				ledger, _, err := s.GetReviewFindingLedger(ctx, run.PRURL)
				if err != nil || !ledger.HoldActive || ledger.OwnerRequestRevision != 1 || ledger.CoverageRevision != 0 || saved.Verdict != "" || saved.GithubReviewEvent != "" {
					t.Fatalf("hold %v %d %d %v", ledger.HoldActive, ledger.OwnerRequestRevision, ledger.CoverageRevision, err)
				}
				if _, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledger); err != nil || found {
					t.Fatalf("held review was eligible as an accepted baseline: found=%v err=%v", found, err)
				}
				budget, err := s.GetStoredAutoReviewRoundBudget(ctx, run.PRURL, run.TargetSHA)
				if err != nil || budget.RoundsUsed != 0 {
					t.Fatalf("held debit %+v %v", budget, err)
				}
				return
			}
			ledger, found, err := s.GetReviewFindingLedger(ctx, run.PRURL)
			if err != nil || !found {
				t.Fatalf("read accepted review ledger: found=%v err=%v", found, err)
			}
			baseline, found, err := s.GetLatestAcceptedReviewBaseline(ctx, ledger)
			if err != nil || !found || baseline.ID != run.ID || baseline.ReviewPlan == nil || baseline.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageComplete {
				t.Fatalf("accepted coverage baseline=%+v found=%v err=%v", baseline, found, err)
			}
			if !saved.AutoInjectReview || saved.WorkerHandoff != tc.handoff {
				t.Errorf("auto-inject=%v handoff=%q, want true and %q", saved.AutoInjectReview, saved.WorkerHandoff, tc.handoff)
			}
			if tc.handoff == "not_required" {
				if saved.GithubReviewEvent != "APPROVE" || countRows(t, db, "SELECT count(*) FROM pr_review_finding_admission WHERE run_id=?", run.ID) != 0 {
					t.Fatal("expected approval without reservations")
				}
				return
			}
			checkRepairReservations(t, db, run.ID, "initial")
			if saved.GithubReviewEvent != "REQUEST_CHANGES" || strings.Contains(saved.Body, "raw summary") {
				t.Fatalf("unexpected result %+v %v", saved, err)
			}
			feedback, err := s.FullReviewFeedback(ctx, saved)
			if err != nil || (feedback != "") != (limit > 1) || strings.Contains(feedback, "raw summary") {
				t.Fatalf("feedback %q %v", feedback, err)
			}
			provider := &fullProvider{t: t}
			deliveries := 0
			if limit > 1 {
				withoutController := reviewsvc.New(nil, s, reviewsvc.WithNativeReviewSubmitter(provider))
				if err := withoutController.ReconcileNativeReviews(ctx, true); err != nil || provider.calls != 0 {
					t.Fatalf("published before handoff attempt: calls=%d err=%v", provider.calls, err)
				}
			}
			for range 2 {
				svc := reviewsvc.New(nil, s, reviewsvc.WithNativeReviewSubmitter(provider), reviewsvc.WithReviewPolicyRunProvider(owner), reviewsvc.WithNativeReviewHandoff(func(ctx context.Context, r domain.ReviewRun, msg string, admit func(context.Context, bool) error) (string, error) {
					if err := admit(ctx, false); err != nil {
						return "", err
					}
					if provider.calls != 0 || strings.Contains(msg, "Optional polish") || !strings.Contains(msg, "finding-") || !strings.Contains(msg, "acceptance_violation") {
						t.Fatalf("unexpected worker feedback %q", msg)
					}
					deliveries++
					return "delivered", nil
				}))
				if err := svc.ReconcileNativeReviews(ctx, true); err != nil {
					t.Fatal(err)
				}
				if err := svc.ReconcileNativeReviews(ctx, false); err != nil {
					t.Fatal(err)
				}
			}
			if provider.calls != 2 || limit == 1 && deliveries != 0 || limit > 1 && deliveries != 1 {
				t.Fatalf("publication attempts %d deliveries %d", provider.calls, deliveries)
			}
			budget, err := s.GetStoredAutoReviewRoundBudget(ctx, run.PRURL, run.TargetSHA)
			if err != nil || budget.RoundsUsed != 1 || budget.NeedsHuman != (limit == 1) {
				t.Fatalf("budget %+v %v", budget, err)
			}
			if limit == 3 {
				checkLateFallback(t, s, in, db, owner, string(session.ProjectID))
			}
		})
	}
}

func TestLegacyAutomaticVerdictRecordsExplicitShadowMissingness(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	fixture := seedLedgerRun(t, s, "shadow-missing", "https://github.com/acme/shadow-repo/pull/41", strings.Repeat("a", 40), true)
	if updated, err := s.UpdateReviewRunResult(ctx, fixture.run.ID, domain.ReviewRunComplete, domain.VerdictApproved,
		"legacy review result", "", false); err != nil || !updated {
		t.Fatalf("record legacy automatic result: updated=%v err=%v", updated, err)
	}
	db := openRawDB(t, dir)
	if count := countRows(t, db, "SELECT count(*) FROM review_run_shadow_evaluation WHERE run_id=?", fixture.run.ID); count != 1 {
		t.Fatalf("legacy run shadow rows=%d, want one explicit missingness record", count)
	}
	var version int
	var kind, reason string
	if err := db.QueryRow(`SELECT version,kind,missing_reason FROM review_run_shadow_evaluation WHERE run_id=?`, fixture.run.ID).Scan(&version, &kind, &reason); err != nil {
		t.Fatal(err)
	}
	if version != 1 || kind != "missing" || reason != "no_server_selected_full_plan" {
		t.Fatalf("legacy shadow record version=%d kind=%q reason=%q", version, kind, reason)
	}
	run, found, err := s.GetReviewRun(ctx, fixture.run.ID)
	if err != nil || !found {
		t.Fatalf("get legacy run for diagnostics: found=%v err=%v", found, err)
	}
	diagnostics, err := s.GetReviewRunDiagnostics(ctx, run)
	if err != nil || diagnostics.AssessmentReason != "no_persisted_assessment" || diagnostics.PlanMissingReason != reason {
		t.Fatalf("legacy missingness diagnostics = %+v err=%v", diagnostics, err)
	}
}

func TestReviewRunDiagnosticsReadPersistedFactsWithoutEffects(t *testing.T) {
	ctx := context.Background()
	s := sqlitetest.MustOpen(t)
	fixture := seedLedgerRun(t, s, "diagnostics", "https://github.com/acme/ledger-repo/pull/41", strings.Repeat("a", 40), true)
	input := ledgerCommitInput(t, fixture, "changes_requested", false)
	input.Assessment.Findings = []reviewcontract.Finding{storageTestFinding()}
	input.DecisionBasisJSON = `{"Decision":{"Attention":"urgent","Reason":"late severe issue"}}`
	if _, replay, err := s.CommitReviewFindingAssessment(ctx, input); err != nil || replay {
		t.Fatalf("commit diagnostic assessment: replay=%v err=%v", replay, err)
	}
	run, found, err := s.GetReviewRun(ctx, fixture.run.ID)
	if err != nil || !found {
		t.Fatalf("get committed run: found=%v err=%v", found, err)
	}
	run.ReviewPlan = &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFullFallback,
		BaselineRunID: "baseline", BaselineSHA: strings.Repeat("b", 40), BaseSHA: strings.Repeat("1", 40),
		MergeBaseSHA: strings.Repeat("2", 40), TargetSHA: run.TargetSHA, PolicyHash: "policy-digest",
		FallbackReason: "policy_changed", CoverageOutcome: domain.ReviewPlanCoverageComplete}
	diagnostics, err := s.GetReviewRunDiagnostics(ctx, run)
	if err != nil {
		t.Fatalf("get convergence diagnostics: %v", err)
	}
	if diagnostics.AssessmentState != "recorded" || diagnostics.PlanState != "recorded" || diagnostics.PolicyDigest != "policy-digest" ||
		diagnostics.BaselineRunID != "baseline" || diagnostics.BaselineSHA != strings.Repeat("b", 40) || diagnostics.ReviewedHeadSHA != run.TargetSHA ||
		diagnostics.Mode != domain.ReviewPlanModeFullFallback || diagnostics.FallbackReason != "policy_changed" {
		t.Fatalf("run identity diagnostics = %+v", diagnostics)
	}
	if diagnostics.Transitions.New != 1 || diagnostics.BlockingFindings != 1 || diagnostics.FindingStates.Open != 1 ||
		diagnostics.RoundNumber != 1 || diagnostics.EscalationReason != "late severe issue" {
		t.Fatalf("convergence diagnostics = %+v", diagnostics)
	}
	if diagnostics.UsageEvidence.State != "missing" || diagnostics.UsageEvidence.MissingReason == "" {
		t.Fatalf("unattributed usage was not reported as missing: %+v", diagnostics.UsageEvidence)
	}
	if diagnostics.LedgerState != "recorded" || diagnostics.OutstandingFindings != 1 || diagnostics.FindingStates.Open != 1 {
		t.Fatalf("current ledger state was not reported: %+v", diagnostics)
	}
	if err := s.InsertReviewRun(ctx, domain.ReviewRun{ID: "diagnostics-older", ReviewID: fixture.run.ReviewID,
		SessionID: fixture.sessionID, Harness: fixture.run.Harness, PRURL: "http://github.com/acme/ledger-repo/pull/41",
		TargetSHA: strings.Repeat("c", 40), Status: domain.ReviewRunComplete, CreatedAt: fixture.run.CreatedAt.Add(-time.Hour)}); err != nil {
		t.Fatalf("insert older diagnostic run: %v", err)
	}
	page, hasMore, err := s.ListReviewRunDiagnosticsBySessionPR(ctx, fixture.sessionID,
		[]string{fixture.run.PRURL, "http://github.com/acme/ledger-repo/pull/41"}, "", 1)
	if err != nil || len(page) != 1 || !hasMore || page[0].RunID != fixture.run.ID {
		t.Fatalf("bounded PR diagnostic page=%+v hasMore=%v err=%v", page, hasMore, err)
	}
	page, hasMore, err = s.ListReviewRunDiagnosticsBySessionPR(ctx, fixture.sessionID,
		[]string{fixture.run.PRURL, "http://github.com/acme/ledger-repo/pull/41"}, page[0].RunID, 1)
	if err != nil || len(page) != 1 || hasMore || page[0].RunID != "diagnostics-older" {
		t.Fatalf("continued PR diagnostic page=%+v hasMore=%v err=%v", page, hasMore, err)
	}
	ledger, _, err := s.GetReviewFindingLedger(ctx, run.PRURL)
	if err != nil || ledger.Revision != 1 || len(ledger.Findings) != 1 {
		t.Fatalf("diagnostic read changed ledger state: ledger=%+v err=%v", ledger, err)
	}
}

type fullProvider struct {
	t     *testing.T
	calls int
	body  string
}

func (p *fullProvider) Validate(context.Context, githubreview.Request) (githubreview.Target, error) {
	return githubreview.Target{Author: "worker[bot]", Reviewer: "reviewer[bot]"}, nil
}
func (p *fullProvider) Submit(ctx context.Context, r githubreview.Request) (githubreview.Result, error) {
	if err := r.BeforePost(ctx); err != nil {
		return githubreview.Result{}, err
	}
	p.calls++
	if len(r.Comments) != 0 || !strings.Contains(r.Body, "Optional polish") || r.Event != githubreview.EventRequestChanges {
		p.t.Fatal("wrong provider projection")
	}
	if p.calls == 1 {
		p.body = r.Body
		return githubreview.Result{}, githubreview.ErrReviewLookupUncertain
	}
	if r.Body != p.body {
		p.t.Fatal("provider payload changed on retry")
	}
	return githubreview.Result{ID: "42", State: domain.GithubReviewStateChangesRequested, CommitSHA: r.ExpectedHeadSHA, Author: r.ExpectedReviewer}, nil
}

func checkRepairReservations(t *testing.T, db *sql.DB, runID, group string) {
	t.Helper()
	for _, allowance := range []string{group + "-packet", group + "-id"} {
		if n := countRows(t, db, "SELECT count(*) FROM pr_review_finding_admission WHERE run_id=? AND allowance_id=?", runID, allowance); n != 1 {
			t.Errorf("%s reservations after replay = %d, want 1", allowance, n)
		}
	}
}

func checkLateFallback(t *testing.T, s *sqlite.Store, in reviewledger.CommitInput, db *sql.DB, owner *reviewauthority.Provider, projectID string) {
	t.Helper()
	ctx := context.Background()
	one := 1
	in.Authority.Policy.PerPRAllowances = reviewcontract.Allowances{LateRepairPackets: &one, LateRepairFindingIDs: &one}
	currentPolicy, err := owner.Resolve(ctx, projectID, in.Authority.Policy.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	previousPolicyDigest := currentPolicy.PolicyPin.Digest
	in.Authority.Policy.Revision = "late-policy-1"
	if _, err := owner.RegisterOwnerPolicy(ctx, projectID, in.Authority.Policy.SourceID, in.Authority.Policy, previousPolicyDigest, "owner approved late repair allowance test"); err != nil {
		t.Fatal(err)
	}
	pin, err := in.Authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	in.Assessment.Policy, in.CurrentPolicyDigest = pin, pin.Digest
	in.CurrentPolicyRevision = in.Authority.Policy.Revision
	in.Assessment.Findings[0].RepairAuthorization = reviewcontract.RepairLateBounded
	for i, next := range []string{"c", "d"} {
		// A published repair spends the allowance even with worker injection off.
		in.AutoInjectReview = i != 0
		l, _, err := s.GetReviewFindingLedger(ctx, in.Run.PRURL)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l.Findings {
			if f.State == reviewledger.StateOpen {
				in.Authority.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: f.ID, Disposition: f.Disposition, RuleID: f.RuleID}}
				in.Assessment.Prior = []reviewcontract.PriorFinding{{ID: f.ID, Transition: reviewcontract.PriorResolved, Reason: "verified previous repair", EvidenceIDs: []string{"output"}}}
			}
		}
		id, head := "later-"+next, strings.Repeat(next, 40)
		in.Run.ID, in.Run.TargetSHA = id, head
		in.Run.EvidencePlan.RunID, in.Run.EvidencePlan.TargetSHA = id, head
		in.Authority.RunID, in.Authority.TargetSHA = id, head
		in.Assessment.RunID, in.Assessment.TargetSHA = id, head
		for j := range in.Assessment.Evidence {
			in.Assessment.Evidence[j].HeadSHA = head
			in.Assessment.Evidence[j].StartLine += 5
			in.Assessment.Evidence[j].EndLine += 5
		}
		in.Full.Witnesses[0].Key = next
		in.ExpectedRevision, in.CoverageRevision = l.Revision, l.CoverageRevision+1
		if in.Run.ReviewPlan != nil {
			plan := *in.Run.ReviewPlan
			plan.BaseSHA, plan.MergeBaseSHA, plan.TargetSHA = in.Run.EvidencePlan.BaseSHA, in.Run.EvidencePlan.MergeBaseSHA, head
			plan.PolicyHash, plan.CoverageOutcome = in.Assessment.Policy.Digest, domain.ReviewPlanCoveragePending
			in.Run.ReviewPlan = &plan
		}
		in.Authority.PlanDigest = ""
		in.Run.StrictPlanDigest = ""
		in.Run.StrictPlanDigest = reviewledger.FullPlanDigest(in)
		in.Authority.PlanDigest, in.Assessment.PlanDigest = in.Run.StrictPlanDigest, in.Run.StrictPlanDigest
		in.Run.AssessmentAuthority = &in.Authority
		data, _ := json.Marshal(in.Assessment)
		in.Full.VerifiedAssessment = reviewcontract.TextDigest(string(data))
		in.Full.PolicyDigest = in.Assessment.Policy.Digest
		in.Full.VerifiedEvidence = nil
		for _, ref := range in.Assessment.Evidence {
			encoded, _ := json.Marshal(ref)
			in.Full.VerifiedEvidence = append(in.Full.VerifiedEvidence, reviewledger.EvidenceQualification{ID: ref.ID, Digest: reviewcontract.TextDigest(string(encoded))})
		}
		sealed := reviewledger.SealFullRecord(*in.Full)
		in.Full = &sealed
		if err := s.WriteSCMObservation(ctx, domain.PullRequest{URL: in.Run.PRURL, SessionID: in.Run.SessionID, Number: 41, HeadSHA: head}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		currentPolicy, err := owner.Resolve(ctx, projectID, in.Authority.Policy.SourceID)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			in.Authority.Policy.Revision = fmt.Sprintf("late-policy-%d", i+1)
			if _, err := owner.RegisterOwnerPolicy(ctx, projectID, in.Authority.Policy.SourceID, in.Authority.Policy, currentPolicy.PolicyPin.Digest, "owner approved next allowance review"); err != nil {
				t.Fatal(err)
			}
			pin, err := in.Authority.Policy.Pin()
			if err != nil {
				t.Fatal(err)
			}
			in.Assessment.Policy, in.CurrentPolicyDigest, in.CurrentPolicyRevision = pin, pin.Digest, in.Authority.Policy.Revision
			if in.Run.ReviewPlan != nil {
				plan := *in.Run.ReviewPlan
				plan.PolicyHash = pin.Digest
				in.Run.ReviewPlan = &plan
			}
			in.Authority.PlanDigest = ""
			in.Run.StrictPlanDigest = ""
			in.Run.StrictPlanDigest = reviewledger.FullPlanDigest(in)
			in.Authority.PlanDigest, in.Assessment.PlanDigest = in.Run.StrictPlanDigest, in.Run.StrictPlanDigest
			in.Run.AssessmentAuthority = &in.Authority
			data, _ = json.Marshal(in.Assessment)
			in.Full.VerifiedAssessment = reviewcontract.TextDigest(string(data))
			in.Full.PolicyDigest = pin.Digest
			sealed := reviewledger.SealFullRecord(*in.Full)
			in.Full = &sealed
		}
		if _, ok, reason, err := s.TryInsertAutomaticReviewRun(ctx, in.Run, 3, "project"); err != nil || !ok {
			t.Fatalf("admission %v %v", reason, err)
		}
		if _, err := owner.PinRun(ctx, in.Run.ID, projectID, in.Authority.Policy.SourceID); err != nil {
			t.Fatalf("pin late review run: %v", err)
		}
		for attempt := range 2 {
			if _, replayed, err := s.CommitReviewFindingAssessment(ctx, in); err != nil || replayed != (attempt == 1) {
				t.Fatalf("commit %v replay %v", err, replayed)
			}
		}
		got, _, err := s.GetReviewRun(ctx, id)
		if i == 0 {
			checkRepairReservations(t, db, id, "late")
		}
		if err != nil || i == 0 && (got.WorkerHandoff != "disabled" || got.AutoInjectReview) || i == 1 && got.Verdict != "" {
			t.Fatalf("round %d %v %s %s", i, err, got.WorkerHandoff, got.Verdict)
		}
		budget, err := s.GetStoredAutoReviewRoundBudget(ctx, in.Run.PRURL, head)
		if err != nil || budget.RoundsUsed != 2 {
			t.Fatalf("round %d budget %+v %v", i, budget, err)
		}
	}
}
