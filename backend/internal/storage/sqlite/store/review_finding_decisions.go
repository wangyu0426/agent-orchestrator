package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// RecordReviewFindingDecisionRequest persists one grouped owner request at the
// current PR revision. Repeating the same payload reuses its original revision.
func (s *Store) RecordReviewFindingDecisionRequest(ctx context.Context, prURL string, input reviewledger.DecisionRequestInput) (request reviewledger.DecisionRequest, replay bool, err error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.DecisionRequest{}, false, err
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return reviewledger.DecisionRequest{}, false, err
	}
	defer s.writeMu.Unlock()
	err = s.reviewBudgetTx(ctx, "record review finding decision request", func(tx *sql.Tx, _ *gen.Queries) error {
		current, found, err := loadReviewFindingLedger(ctx, tx, key)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: no structured finding ledger exists", reviewledger.ErrInvalid)
		}
		storedRequest, requestFound, err := loadDecisionRequestByExpectedRevision(ctx, tx, key, input.ExpectedRevision)
		if err != nil {
			return err
		}
		if requestFound {
			basis, basisErr := reviewledger.NormalizeDecisionBasisJSON(input.DecisionBasisJSON)
			if basisErr != nil || storedRequest.LedgerRevision != input.ExpectedRevision+1 ||
				storedRequest.PayloadDigest != reviewledger.DigestPayload(input.Payload) || storedRequest.PayloadJSON != string(input.Payload) ||
				storedRequest.TargetSHA != input.TargetSHA || storedRequest.PolicyOwnerID != input.PolicyOwnerID ||
				storedRequest.PolicyRevision != input.PolicyRevision || storedRequest.PolicyDigest != input.PolicyDigest ||
				storedRequest.CoverageRevision != input.CoverageRevision || storedRequest.PlanDigest != input.PlanDigest ||
				storedRequest.DecisionBasisJSON != basis {
				return fmt.Errorf("%w: grouped request CAS revision was reused with conflicting identity or decision basis", reviewledger.ErrConflict)
			}
			request = storedRequest
			replay = true
			return nil
		}
		if err := currentPRHead(ctx, tx, prURL, input.TargetSHA); err != nil {
			return err
		}
		active := false
		for _, finding := range current.Findings {
			if finding.State == reviewledger.StateOpen || finding.State == reviewledger.StateHeld || finding.State == reviewledger.StateConfirmed || finding.State == reviewledger.StateDeferred {
				active = true
				break
			}
		}
		if !active {
			return fmt.Errorf("%w: grouped owner request requires an outstanding finding", reviewledger.ErrInvalid)
		}
		request, err = reviewledger.PrepareDecisionRequest(current, input)
		if err != nil {
			return err
		}
		transitionID, err := reviewledger.NewID("transition-")
		if err != nil {
			return err
		}
		return writeDecisionRequest(ctx, tx, key, current, request, transitionID)
	})
	if err != nil {
		return reviewledger.DecisionRequest{}, false, err
	}
	return request, replay, nil
}

// ApplyReviewFindingOwnerDisposition records an evidence-backed owner choice
// bound to one grouped request and the current head/policy/ledger revision.
func (s *Store) ApplyReviewFindingOwnerDisposition(ctx context.Context, prURL string, input reviewledger.OwnerDispositionInput) (disposition reviewledger.OwnerDisposition, replay bool, err error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.OwnerDisposition{}, false, err
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return reviewledger.OwnerDisposition{}, false, err
	}
	defer s.writeMu.Unlock()
	err = s.reviewBudgetTx(ctx, "apply review finding owner disposition", func(tx *sql.Tx, _ *gen.Queries) error {
		if input.DispositionID == "" {
			return fmt.Errorf("%w: disposition ID is required", reviewledger.ErrInvalid)
		}
		var storedDigest string
		var storedKey reviewledger.Key
		if err := tx.QueryRowContext(ctx, `SELECT provider, host, repository, pr_number, request_digest
			FROM pr_review_finding_owner_disposition WHERE disposition_id = ?`, input.DispositionID).Scan(
			&storedKey.Provider, &storedKey.Host, &storedKey.Repository, &storedKey.Number, &storedDigest); err == nil {
			if storedKey != key {
				return fmt.Errorf("%w: disposition ID was reused for another canonical PR", reviewledger.ErrConflict)
			}
			digest, err := reviewledger.OwnerDispositionDigest(input)
			if err != nil {
				return err
			}
			if storedDigest != digest {
				return fmt.Errorf("%w: disposition ID was reused with different content", reviewledger.ErrConflict)
			}
			disposition, err = loadOwnerDisposition(ctx, tx, input.DispositionID)
			if err != nil {
				return err
			}
			replay = true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read owner disposition receipt: %w", err)
		}
		current, found, err := loadReviewFindingLedger(ctx, tx, key)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: no structured finding ledger exists", reviewledger.ErrInvalid)
		}
		if err := currentPRHead(ctx, tx, prURL, input.TargetSHA); err != nil {
			return err
		}
		finding, found := current.Findings[input.FindingID]
		if !found {
			return fmt.Errorf("%w: unknown finding ID %q", reviewledger.ErrInvalid, input.FindingID)
		}
		request, err := loadDecisionRequest(ctx, tx, key, input.RequestRevision)
		if err != nil {
			return err
		}
		if current.Revision > request.LedgerRevision {
			var continued int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pr_review_finding_transition
				WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND ledger_revision > ?
				AND transition IN ('confirmed', 'rejected', 'resolved', 'deferred')
				AND owner_request_revision = ? AND owner_request_payload_digest = ?`,
				key.Provider, key.Host, key.Repository, key.Number, request.LedgerRevision,
				request.Revision, request.PayloadDigest).Scan(&continued); err != nil {
				return fmt.Errorf("verify grouped decision continuation: %w", err)
			}
			if continued != current.Revision-request.LedgerRevision {
				return fmt.Errorf("%w: grouped owner request was superseded by another ledger transition", reviewledger.ErrStale)
			}
		}
		disposition, err = reviewledger.PrepareOwnerDisposition(current, finding, request, input)
		if err != nil {
			return err
		}
		toState, nextDisposition, err := ownerDispositionState(finding, disposition.Disposition)
		if err != nil {
			return err
		}
		var existingDisposition string
		if err := tx.QueryRowContext(ctx, `SELECT disposition_id FROM pr_review_finding_owner_disposition WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND request_revision = ? AND finding_id = ?`,
			key.Provider, key.Host, key.Repository, key.Number, disposition.RequestRevision, disposition.FindingID).Scan(&existingDisposition); err == nil {
			return fmt.Errorf("%w: a conflicting disposition already exists for this request and finding", reviewledger.ErrConflict)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// The ledger hold can also represent assessment-wide uncertainty, which
		// is not resolved by changing one finding's owner disposition. Only a
		// complete assessment may clear the global hold fence.
		nextHold, holdReason := current.HoldActive, current.HoldReason
		result, err := tx.ExecContext(ctx, `UPDATE pr_review_finding_ledger SET revision = ?, hold_active = ?, hold_reason = ?, decision_basis_json = ?, updated_at = CURRENT_TIMESTAMP
			WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND revision = ?`,
			disposition.LedgerRevision, boolInt(nextHold), holdReason, disposition.DecisionBasisJSON,
			key.Provider, key.Host, key.Repository, key.Number, disposition.ExpectedRevision)
		if err != nil {
			return fmt.Errorf("advance owner disposition revision: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: owner disposition lost ledger compare-and-swap", reviewledger.ErrStale)
		}
		expires := ""
		if !disposition.ExpiresAt.IsZero() {
			expires = disposition.ExpiresAt.Format(time.RFC3339Nano)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pr_review_finding SET state = ?, disposition = ?, resolution_evidence_json = ?,
			deferral_policy_id = ?, deferral_predicate = ?, deferral_containment = ?, deferral_expiry = ?,
			deferral_accountable_role = ?, deferral_expires_at = NULLIF(?, ''), latest_head_sha = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND provider = ? AND host = ? AND repository = ? AND pr_number = ?`,
			toState, nextDisposition, disposition.EvidenceJSON, disposition.DeferralPolicyID, disposition.DeferralPredicate,
			disposition.Containment, disposition.DeferralExpiry, disposition.AccountableRole, expires, disposition.TargetSHA,
			finding.ID, key.Provider, key.Host, key.Repository, key.Number); err != nil {
			return fmt.Errorf("update owner-disposed finding: %w", err)
		}
		transitionID, err := reviewledger.NewID("transition-")
		if err != nil {
			return err
		}
		payloadJSON, _ := json.Marshal(disposition)
		if err := appendFindingEvent(ctx, tx, key, disposition.LedgerRevision, 0, transitionID, disposition.Disposition,
			finding.ID, finding.ID, "", string(finding.State), string(toState), disposition.TargetSHA, disposition.Actor, current.BaseSHA, disposition.PolicyOwnerID,
			disposition.PolicyRevision, disposition.PolicyDigest, disposition.CoverageRevision, disposition.PlanDigest,
			disposition.EvidenceJSON, disposition.Reason, disposition.DecisionBasisJSON, disposition.RequestRevision,
			request.PayloadDigest, string(payloadJSON)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO pr_review_finding_owner_disposition (
			disposition_id, provider, host, repository, pr_number, finding_id, request_revision,
			expected_revision, ledger_revision, target_sha, policy_owner_id, policy_revision, policy_digest,
			coverage_revision, plan_digest, disposition, request_digest, evidence_json, decision_basis_json,
			reason, actor, deferral_policy_id, deferral_predicate, deferral_containment, deferral_expiry,
			deferral_accountable_role, deferral_expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
			disposition.ID, key.Provider, key.Host, key.Repository, key.Number, disposition.FindingID,
			disposition.RequestRevision, disposition.ExpectedRevision, disposition.LedgerRevision,
			disposition.TargetSHA, disposition.PolicyOwnerID, disposition.PolicyRevision, disposition.PolicyDigest,
			disposition.CoverageRevision, disposition.PlanDigest, disposition.Disposition, disposition.RequestDigest,
			disposition.EvidenceJSON, disposition.DecisionBasisJSON, disposition.Reason, disposition.Actor,
			disposition.DeferralPolicyID, disposition.DeferralPredicate, disposition.Containment,
			disposition.DeferralExpiry, disposition.AccountableRole, expires)
		if err != nil {
			return fmt.Errorf("persist owner disposition: %w", err)
		}
		return nil
	})
	if err != nil {
		return reviewledger.OwnerDisposition{}, false, err
	}
	return disposition, replay, nil
}

// ReserveReviewFindingAdmission reserves a configurable allowance ordinal for
// one exact packet. A retry with the same reservation returns the original
// record even if head, policy or harness has since changed.
func (s *Store) ReserveReviewFindingAdmission(ctx context.Context, prURL string, input reviewledger.AdmissionInput) (admission reviewledger.Admission, replay bool, err error) {
	key, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		return reviewledger.Admission{}, false, err
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return reviewledger.Admission{}, false, err
	}
	defer s.writeMu.Unlock()
	err = s.reviewBudgetTx(ctx, "reserve review finding admission", func(tx *sql.Tx, _ *gen.Queries) error {
		existing, found, err := loadReviewFindingAdmission(ctx, tx, input.ReservationID)
		if err != nil {
			return err
		}
		if found {
			if existing.Key != key || existing.AllowanceID != input.AllowanceID || existing.PacketDigest != input.PacketDigest {
				return fmt.Errorf("%w: reservation ID was reused for different authority or packet", reviewledger.ErrConflict)
			}
			admission = existing
			replay = true
			return nil
		}
		var packetReservationID string
		err = tx.QueryRowContext(ctx, `SELECT reservation_id FROM pr_review_finding_admission
			WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND allowance_id = ? AND packet_digest = ?`,
			key.Provider, key.Host, key.Repository, key.Number, input.AllowanceID, input.PacketDigest).Scan(&packetReservationID)
		if err == nil {
			return fmt.Errorf("%w: packet is already reserved as %q for this allowance", reviewledger.ErrConflict, packetReservationID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read packet admission identity: %w", err)
		}
		current, found, err := loadReviewFindingLedger(ctx, tx, key)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: no structured finding ledger exists", reviewledger.ErrInvalid)
		}
		if err := currentPRHead(ctx, tx, prURL, input.TargetSHA); err != nil {
			return err
		}
		if err := current.ValidateAdmission(input); err != nil {
			return err
		}
		var used int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pr_review_finding_admission WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND allowance_id = ?`,
			key.Provider, key.Host, key.Repository, key.Number, input.AllowanceID).Scan(&used); err != nil {
			return err
		}
		if input.Ordinal != used+1 {
			return fmt.Errorf("%w: allowance ordinal %d is out of order; next is %d", reviewledger.ErrConflict, input.Ordinal, used+1)
		}
		if input.Ordinal > input.ConfiguredLimit {
			return fmt.Errorf("%w: configured allowance is exhausted", reviewledger.ErrConflict)
		}
		admission = reviewledger.Admission{ReservationID: input.ReservationID, Key: key, AllowanceID: input.AllowanceID,
			Ordinal: input.Ordinal, ConfiguredLimit: input.ConfiguredLimit, RunID: input.RunID, TargetSHA: input.TargetSHA,
			PolicyOwnerID: input.PolicyOwnerID, PolicyRevision: input.PolicyRevision, PolicyDigest: input.PolicyDigest,
			PacketDigest: input.PacketDigest, State: "reserved", Revision: current.Revision + 1}
		result, err := tx.ExecContext(ctx, `UPDATE pr_review_finding_ledger SET revision = ?, updated_at = CURRENT_TIMESTAMP
			WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND revision = ?`,
			admission.Revision, key.Provider, key.Host, key.Repository, key.Number, input.ExpectedRevision)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: allowance reservation lost ledger compare-and-swap", reviewledger.ErrStale)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_review_finding_admission (
			reservation_id, provider, host, repository, pr_number, allowance_id, ordinal, configured_limit,
			run_id, target_sha, policy_owner_id, policy_revision, policy_digest, packet_digest, state, ledger_revision
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'reserved', ?)`,
			admission.ReservationID, key.Provider, key.Host, key.Repository, key.Number, admission.AllowanceID,
			admission.Ordinal, admission.ConfiguredLimit, admission.RunID, admission.TargetSHA, admission.PolicyOwnerID,
			admission.PolicyRevision, admission.PolicyDigest, admission.PacketDigest, admission.Revision); err != nil {
			return fmt.Errorf("persist admission reservation: %w", err)
		}
		transitionID, err := reviewledger.NewID("transition-")
		if err != nil {
			return err
		}
		payload, _ := json.Marshal(admission)
		return appendFindingEvent(ctx, tx, key, admission.Revision, 0, transitionID, "allowance_reserved", "", "", admission.RunID, "", "reserved",
			admission.TargetSHA, "ao", current.BaseSHA, admission.PolicyOwnerID, admission.PolicyRevision, admission.PolicyDigest,
			current.CoverageRevision, current.PlanDigest, "[]", "", "{}", 0, "", string(payload))
	})
	if err != nil {
		return reviewledger.Admission{}, false, err
	}
	return admission, replay, nil
}

func currentPRHead(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, prURL, expected string) error {
	head, err := readCurrentPRHead(ctx, q, prURL)
	if err != nil {
		return err
	}
	if expected == "" || head != expected {
		return fmt.Errorf("%w: current PR head %q does not match %q", reviewledger.ErrStale, head, expected)
	}
	return nil
}

func readCurrentPRHead(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, prURL string) (string, error) {
	ref, err := domain.ParseChangeRequestURL(prURL)
	if err != nil {
		return "", fmt.Errorf("%w: invalid canonical PR identity: %w", reviewledger.ErrInvalid, err)
	}
	var head string
	err = q.QueryRowContext(ctx, `SELECT head_sha FROM pr WHERE url = ?
		UNION ALL
		SELECT p.head_sha FROM pr_url_alias a JOIN pr p ON p.url = a.canonical_url WHERE a.alias_url = ?
		LIMIT 1`, ref.URL, prURL).Scan(&head)
	if err != nil {
		return "", fmt.Errorf("read current PR head: %w", err)
	}
	return head, nil
}

func loadDecisionRequest(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key reviewledger.Key, revision int64) (reviewledger.DecisionRequest, error) {
	var out reviewledger.DecisionRequest
	err := q.QueryRowContext(ctx, `SELECT request_revision, expected_revision, ledger_revision, target_sha, policy_owner_id, policy_revision,
		policy_digest, coverage_revision, plan_digest, payload_digest, payload_json, decision_basis_json
		FROM pr_review_finding_decision_request WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND request_revision = ?`,
		key.Provider, key.Host, key.Repository, key.Number, revision).Scan(&out.Revision, &out.ExpectedRevision, &out.LedgerRevision,
		&out.TargetSHA, &out.PolicyOwnerID, &out.PolicyRevision, &out.PolicyDigest, &out.CoverageRevision,
		&out.PlanDigest, &out.PayloadDigest, &out.PayloadJSON, &out.DecisionBasisJSON)
	if err != nil {
		return reviewledger.DecisionRequest{}, fmt.Errorf("load grouped owner request: %w", err)
	}
	out.FindingIDs, err = reviewledger.DecisionRequestFindingIDs([]byte(out.PayloadJSON))
	if err != nil {
		return reviewledger.DecisionRequest{}, fmt.Errorf("decode grouped owner request membership: %w", err)
	}
	return out, nil
}

func loadDecisionRequestByExpectedRevision(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key reviewledger.Key, expectedRevision int64) (reviewledger.DecisionRequest, bool, error) {
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT request_revision FROM pr_review_finding_decision_request
		WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND expected_revision = ?`,
		key.Provider, key.Host, key.Repository, key.Number, expectedRevision).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewledger.DecisionRequest{}, false, nil
	}
	if err != nil {
		return reviewledger.DecisionRequest{}, false, fmt.Errorf("find grouped owner request by CAS revision: %w", err)
	}
	request, err := loadDecisionRequest(ctx, q, key, revision)
	if err != nil {
		return reviewledger.DecisionRequest{}, false, err
	}
	return request, true, nil
}

func loadOwnerDisposition(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (reviewledger.OwnerDisposition, error) {
	var out reviewledger.OwnerDisposition
	var expires string
	err := q.QueryRowContext(ctx, `SELECT disposition_id, finding_id, request_revision, expected_revision, ledger_revision,
		target_sha, policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest, disposition,
		request_digest, evidence_json, decision_basis_json, reason, actor, deferral_policy_id, deferral_predicate,
		deferral_containment, deferral_expiry, deferral_accountable_role, COALESCE(deferral_expires_at, '')
		FROM pr_review_finding_owner_disposition WHERE disposition_id = ?`, id).Scan(&out.ID, &out.FindingID,
		&out.RequestRevision, &out.ExpectedRevision, &out.LedgerRevision, &out.TargetSHA, &out.PolicyOwnerID,
		&out.PolicyRevision, &out.PolicyDigest, &out.CoverageRevision, &out.PlanDigest, &out.Disposition,
		&out.RequestDigest, &out.EvidenceJSON, &out.DecisionBasisJSON, &out.Reason, &out.Actor, &out.DeferralPolicyID,
		&out.DeferralPredicate, &out.Containment, &out.DeferralExpiry, &out.AccountableRole, &expires)
	if err != nil {
		return reviewledger.OwnerDisposition{}, fmt.Errorf("read owner disposition: %w", err)
	}
	if expires != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, expires); err == nil {
			out.ExpiresAt = parsed
		}
	}
	return out, nil
}

func loadReviewFindingAdmission(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (reviewledger.Admission, bool, error) {
	var out reviewledger.Admission
	err := q.QueryRowContext(ctx, `SELECT provider, host, repository, pr_number, reservation_id, allowance_id,
		ordinal, configured_limit, run_id, target_sha, policy_owner_id, policy_revision, policy_digest,
		packet_digest, state, ledger_revision FROM pr_review_finding_admission WHERE reservation_id = ?`, id).Scan(
		&out.Key.Provider, &out.Key.Host, &out.Key.Repository, &out.Key.Number, &out.ReservationID,
		&out.AllowanceID, &out.Ordinal, &out.ConfiguredLimit, &out.RunID, &out.TargetSHA, &out.PolicyOwnerID,
		&out.PolicyRevision, &out.PolicyDigest, &out.PacketDigest, &out.State, &out.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewledger.Admission{}, false, nil
	}
	if err != nil {
		return reviewledger.Admission{}, false, fmt.Errorf("read admission reservation: %w", err)
	}
	return out, true, nil
}

func ownerDispositionState(f reviewledger.Finding, disposition string) (reviewledger.FindingState, string, error) {
	switch disposition {
	case "confirmed":
		if f.State != reviewledger.StateOpen && f.State != reviewledger.StateHeld {
			return "", "", fmt.Errorf("%w: only an open or held finding can be confirmed", reviewledger.ErrInvalid)
		}
		return reviewledger.StateConfirmed, "blocking", nil
	case "rejected":
		if f.State == reviewledger.StateResolved || f.State == reviewledger.StateRejected {
			return "", "", fmt.Errorf("%w: resolved finding cannot be rejected again", reviewledger.ErrConflict)
		}
		return reviewledger.StateRejected, "advisory", nil
	case "resolved":
		if f.State != reviewledger.StateOpen && f.State != reviewledger.StateHeld && f.State != reviewledger.StateConfirmed && f.State != reviewledger.StateDeferred {
			return "", "", fmt.Errorf("%w: finding is not unresolved", reviewledger.ErrInvalid)
		}
		return reviewledger.StateResolved, string(f.Disposition), nil
	case "deferred":
		if f.State != reviewledger.StateOpen && f.State != reviewledger.StateConfirmed {
			return "", "", fmt.Errorf("%w: only an open optional finding can be deferred", reviewledger.ErrInvalid)
		}
		return reviewledger.StateDeferred, string(f.Disposition), nil
	default:
		return "", "", fmt.Errorf("%w: unknown owner disposition", reviewledger.ErrInvalid)
	}
}

func appendFindingEvent(ctx context.Context, tx *sql.Tx, key reviewledger.Key, revision int64, ordinal int, id, kind, findingID, priorID, runID, from, to, head, actor, baseSHA, owner, policyRevision, policyDigest string, coverageRevision int64, planDigest, evidence, reason, basis string, requestRevision int64, requestDigest, payload string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO pr_review_finding_transition (
		transition_id, provider, host, repository, pr_number, ledger_revision, ordinal, finding_id, transition,
		previous_finding_id, run_id, actor, base_sha, head_sha, policy_owner_id, policy_revision, policy_digest, coverage_revision,
		plan_digest, from_state, to_state, evidence_json, reason, decision_basis_json,
		owner_request_revision, owner_request_payload_digest, transition_payload_json
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, key.Provider, key.Host, key.Repository, key.Number, revision, ordinal, findingID, kind, priorID, runID, actor, baseSHA, head,
		owner, policyRevision, policyDigest, coverageRevision, planDigest, from, to, evidence, reason, basis,
		requestRevision, requestDigest, payload)
	if err != nil {
		return fmt.Errorf("append review finding event: %w", err)
	}
	return nil
}

func writeDecisionRequest(ctx context.Context, tx *sql.Tx, key reviewledger.Key, current reviewledger.Ledger, request reviewledger.DecisionRequest, transitionID string) error {
	result, err := tx.ExecContext(ctx, `UPDATE pr_review_finding_ledger SET
			revision = ?, owner_request_revision = ?, owner_request_payload_digest = ?, decision_basis_json = ?, updated_at = CURRENT_TIMESTAMP
			WHERE provider = ? AND host = ? AND repository = ? AND pr_number = ? AND revision = ?`,
		request.LedgerRevision, request.Revision, request.PayloadDigest, request.DecisionBasisJSON,
		key.Provider, key.Host, key.Repository, key.Number, request.ExpectedRevision)
	if err != nil {
		return fmt.Errorf("advance grouped request revision: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: grouped request lost ledger compare-and-swap", reviewledger.ErrStale)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pr_review_finding_decision_request (
			provider, host, repository, pr_number, request_revision, expected_revision, ledger_revision, target_sha,
			policy_owner_id, policy_revision, policy_digest, coverage_revision, plan_digest,
			payload_digest, payload_json, decision_basis_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		key.Provider, key.Host, key.Repository, key.Number, request.Revision, request.ExpectedRevision, request.LedgerRevision,
		request.TargetSHA, request.PolicyOwnerID, request.PolicyRevision, request.PolicyDigest,
		request.CoverageRevision, request.PlanDigest, request.PayloadDigest, request.PayloadJSON, request.DecisionBasisJSON); err != nil {
		return fmt.Errorf("persist grouped owner request: %w", err)
	}
	if err := appendFindingEvent(ctx, tx, key, request.LedgerRevision, 0, transitionID, "owner_request", "", "", "", "", "", request.TargetSHA, "ao", current.BaseSHA,
		request.PolicyOwnerID, request.PolicyRevision, request.PolicyDigest, request.CoverageRevision,
		request.PlanDigest, "[]", "", request.DecisionBasisJSON, request.Revision,
		request.PayloadDigest, request.PayloadJSON); err != nil {
		return err
	}
	return nil
}
