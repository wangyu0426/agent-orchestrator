package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const (
	maxDiagnosticAssessmentBytes    = 1 << 20
	maxDiagnosticDecisionBasisBytes = 4 << 20
)

type diagnosticQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// GetReviewRunDiagnostics derives a bounded diagnostic summary from durable
// run, assessment, transition, and round records. It does not write or replay
// any review effects.
func (s *Store) GetReviewRunDiagnostics(ctx context.Context, run domain.ReviewRun) (domain.ReviewRunDiagnostics, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.ReviewRunDiagnostics{}, fmt.Errorf("begin review diagnostics snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := getReviewRunDiagnostics(ctx, tx, run)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ReviewRunDiagnostics{}, fmt.Errorf("finish review diagnostics snapshot: %w", err)
	}
	return result, nil
}

// ListReviewRunDiagnosticsBySessionPR returns the newest bounded diagnostic
// page for canonical PR URL aliases from one read-only SQLite snapshot.
func (s *Store) ListReviewRunDiagnosticsBySessionPR(ctx context.Context, workerID domain.SessionID, prURLs []string, beforeRunID string, limit int) ([]domain.ReviewRunDiagnostics, bool, error) {
	if workerID == "" || len(prURLs) == 0 || len(prURLs) > 4 || len(beforeRunID) > 128 || limit < 1 || limit > 50 {
		return nil, false, errors.New("worker, pull request URL aliases, and limit from 1 to 50 are required")
	}
	for _, prURL := range prURLs {
		if prURL == "" {
			return nil, false, errors.New("pull request URL aliases must be non-empty")
		}
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, fmt.Errorf("begin review diagnostics snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := gen.New(tx)
	urlAliases := [4]string{}
	copy(urlAliases[:], prURLs)
	for i := len(prURLs); i < len(urlAliases); i++ {
		urlAliases[i] = prURLs[0]
	}
	runs, err := q.ListReviewDiagnosticRunsBySessionPR(ctx, gen.ListReviewDiagnosticRunsBySessionPRParams{
		SessionID: workerID, PRURL: urlAliases[0], PRURLAlt1: urlAliases[1], PRURLAlt2: urlAliases[2], PRURLAlt3: urlAliases[3],
		BeforeRunID: beforeRunID, PageLimit: int64(limit + 1),
	})
	if err != nil {
		return nil, false, fmt.Errorf("list review runs for session %s PR %s: %w", workerID, prURLs[0], err)
	}
	hasMore := len(runs) > limit
	if hasMore {
		runs = runs[:limit]
	}
	items := make([]domain.ReviewRunDiagnostics, 0, len(runs))
	for _, row := range runs {
		run, err := diagnosticRunFromRow(row)
		if err != nil {
			return nil, false, err
		}
		diagnostic, err := getReviewRunDiagnostics(ctx, tx, run)
		if err != nil {
			return nil, false, err
		}
		items = append(items, diagnostic)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("finish review diagnostics snapshot: %w", err)
	}
	return items, hasMore, nil
}

func diagnosticRunFromRow(row gen.ListReviewDiagnosticRunsBySessionPRRow) (domain.ReviewRun, error) {
	run := domain.ReviewRun{ID: row.ID, Harness: row.Harness, PRURL: row.PRURL, TargetSHA: row.TargetSha, Verdict: row.Verdict}
	if row.ReviewEvidenceJson == "" {
		return run, nil
	}
	var evidence strictEvidence
	if err := json.Unmarshal([]byte(row.ReviewEvidenceJson), &evidence); err != nil {
		return domain.ReviewRun{}, fmt.Errorf("decode stored review plan for run %s: %w", row.ID, err)
	}
	if evidence.Plan != nil || evidence.ReviewPlan != nil || evidence.StrictPlanDigest != "" {
		run.ReviewPlan = evidence.ReviewPlan
		run.AssessmentAuthority = evidence.Authority
	}
	return run, nil
}

func getReviewRunDiagnostics(ctx context.Context, db diagnosticQueryer, run domain.ReviewRun) (domain.ReviewRunDiagnostics, error) {
	if run.ID == "" {
		return domain.ReviewRunDiagnostics{}, errors.New("review run id is required")
	}
	var assessmentJSON string
	assessmentJSON, found, err := readDiagnosticAssessment(ctx, db, run.ID)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}
	var assessment *reviewcontract.Assessment
	assessmentMissingReason := ""
	if !found {
		assessmentMissingReason = "no_persisted_assessment"
	} else if len(assessmentJSON) > maxDiagnosticAssessmentBytes {
		assessmentMissingReason = "assessment_exceeds_diagnostic_limit"
	} else {
		var decoded reviewcontract.Assessment
		if err := json.Unmarshal([]byte(assessmentJSON), &decoded); err != nil {
			assessmentMissingReason = "stored_assessment_unreadable"
		} else {
			assessment = &decoded
		}
	}

	transitions, err := readDiagnosticTransitions(ctx, db, run.ID)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}
	round, err := readDiagnosticRound(ctx, db, run.ID)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}
	escalation, err := readDiagnosticEscalation(ctx, db, run.ID)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}
	planMissingReason := ""
	if run.ReviewPlan == nil {
		planMissingReason, err = readDiagnosticMissingReason(ctx, db, run.ID)
		if err != nil {
			return domain.ReviewRunDiagnostics{}, err
		}
	}
	ledger, ledgerFindingStates, legacyHistoryUnknown, ledgerMissingReason, err := readDiagnosticLedger(ctx, db, run.PRURL)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}
	qualificationRecord, qualificationRecordState, err := readDiagnosticQualificationRecord(ctx, db, run.ID)
	if err != nil {
		return domain.ReviewRunDiagnostics{}, err
	}

	return reviewledger.BuildDiagnostics(reviewledger.DiagnosticsInput{
		Run: run, Assessment: assessment, QualificationRecord: qualificationRecord,
		QualificationRecordState: qualificationRecordState, Ledger: ledger, LedgerFindingStates: ledgerFindingStates,
		LegacyHistoryUnknown: legacyHistoryUnknown,
		LedgerMissingReason:  ledgerMissingReason, Transitions: transitions,
		PlanMissingReason: planMissingReason, AssessmentMissingReason: assessmentMissingReason,
		RoundNumber: round, EscalationReason: escalation,
		UsageState: "missing", UsageMissingReason: "run_level_worker_and_reviewer_usage_not_attributed",
	}), nil
}

func readDiagnosticQualificationRecord(ctx context.Context, db diagnosticQueryer, runID string) (*reviewledger.FullRecord, string, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT decision_basis_json FROM pr_review_finding_transition
		WHERE run_id = ? AND transition = 'assessment' ORDER BY ledger_revision DESC, ordinal DESC LIMIT 1`, runID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "missing", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read review qualification diagnostics: %w", err)
	}
	if len(raw) > maxDiagnosticDecisionBasisBytes {
		return nil, "oversized", nil
	}
	record, ok := decodeDiagnosticQualificationRecord(raw)
	if !ok {
		return nil, "unreadable", nil
	}
	return record, "recorded", nil
}

func decodeDiagnosticQualificationRecord(raw string) (*reviewledger.FullRecord, bool) {
	var basis struct {
		Record *reviewledger.FullRecord `json:"Record"`
	}
	if json.Unmarshal([]byte(raw), &basis) != nil || basis.Record == nil || !reviewledger.ValidFullRecordDigest(*basis.Record) {
		return nil, false
	}
	return basis.Record, true
}

func readDiagnosticLedger(ctx context.Context, db diagnosticQueryer, prURL string) (*reviewledger.Ledger, *domain.ReviewFindingStateCounts, bool, string, error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return nil, nil, false, "", fmt.Errorf("parse persisted review pull request URL: %w", err)
	}
	var revision int64
	var holdActive, legacyHistoryUnknown int
	var holdReason string
	err = db.QueryRowContext(ctx, `SELECT revision, hold_active, hold_reason, legacy_history_unknown
		FROM pr_review_finding_ledger WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?`,
		key.Provider, key.Host, key.Repository, key.Number).Scan(&revision, &holdActive, &holdReason, &legacyHistoryUnknown)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, true, "no_structured_finding_ledger", nil
	}
	if err != nil {
		return nil, nil, false, "", fmt.Errorf("read PR finding ledger diagnostics: %w", err)
	}
	counts := &domain.ReviewFindingStateCounts{}
	var totalFindings, outstandingFindings int64
	rows, err := db.QueryContext(ctx, `SELECT state, COUNT(*) FROM pr_review_finding
		WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?
		GROUP BY state ORDER BY state`, key.Provider, key.Host, key.Repository, key.Number)
	if err != nil {
		return nil, nil, false, "", fmt.Errorf("count PR finding diagnostic states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var state string
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return nil, nil, false, "", fmt.Errorf("scan PR finding diagnostic states: %w", err)
		}
		totalFindings += count
		switch reviewledger.FindingState(state) {
		case reviewledger.StateOpen:
			counts.Open = int(count)
			outstandingFindings += count
		case reviewledger.StateHeld:
			counts.Held = int(count)
			outstandingFindings += count
		case reviewledger.StateResolved:
			counts.Resolved = int(count)
		case reviewledger.StateAdvisory:
			counts.Advisory = int(count)
		case reviewledger.StateConfirmed:
			counts.Confirmed = int(count)
			outstandingFindings += count
		case reviewledger.StateRejected:
			counts.Rejected = int(count)
		case reviewledger.StateDeferred:
			counts.Deferred = int(count)
			outstandingFindings += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, "", fmt.Errorf("iterate PR finding diagnostic states: %w", err)
	}
	historyLimit := int64(reviewledger.MaxFindingsInPlanContext)
	if outstandingFindings > historyLimit {
		historyLimit = outstandingFindings
	}
	ledger := &reviewledger.Ledger{
		Revision: revision, HoldActive: holdActive != 0, HoldReason: holdReason, LegacyHistoryUnknown: legacyHistoryUnknown != 0,
		FindingsTruncated: totalFindings > historyLimit,
	}
	return ledger, counts, ledger.LegacyHistoryUnknown, "", nil
}

func readDiagnosticAssessment(ctx context.Context, db diagnosticQueryer, runID string) (string, bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT assessment_json FROM pr_review_finding_submission WHERE run_id = ?`, runID).Scan(&raw)
	if err == nil {
		return raw, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("read committed review assessment: %w", err)
	}
	err = db.QueryRowContext(ctx, `SELECT assessment_json FROM review_run_assessment WHERE run_id = ?`, runID).Scan(&raw)
	if err == nil {
		return raw, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return "", false, fmt.Errorf("read submitted review assessment: %w", err)
}

func readDiagnosticMissingReason(ctx context.Context, db diagnosticQueryer, runID string) (string, error) {
	var reason string
	err := db.QueryRowContext(ctx, `SELECT missing_reason FROM review_run_shadow_evaluation WHERE run_id = ? AND kind = 'missing'`, runID).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read review shadow missingness: %w", err)
	}
	return reason, nil
}

func readDiagnosticTransitions(ctx context.Context, db diagnosticQueryer, runID string) ([]reviewledger.DiagnosticTransition, error) {
	rows, err := db.QueryContext(ctx, `SELECT transition, to_state, COUNT(*)
		FROM pr_review_finding_transition WHERE run_id = ?
			AND transition IN ('new', 'retained', 'resolved', 'reopened', 'advisory', 'held', 'confirmed', 'rejected', 'deferred')
		GROUP BY transition, to_state ORDER BY transition, to_state LIMIT 128`, runID)
	if err != nil {
		return nil, fmt.Errorf("read review finding transition counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	transitions := make([]reviewledger.DiagnosticTransition, 0, 16)
	for rows.Next() {
		var item reviewledger.DiagnosticTransition
		if err := rows.Scan(&item.Kind, &item.ToState, &item.Count); err != nil {
			return nil, fmt.Errorf("scan review finding transition counts: %w", err)
		}
		transitions = append(transitions, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate review finding transition counts: %w", err)
	}
	return transitions, nil
}

func readDiagnosticRound(ctx context.Context, db diagnosticQueryer, runID string) (int, error) {
	var round int
	err := db.QueryRowContext(ctx, `SELECT round_number FROM pr_review_round WHERE review_run_id = ?`, runID).Scan(&round)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read review round: %w", err)
	}
	return round, nil
}

func readDiagnosticEscalation(ctx context.Context, db diagnosticQueryer, runID string) (string, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT decision_basis_json FROM pr_review_finding_transition
		WHERE run_id = ? AND transition = 'assessment' ORDER BY ledger_revision DESC, ordinal DESC LIMIT 1`, runID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read review decision basis: %w", err)
	}
	var basis struct {
		Decision struct {
			Attention reviewcontract.Attention `json:"Attention"`
			Reason    string                   `json:"Reason"`
		} `json:"Decision"`
	}
	if err := json.Unmarshal([]byte(raw), &basis); err != nil {
		return "", fmt.Errorf("decode stored review decision basis: %w", err)
	}
	if basis.Decision.Attention == "" || basis.Decision.Attention == reviewcontract.AttentionNone {
		return "", nil
	}
	return basis.Decision.Reason, nil
}
