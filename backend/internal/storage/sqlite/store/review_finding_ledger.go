package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// CommitReviewFindingAssessment validates and commits one strict assessment,
// its per-PR finding ledger changes, and the review-run result in the same
// SQLite transaction. A hold is persisted as a completed non-verdict run and
// never debits the automatic verdict budget.
func (s *Store) CommitReviewFindingAssessment(ctx context.Context, in reviewledger.CommitInput) (receipt string, replay bool, err error) {
	if in.Run.ID == "" {
		return "", false, fmt.Errorf("%w: review run id is required", reviewledger.ErrInvalid)
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return "", false, err
	}
	defer s.writeMu.Unlock()
	var committedReceipt string
	var committedReplay bool
	err = s.reviewBudgetTx(ctx, "commit review finding assessment", func(tx *sql.Tx, q *gen.Queries) error {
		row, err := q.GetReviewRun(ctx, in.Run.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: review run %q", reviewledger.ErrInvalid, in.Run.ID)
		}
		if err != nil {
			return fmt.Errorf("read review run: %w", err)
		}
		run := reviewRunFromRow(row)
		in.Run = run
		requestDigest, err := reviewledger.SubmissionDigest(in)
		if err != nil {
			return err
		}
		in.RequestDigest = requestDigest

		var existingDigest, existingReceipt string
		err = tx.QueryRowContext(ctx, `SELECT request_digest, receipt_json FROM pr_review_finding_submission WHERE run_id = ?`, in.Run.ID).Scan(&existingDigest, &existingReceipt)
		if err == nil {
			if existingDigest != in.RequestDigest {
				return fmt.Errorf("%w: review run %q already has a different assessment", reviewledger.ErrConflict, in.Run.ID)
			}
			committedReceipt, committedReplay = existingReceipt, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read finding submission: %w", err)
		}
		if run.StrictPlanDigest != "" || run.AssessmentAuthority != nil {
			if run.StrictPlanDigest == "" || run.AssessmentAuthority == nil ||
				!reflect.DeepEqual(*run.AssessmentAuthority, in.Authority) || in.Authority.PlanDigest != run.StrictPlanDigest {
				return fmt.Errorf("%w: strict run authority differs from the persisted full plan", reviewledger.ErrStale)
			}
			if err := validateCurrentReviewAuthorityTx(ctx, tx, run, in.Authority); err != nil {
				return err
			}
		}

		if run.Status != domain.ReviewRunRunning {
			return fmt.Errorf("%w: review run %q is no longer running", reviewledger.ErrStale, run.ID)
		}
		latestHead, err := readCurrentPRHead(ctx, tx, run.PRURL)
		if err != nil {
			return err
		}
		in.LatestHeadSHA = latestHead

		key, err := reviewledger.CanonicalPR(run.PRURL)
		if err != nil {
			return err
		}
		current, found, err := loadReviewFindingLedger(ctx, tx, key, assessmentFindingReferenceIDs(in)...)
		if err != nil {
			return err
		}
		if !found {
			profile := current.QualificationProfile
			current = reviewledger.Ledger{Key: key, QualificationProfile: profile, Findings: map[string]reviewledger.Finding{}}
			current.LegacyHistoryUnknown, err = hasLegacyReviewHistory(ctx, tx, key, run.ID)
			if err != nil {
				return err
			}
		}
		var prepared reviewledger.Prepared
		var usage reviewledger.Usage
		if in.Full != nil {
			usage, err = fullUsage(ctx, tx, run, key)
			if err != nil {
				return err
			}
			prepared, err = reviewledger.EvaluateFull(current, in, usage)
		} else {
			prepared, err = reviewledger.Prepare(current, in)
		}
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_review_finding_ledger (
			provider, host, repository, pr_number, legacy_history_unknown
		) VALUES (?, ?, ?, ?, ?) ON CONFLICT (provider, host, repository, pr_number) DO NOTHING`,
			key.Provider, key.Host, key.Repository, key.Number, boolInt(prepared.LegacyHistoryUnknown)); err != nil {
			return fmt.Errorf("ensure finding ledger row: %w", err)
		}
		if err := writePreparedFindingLedger(ctx, tx, prepared); err != nil {
			return err
		}
		if in.Full != nil && !prepared.HoldActive {
			err = commitFull(ctx, tx, q, run, prepared, in, usage)
		} else {
			if in.Full != nil {
				in = reviewledger.CommitInput{Full: in.Full}
				err = recordAutomaticReviewVerdictTx(ctx, tx, run, domain.ReviewRunCancelled, "")
			}
			if err == nil {
				err = writePreparedReviewResult(ctx, tx, q, run, prepared, in)
			}
		}
		if err != nil {
			return err
		}
		if in.Full != nil && prepared.HoldActive {
			if err := groupFullHold(ctx, tx, prepared); err != nil {
				return err
			}
		}
		committedReceipt = prepared.ReceiptJSON
		committedReplay = false
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return committedReceipt, committedReplay, nil
}

func validateCurrentReviewAuthorityTx(ctx context.Context, tx *sql.Tx, run domain.ReviewRun, authority reviewcontract.RunAuthority) error {
	policyPin, err := authority.Policy.Pin()
	if err != nil {
		return fmt.Errorf("%w: invalid owner policy in strict run authority: %w", reviewledger.ErrInvalid, err)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(authority.Acceptance)
	if err != nil {
		return fmt.Errorf("%w: invalid strict acceptance snapshot: %w", reviewledger.ErrInvalid, err)
	}
	var snapshotJSON string
	var projectID, sourceID, currentPolicyDigest, currentStatus string
	var currentSequence int64
	err = tx.QueryRowContext(ctx, `SELECT p.snapshot_json,p.project_id,p.source_id,c.sequence,c.policy_digest,c.status
		FROM owner_review_run_authority_pin p
		JOIN owner_review_policy_current c ON c.project_id=p.project_id AND c.source_id=p.source_id
		WHERE p.run_id=?`, run.ID).Scan(&snapshotJSON, &projectID, &sourceID, &currentSequence, &currentPolicyDigest, &currentStatus)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: strict run has no persisted owner policy pin", reviewledger.ErrStale)
		}
		return fmt.Errorf("read current owner review authority: %w", err)
	}
	var pin reviewauthority.RunPin
	if err := json.Unmarshal([]byte(snapshotJSON), &pin); err != nil {
		return fmt.Errorf("%w: decode persisted owner policy pin: %w", reviewledger.ErrStale, err)
	}
	if err := reviewauthority.ValidateRunPin(pin); err != nil {
		return fmt.Errorf("%w: invalid persisted owner policy pin: %w", reviewledger.ErrStale, err)
	}
	var sessionProjectID string
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id=?`, run.SessionID).Scan(&sessionProjectID); err != nil {
		return fmt.Errorf("read strict review project: %w", err)
	}
	if projectID != sessionProjectID || sourceID != authority.Policy.SourceID || pin.RunID != run.ID || pin.PRURL != run.PRURL ||
		pin.TargetSHA != run.TargetSHA || pin.PolicyDigest != policyPin.Digest || pin.AcceptanceDigest != acceptanceDigest ||
		pin.Snapshot.PolicyPin != policyPin || !reflect.DeepEqual(pin.Snapshot.Policy, authority.Policy) ||
		pin.Snapshot.AcceptanceDigest != acceptanceDigest || currentSequence != pin.Sequence ||
		currentPolicyDigest != pin.PolicyDigest || currentStatus != "active" {
		return fmt.Errorf("%w: owner policy revision or run pin is stale", reviewledger.ErrStale)
	}
	return nil
}

// GetReviewFindingLedger returns the current read-only PR ledger. found=false
// means the PR has no structured ledger yet; legacy review prose is not
// interpreted or promoted into findings.
func (s *Store) GetReviewFindingLedger(ctx context.Context, prURL string) (reviewledger.Ledger, bool, error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.Ledger{}, false, err
	}
	ledger, found, err := loadReviewFindingLedger(ctx, s.readDB, key)
	if err != nil {
		return reviewledger.Ledger{}, false, err
	}
	if !found {
		profile := ledger.QualificationProfile
		ledger = reviewledger.Ledger{Key: key, QualificationProfile: profile, Findings: map[string]reviewledger.Finding{}}
		ledger.LegacyHistoryUnknown, err = hasLegacyReviewHistory(ctx, s.readDB, key, "")
		if err != nil {
			return reviewledger.Ledger{}, false, err
		}
	}
	return ledger, found, nil
}

// GetReviewFindingByID reads one finding, including inactive history outside
// the bounded operational ledger view, under its canonical PR identity.
func (s *Store) GetReviewFindingByID(ctx context.Context, prURL, findingID string) (reviewledger.Finding, bool, error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.Finding{}, false, err
	}
	if findingID == "" {
		return reviewledger.Finding{}, false, fmt.Errorf("%w: finding ID is required", reviewledger.ErrInvalid)
	}
	return loadReviewFindingByID(ctx, s.readDB, key, findingID)
}

// ListReviewFindingTransitions returns a bounded, newest-first read-only page
// of immutable PR ledger history before the optional exclusive cursor.
func (s *Store) ListReviewFindingTransitions(ctx context.Context, prURL string, limit int, before *reviewledger.TransitionCursor) (reviewledger.TransitionPage, error) {
	if limit < 1 || limit > reviewledger.MaxTransitionPageSize {
		return reviewledger.TransitionPage{}, fmt.Errorf("transition page size must be between 1 and %d", reviewledger.MaxTransitionPageSize)
	}
	if before != nil && (before.LedgerRevision < 1 || before.Ordinal < 0) {
		return reviewledger.TransitionPage{}, fmt.Errorf("transition cursor must identify a positive revision and non-negative ordinal")
	}
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.TransitionPage{}, err
	}
	query := `SELECT transition_id, ledger_revision, ordinal, finding_id, transition,
		previous_finding_id, run_id, actor, base_sha, head_sha, policy_owner_id, policy_revision, policy_digest,
		coverage_revision, plan_digest, from_state, to_state, evidence_json, reason, decision_basis_json,
		owner_request_revision, owner_request_payload_digest, transition_payload_json, created_at
		FROM pr_review_finding_transition WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?
		`
	args := []any{key.Provider, key.Host, key.Repository, key.Number}
	if before != nil {
		query += ` AND (ledger_revision < ? OR (ledger_revision = ? AND ordinal < ?))`
		args = append(args, before.LedgerRevision, before.LedgerRevision, before.Ordinal)
	}
	query += ` ORDER BY ledger_revision DESC, ordinal DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return reviewledger.TransitionPage{}, fmt.Errorf("list PR finding transitions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	page := reviewledger.TransitionPage{Items: make([]reviewledger.TransitionRecord, 0, limit)}
	for rows.Next() {
		var item reviewledger.TransitionRecord
		if err := rows.Scan(&item.ID, &item.LedgerRevision, &item.Ordinal, &item.FindingID, &item.Kind,
			&item.PreviousFindingID, &item.RunID, &item.Actor, &item.BaseSHA, &item.HeadSHA, &item.PolicyOwnerID, &item.PolicyRevision,
			&item.PolicyDigest, &item.CoverageRevision, &item.PlanDigest, &item.FromState, &item.ToState,
			&item.EvidenceJSON, &item.Reason, &item.DecisionBasisJSON, &item.OwnerRequestRevision,
			&item.OwnerRequestPayloadDigest, &item.PayloadJSON, &item.CreatedAt); err != nil {
			return reviewledger.TransitionPage{}, fmt.Errorf("scan PR finding transition: %w", err)
		}
		if len(page.Items) == limit {
			page.HasMore = true
			break
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return reviewledger.TransitionPage{}, fmt.Errorf("iterate PR finding transitions: %w", err)
	}
	if page.HasMore && len(page.Items) != 0 {
		last := page.Items[len(page.Items)-1]
		page.NextCursor = &reviewledger.TransitionCursor{LedgerRevision: last.LedgerRevision, Ordinal: last.Ordinal}
	}
	return page, nil
}

func loadReviewFindingLedger(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, key reviewledger.Key, includeIDs ...string) (reviewledger.Ledger, bool, error) {
	ledger := reviewledger.Ledger{Key: key}
	profile, hasProfile, err := strictQualificationProfileForPR(ctx, q, key)
	if err != nil {
		return reviewledger.Ledger{}, false, err
	}
	if hasProfile {
		ledger.QualificationProfile = profile
	}
	var holdActive, historyUnknown int
	err = q.QueryRowContext(ctx, `SELECT revision, base_sha, target_sha, policy_owner_id, policy_revision,
		policy_digest, policy_json, coverage_revision, verified_coverage_head_sha, plan_digest, hold_active, hold_reason,
		decision_basis_json, owner_request_revision, owner_request_payload_digest, legacy_history_unknown
		FROM pr_review_finding_ledger WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?`,
		key.Provider, key.Host, key.Repository, key.Number).Scan(&ledger.Revision, &ledger.BaseSHA, &ledger.TargetSHA,
		&ledger.PolicyOwnerID, &ledger.PolicyRevision, &ledger.PolicyDigest, &ledger.PolicyJSON, &ledger.CoverageRevision,
		&ledger.VerifiedCoverageHeadSHA, &ledger.PlanDigest, &holdActive, &ledger.HoldReason, &ledger.DecisionBasisJSON,
		&ledger.OwnerRequestRevision, &ledger.OwnerRequestPayloadDigest, &historyUnknown)
	if errors.Is(err, sql.ErrNoRows) {
		return ledger, false, nil
	}
	if err != nil {
		return reviewledger.Ledger{}, false, fmt.Errorf("read PR finding ledger: %w", err)
	}
	ledger.Key, ledger.HoldActive, ledger.LegacyHistoryUnknown = key, holdActive != 0, historyUnknown != 0
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pr_review_finding WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?`,
		key.Provider, key.Host, key.Repository, key.Number).Scan(&ledger.FindingCount); err != nil {
		return reviewledger.Ledger{}, false, fmt.Errorf("count PR findings: %w", err)
	}
	var outstandingCount int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pr_review_finding WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND state IN ('open', 'held', 'confirmed', 'deferred')`,
		key.Provider, key.Host, key.Repository, key.Number).Scan(&outstandingCount); err != nil {
		return reviewledger.Ledger{}, false, fmt.Errorf("count outstanding PR findings: %w", err)
	}
	historyLimit := reviewledger.MaxFindingsInPlanContext - outstandingCount
	if historyLimit < 0 {
		historyLimit = 0
	}
	ledger.Findings = make(map[string]reviewledger.Finding)
	rows, err := q.QueryContext(ctx, `SELECT id, rule_id, origin, state, disposition, finding_json, evidence_json,
		resolution_evidence_json, previous_finding_id, recurrence_count, origin_run_id, origin_head_sha,
		origin_policy_owner_id, origin_policy_revision, origin_policy_digest, latest_run_id, latest_head_sha,
		latest_policy_revision, latest_policy_digest, deferral_policy_id, deferral_predicate,
		deferral_containment, deferral_expiry, deferral_accountable_role, COALESCE(deferral_expires_at, '')
		FROM pr_review_finding WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND (
			state IN ('open', 'held', 'confirmed', 'deferred') OR id IN (
				SELECT id FROM pr_review_finding WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ?
					AND state NOT IN ('open', 'held', 'confirmed', 'deferred')
					ORDER BY updated_at DESC, id LIMIT ?
			)
		)
		ORDER BY updated_at DESC, id`,
		key.Provider, key.Host, key.Repository, key.Number,
		key.Provider, key.Host, key.Repository, key.Number, historyLimit)
	if err != nil {
		return reviewledger.Ledger{}, false, fmt.Errorf("list PR findings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		f, err := scanReviewFinding(rows)
		if err != nil {
			return reviewledger.Ledger{}, false, fmt.Errorf("scan PR finding: %w", err)
		}
		ledger.Findings[f.ID] = f
	}
	if err := rows.Err(); err != nil {
		return reviewledger.Ledger{}, false, fmt.Errorf("iterate PR findings: %w", err)
	}
	for _, id := range includeIDs {
		if id == "" {
			continue
		}
		if _, exists := ledger.Findings[id]; exists {
			continue
		}
		finding, found, err := loadReviewFindingByID(ctx, q, key, id)
		if err != nil {
			return reviewledger.Ledger{}, false, err
		}
		if found {
			ledger.Findings[id] = finding
		}
	}
	ledger.FindingsTruncated = ledger.FindingCount > len(ledger.Findings)
	return ledger, true, nil
}

func strictQualificationProfileForPR(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, key reviewledger.Key) (reviewcontract.QualificationProfile, bool, error) {
	prURL := fmt.Sprintf("https://%s/%s/pull/%d", key.Host, key.Repository, key.Number)
	rows, err := q.QueryContext(ctx, `SELECT pr_url, review_evidence_json FROM review_run
		WHERE lower(pr_url) = lower(?) AND review_evidence_json != ''
		ORDER BY created_at, id LIMIT 257`, prURL)
	if err != nil {
		return "", false, fmt.Errorf("read strict review qualification profile history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var profile reviewcontract.QualificationProfile
	count := 0
	for rows.Next() {
		count++
		if count > 256 {
			return "", false, errors.New("strict review qualification profile history exceeds its bounded limit")
		}
		var rawPR, evidenceJSON string
		if err := rows.Scan(&rawPR, &evidenceJSON); err != nil {
			return "", false, fmt.Errorf("scan strict review qualification profile history: %w", err)
		}
		candidate, parseErr := reviewledger.CanonicalPR(rawPR)
		if parseErr != nil || candidate != key {
			continue
		}
		var evidence struct {
			StrictPlanDigest string                       `json:"strictPlanDigest"`
			ReviewPlan       *domain.ReviewPlan           `json:"reviewPlan"`
			Authority        *reviewcontract.RunAuthority `json:"assessmentAuthority"`
		}
		if err := json.Unmarshal([]byte(evidenceJSON), &evidence); err != nil {
			return "", false, fmt.Errorf("decode review qualification profile history: %w", err)
		}
		if evidence.StrictPlanDigest == "" {
			continue
		}
		current := reviewcontract.QualificationProfileReceiptQualified
		if evidence.Authority != nil {
			current = reviewcontract.EffectiveQualificationProfile(evidence.Authority.QualificationProfile)
			if !reviewcontract.ValidQualificationProfile(current) {
				return "", false, errors.New("strict review history contains an unknown qualification profile")
			}
			if _, err := evidence.Authority.ReviewerContext(); err != nil {
				return "", false, fmt.Errorf("strict review history contains invalid qualification authority: %w", err)
			}
		}
		if (evidence.ReviewPlan == nil && current == reviewcontract.QualificationProfileStructuralOnly) ||
			(evidence.ReviewPlan != nil && reviewcontract.EffectiveQualificationProfile(evidence.ReviewPlan.QualificationProfile) != current) {
			return "", false, errors.New("strict review history has a mismatched plan qualification profile")
		}
		if profile != "" && profile != current {
			return "", false, errors.New("strict review history contains conflicting qualification profiles")
		}
		profile = current
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("iterate strict review qualification profile history: %w", err)
	}
	return profile, profile != "", nil
}

type reviewFindingScanner interface {
	Scan(...any) error
}

func scanReviewFinding(scanner reviewFindingScanner) (reviewledger.Finding, error) {
	var f reviewledger.Finding
	err := scanner.Scan(&f.ID, &f.RuleID, &f.Origin, &f.State, &f.Disposition, &f.FindingJSON,
		&f.EvidenceJSON, &f.ResolutionEvidenceJSON, &f.PreviousFindingID, &f.RecurrenceCount,
		&f.OriginRunID, &f.OriginHeadSHA, &f.OriginPolicyOwnerID, &f.OriginPolicyRevision,
		&f.OriginPolicyDigest, &f.LatestRunID, &f.LatestHeadSHA, &f.LatestPolicyRevision,
		&f.LatestPolicyDigest, &f.DeferralPolicyID, &f.DeferralPredicate, &f.DeferralContainment,
		&f.DeferralExpiry, &f.DeferralAccountableRole, &f.DeferralExpiresAt)
	return f, err
}

func loadReviewFindingByID(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key reviewledger.Key, findingID string) (reviewledger.Finding, bool, error) {
	row := q.QueryRowContext(ctx, `SELECT id, rule_id, origin, state, disposition, finding_json, evidence_json,
		resolution_evidence_json, previous_finding_id, recurrence_count, origin_run_id, origin_head_sha,
		origin_policy_owner_id, origin_policy_revision, origin_policy_digest, latest_run_id, latest_head_sha,
		latest_policy_revision, latest_policy_digest, deferral_policy_id, deferral_predicate,
		deferral_containment, deferral_expiry, deferral_accountable_role, COALESCE(deferral_expires_at, '')
		FROM pr_review_finding WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND id = ?`,
		key.Provider, key.Host, key.Repository, key.Number, findingID)
	finding, err := scanReviewFinding(row)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewledger.Finding{}, false, nil
	}
	if err != nil {
		return reviewledger.Finding{}, false, fmt.Errorf("read PR finding %q: %w", findingID, err)
	}
	return finding, true, nil
}

func assessmentFindingReferenceIDs(in reviewledger.CommitInput) []string {
	ids := make([]string, 0)
	seen := make(map[string]struct{})
	add := func(id string) {
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, prior := range in.Authority.PriorFindings {
		add(prior.ID)
	}
	if in.Assessment != nil {
		for _, prior := range in.Assessment.Prior {
			add(prior.ID)
		}
		for _, finding := range in.Assessment.Findings {
			add(finding.PriorID)
		}
	}
	return ids
}

func hasLegacyReviewHistory(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, key reviewledger.Key, currentRunID string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, pr_url FROM review_run
		WHERE id != ? AND status IN ('complete', 'delivered') AND verdict != ''`, currentRunID)
	if err != nil {
		return false, fmt.Errorf("inspect legacy review history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, url string
		if err := rows.Scan(&id, &url); err != nil {
			return false, err
		}
		candidate, err := reviewledger.CanonicalPR(url)
		if err == nil && candidate == key {
			return true, nil
		}
	}
	return false, rows.Err()
}

func writePreparedFindingLedger(ctx context.Context, tx *sql.Tx, p reviewledger.Prepared) error {
	result, err := tx.ExecContext(ctx, `UPDATE pr_review_finding_ledger SET
		revision = ?, base_sha = ?, target_sha = ?, policy_owner_id = ?, policy_revision = ?, policy_digest = ?, policy_json = ?,
		coverage_revision = ?, verified_coverage_head_sha = ?, plan_digest = ?, hold_active = ?, hold_reason = ?, decision_basis_json = ?,
		updated_at = CURRENT_TIMESTAMP
		WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND revision = ?`,
		p.NextRevision, p.BaseSHA, p.TargetSHA, p.PolicyOwnerID, p.PolicyRevision, p.PolicyDigest, p.PolicyJSON,
		p.VerifiedCoverageRevision, p.VerifiedCoverageHeadSHA, p.PlanDigest, boolInt(p.HoldActive), p.HoldReason, p.DecisionBasisJSON,
		p.Key.Provider, p.Key.Host, p.Key.Repository, p.Key.Number, p.ExpectedRevision)
	if err != nil {
		return fmt.Errorf("compare-and-swap finding ledger revision: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return fmt.Errorf("read finding ledger CAS result: %w", err)
		}
		return fmt.Errorf("%w: ledger revision changed during submission", reviewledger.ErrStale)
	}
	for _, f := range p.Findings {
		_, err := tx.ExecContext(ctx, `INSERT INTO pr_review_finding (
			id, provider, host, repository, pr_number, origin, origin_run_id, origin_head_sha,
			origin_policy_owner_id, origin_policy_revision, origin_policy_digest, rule_id, state, disposition,
			finding_json, evidence_json, resolution_evidence_json, previous_finding_id, recurrence_count,
			latest_run_id, latest_head_sha, latest_policy_revision, latest_policy_digest,
			deferral_policy_id, deferral_predicate, deferral_containment, deferral_expiry,
			deferral_accountable_role, deferral_expires_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			state = excluded.state, disposition = excluded.disposition, finding_json = excluded.finding_json,
			evidence_json = excluded.evidence_json, resolution_evidence_json = excluded.resolution_evidence_json,
			previous_finding_id = excluded.previous_finding_id, recurrence_count = excluded.recurrence_count,
			latest_run_id = excluded.latest_run_id, latest_head_sha = excluded.latest_head_sha,
			latest_policy_revision = excluded.latest_policy_revision, latest_policy_digest = excluded.latest_policy_digest,
			deferral_policy_id = excluded.deferral_policy_id, deferral_predicate = excluded.deferral_predicate,
			deferral_containment = excluded.deferral_containment, deferral_expiry = excluded.deferral_expiry,
			deferral_accountable_role = excluded.deferral_accountable_role,
			deferral_expires_at = excluded.deferral_expires_at, updated_at = CURRENT_TIMESTAMP`,
			f.ID, p.Key.Provider, p.Key.Host, p.Key.Repository, p.Key.Number, f.Origin, f.OriginRunID,
			f.OriginHeadSHA, f.OriginPolicyOwnerID, f.OriginPolicyRevision, f.OriginPolicyDigest,
			f.RuleID, f.State, f.Disposition, f.FindingJSON, f.EvidenceJSON, f.ResolutionEvidenceJSON,
			f.PreviousFindingID, f.RecurrenceCount, f.LatestRunID, f.LatestHeadSHA, f.LatestPolicyRevision,
			f.LatestPolicyDigest, f.DeferralPolicyID, f.DeferralPredicate, f.DeferralContainment,
			f.DeferralExpiry, f.DeferralAccountableRole, f.DeferralExpiresAt)
		if err != nil {
			return fmt.Errorf("persist finding %q: %w", f.ID, err)
		}
	}
	assessmentTransition := reviewledger.Transition{Kind: "assessment", ToState: reviewledger.FindingState(p.Status), PayloadJSON: p.AssessmentJSON, Reason: p.HoldReason}
	transitions := append([]reviewledger.Transition{assessmentTransition}, p.Transitions...)
	for i, item := range transitions {
		if item.ID == "" {
			item.ID = fmt.Sprintf("assessment-%s-%d", p.RunID, p.NextRevision)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_review_finding_transition (
			transition_id, provider, host, repository, pr_number, ledger_revision, ordinal, finding_id, transition,
			previous_finding_id, run_id, actor, base_sha, head_sha, policy_owner_id, policy_revision, policy_digest,
			coverage_revision, plan_digest, from_state, to_state, evidence_json, reason,
			decision_basis_json, transition_payload_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			item.ID, p.Key.Provider, p.Key.Host, p.Key.Repository, p.Key.Number, p.NextRevision, i,
			item.FindingID, item.Kind, item.PreviousFindingID, p.RunID, p.Actor, p.BaseSHA, p.TargetSHA, p.PolicyOwnerID,
			p.PolicyRevision, p.PolicyDigest, p.CoverageRevision, p.PlanDigest, item.FromState, item.ToState,
			item.EvidenceJSON, item.Reason, p.DecisionBasisJSON, item.PayloadJSON); err != nil {
			return fmt.Errorf("append finding transition: %w", err)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pr_review_finding_submission (
		run_id, provider, host, repository, pr_number, base_sha, target_sha, policy_owner_id, policy_revision,
		policy_digest, coverage_revision, plan_digest, expected_revision, ledger_revision, request_digest,
		result_status, result_verdict, assessment_json, receipt_json
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.RunID, p.Key.Provider, p.Key.Host, p.Key.Repository, p.Key.Number, p.BaseSHA, p.TargetSHA,
		p.PolicyOwnerID, p.PolicyRevision, p.PolicyDigest, p.CoverageRevision, p.PlanDigest,
		p.ExpectedRevision, p.NextRevision, p.RequestDigest, p.Status, p.Verdict, p.AssessmentJSON, p.ReceiptJSON)
	if err != nil {
		return fmt.Errorf("persist finding submission receipt: %w", err)
	}
	return nil
}

func writePreparedReviewResult(ctx context.Context, tx *sql.Tx, q *gen.Queries, run domain.ReviewRun, p reviewledger.Prepared, in reviewledger.CommitInput) error {
	status := domain.ReviewRunComplete
	verdict := domain.ReviewVerdict(p.Verdict)
	body := in.Body
	if p.HoldActive && strings.TrimSpace(body) == "" {
		body = "Review held: " + p.HoldReason
	}
	state := in.GithubReviewState
	if p.HoldActive {
		state = domain.GithubReviewStateNotPosted
	}
	n, err := q.UpdateReviewRunOutcome(ctx, gen.UpdateReviewRunOutcomeParams{
		Status: status, Verdict: verdict, Body: body, GithubReviewID: in.GithubReviewID,
		GithubReviewState: state, GithubReviewAuthor: in.GithubReviewAuthor,
		GithubReviewCommitSha: in.GithubReviewCommitSHA, GithubReviewError: in.GithubReviewError,
		GithubReviewRequestFingerprint: in.GithubRequestFingerprint, AutoInjectReview: in.AutoInjectReview,
		ID: run.ID, GithubReviewRequestFingerprint_2: in.GithubRequestFingerprint,
	})
	if err != nil {
		return fmt.Errorf("record review result: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: review run %q no longer accepts a result", reviewledger.ErrStale, run.ID)
	}
	outcome := domain.ReviewPlanCoverageUnqualified
	if p.HoldActive {
		outcome = domain.ReviewPlanCoverageHeld
	} else if reviewcontract.EffectiveQualificationProfile(in.Authority.QualificationProfile) == reviewcontract.QualificationProfileStructuralOnly {
		outcome = domain.ReviewPlanCoverageDeclared
	}
	if err := persistReviewPlanOutcomeTx(ctx, tx, run, outcome); err != nil {
		return err
	}
	if verdict != domain.VerdictNone {
		run.Status, run.Verdict = status, verdict
		if err := recordAutomaticReviewVerdictTx(ctx, tx, run, status, verdict); err != nil {
			return err
		}
	}
	return nil
}

// DecodeReviewFindingReceipt decodes the small idempotency receipt returned by
// CommitReviewFindingAssessment without exposing mutable storage rows.
func DecodeReviewFindingReceipt(raw string) (map[string]any, error) {
	var receipt map[string]any
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return nil, err
	}
	return receipt, nil
}
