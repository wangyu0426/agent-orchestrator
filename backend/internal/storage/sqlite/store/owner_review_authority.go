package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

// RegisterOwnerReviewPolicy appends an authorized policy revision and moves
// the current pointer in one transaction. The provider performs input
// validation; storage independently checks the content hashes and CAS lineage.
func (s *Store) RegisterOwnerReviewPolicy(ctx context.Context, in reviewauthority.Registration) (reviewauthority.Revision, error) {
	if err := validateOwnerReviewRegistration(in); err != nil {
		return reviewauthority.Revision{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND archived_at IS NULL)`, in.ProjectID).Scan(&active); err != nil {
		return reviewauthority.Revision{}, err
	}
	if !active {
		return reviewauthority.Revision{}, reviewauthority.ErrMissing
	}

	var currentSequence int64
	var currentDigest string
	err = tx.QueryRowContext(ctx, `SELECT sequence, policy_digest FROM owner_review_policy_current WHERE project_id=? AND source_id=?`, in.ProjectID, in.SourceID).
		Scan(&currentSequence, &currentDigest)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if in.Sequence != 1 || in.ExpectedPreviousDigest != "" || in.PreviousDigest != "" {
			return reviewauthority.Revision{}, reviewauthority.ErrConflict
		}
	case err != nil:
		return reviewauthority.Revision{}, err
	default:
		if in.ExpectedPreviousDigest == "" || currentDigest != in.ExpectedPreviousDigest ||
			in.PreviousDigest != currentDigest || in.Sequence != currentSequence+1 {
			return reviewauthority.Revision{}, reviewauthority.ErrConflict
		}
	}

	pin, err := in.Policy.Pin()
	if err != nil {
		return reviewauthority.Revision{}, fmt.Errorf("%w: policy pin: %w", reviewauthority.ErrInvalid, err)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(in.Policy.Acceptance)
	if err != nil {
		return reviewauthority.Revision{}, fmt.Errorf("%w: acceptance snapshot: %w", reviewauthority.ErrInvalid, err)
	}
	createdAt := in.Authorization.AuthorizedAt.UTC()
	revision := reviewauthority.Revision{
		ProjectID: in.ProjectID, SourceID: in.SourceID, Sequence: in.Sequence, Policy: in.Policy,
		PolicyPin: pin, AcceptanceDigest: acceptanceDigest, PreviousDigest: in.PreviousDigest,
		Authorization: in.Authorization, CreatedAt: createdAt, Active: true,
	}
	revision.LineageDigest = reviewauthority.NewRevisionDigest(in.ProjectID, in.SourceID, in.Sequence,
		in.PreviousDigest, pin.Digest, acceptanceDigest, in.Authorization)
	if err := reviewauthority.ValidateRevision(revision); err != nil {
		return reviewauthority.Revision{}, err
	}
	policyJSON, err := json.Marshal(in.Policy)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	acceptanceJSON, err := json.Marshal(in.Policy.Acceptance)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	authorizationJSON, err := json.Marshal(in.Authorization)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO owner_review_policy_revision
		(project_id,source_id,sequence,owner_id,policy_revision,policy_digest,acceptance_digest,previous_policy_digest,lineage_digest,policy_json,acceptance_json,authorization_json,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.ProjectID, in.SourceID, in.Sequence, in.Policy.OwnerID, in.Policy.Revision,
		pin.Digest, acceptanceDigest, in.PreviousDigest, revision.LineageDigest, string(policyJSON), string(acceptanceJSON), string(authorizationJSON), createdAt); err != nil {
		if isSQLiteUnique(err) {
			return reviewauthority.Revision{}, reviewauthority.ErrConflict
		}
		return reviewauthority.Revision{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO owner_review_policy_event
		(project_id,source_id,sequence,event_type,policy_digest,expected_previous_digest,authorization_json,created_at)
		VALUES(?,?,?,'registered',?,?,?,?)`, in.ProjectID, in.SourceID, in.Sequence, pin.Digest, in.ExpectedPreviousDigest, string(authorizationJSON), createdAt); err != nil {
		return reviewauthority.Revision{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO owner_review_policy_current(project_id,source_id,sequence,policy_digest,status,updated_at)
		VALUES(?,?,?,?,'active',?) ON CONFLICT(project_id,source_id) DO UPDATE SET sequence=excluded.sequence,
		policy_digest=excluded.policy_digest,status='active',updated_at=excluded.updated_at`, in.ProjectID, in.SourceID, in.Sequence, pin.Digest, createdAt); err != nil {
		return reviewauthority.Revision{}, err
	}
	if err := tx.Commit(); err != nil {
		return reviewauthority.Revision{}, err
	}
	return revision, nil
}

// GetCurrentOwnerReviewPolicy returns the current revision, including its
// revoked state. Callers decide whether the source is usable.
func (s *Store) GetCurrentOwnerReviewPolicy(ctx context.Context, projectID, sourceID string) (reviewauthority.Revision, error) {
	var sequence int64
	var digest, status string
	if err := s.readDB.QueryRowContext(ctx, `SELECT sequence,policy_digest,status FROM owner_review_policy_current WHERE project_id=? AND source_id=?`, projectID, sourceID).
		Scan(&sequence, &digest, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return reviewauthority.Revision{}, reviewauthority.ErrMissing
		}
		return reviewauthority.Revision{}, err
	}
	revision, err := s.getOwnerReviewPolicyRevision(ctx, s.readDB, projectID, sourceID, sequence)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	if digest != revision.PolicyPin.Digest {
		return reviewauthority.Revision{}, reviewauthority.ErrStale
	}
	revision.Active = status == "active"
	return revision, nil
}

// RevokeOwnerReviewPolicy records revocation as an append-only event and marks
// only the mutable current pointer. Policy and acceptance bytes remain intact.
func (s *Store) RevokeOwnerReviewPolicy(ctx context.Context, projectID, sourceID, expectedDigest string, authorization reviewauthority.Authorization) (reviewauthority.Revision, error) {
	if projectID == "" || sourceID == "" || expectedDigest == "" {
		return reviewauthority.Revision{}, reviewauthority.ErrInvalid
	}
	if err := reviewauthority.ValidateAuthorization(authorization); err != nil {
		return reviewauthority.Revision{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var sequence int64
	var currentDigest, status string
	if err := tx.QueryRowContext(ctx, `SELECT sequence,policy_digest,status FROM owner_review_policy_current WHERE project_id=? AND source_id=?`, projectID, sourceID).
		Scan(&sequence, &currentDigest, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return reviewauthority.Revision{}, reviewauthority.ErrMissing
		}
		return reviewauthority.Revision{}, err
	}
	if currentDigest != expectedDigest || status != "active" {
		if status == "revoked" {
			return reviewauthority.Revision{}, reviewauthority.ErrRevoked
		}
		return reviewauthority.Revision{}, reviewauthority.ErrConflict
	}
	authorizationJSON, err := json.Marshal(authorization)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	revokedAt := authorization.AuthorizedAt.UTC()
	result, err := tx.ExecContext(ctx, `UPDATE owner_review_policy_current SET status='revoked',updated_at=?
		WHERE project_id=? AND source_id=? AND sequence=? AND policy_digest=? AND status='active'`, revokedAt, projectID, sourceID, sequence, expectedDigest)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return reviewauthority.Revision{}, reviewauthority.ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO owner_review_policy_event
		(project_id,source_id,sequence,event_type,policy_digest,expected_previous_digest,authorization_json,created_at)
		VALUES(?,?,?,'revoked',?,?,?,?)`, projectID, sourceID, sequence, expectedDigest, expectedDigest, string(authorizationJSON), revokedAt); err != nil {
		return reviewauthority.Revision{}, err
	}
	revision, err := s.getOwnerReviewPolicyRevision(ctx, tx, projectID, sourceID, sequence)
	if err != nil {
		return reviewauthority.Revision{}, err
	}
	revision.Active = false
	if err := tx.Commit(); err != nil {
		return reviewauthority.Revision{}, err
	}
	return revision, nil
}

// PinOwnerReviewAuthorityRun persists a revision snapshot and marks the run as
// strict in the existing review evidence envelope so older readers fail closed.
func (s *Store) PinOwnerReviewAuthorityRun(ctx context.Context, runID string, revision reviewauthority.Revision) (reviewauthority.RunPin, error) {
	if runID == "" || !revision.Active {
		return reviewauthority.RunPin{}, reviewauthority.ErrInvalid
	}
	if err := reviewauthority.ValidateRevision(revision); err != nil {
		return reviewauthority.RunPin{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return reviewauthority.RunPin{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var currentSequence int64
	var currentDigest, currentStatus string
	if err := tx.QueryRowContext(ctx, `SELECT sequence,policy_digest,status FROM owner_review_policy_current WHERE project_id=? AND source_id=?`, revision.ProjectID, revision.SourceID).
		Scan(&currentSequence, &currentDigest, &currentStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return reviewauthority.RunPin{}, reviewauthority.ErrMissing
		}
		return reviewauthority.RunPin{}, err
	}
	if currentSequence != revision.Sequence || currentDigest != revision.PolicyPin.Digest || currentStatus != "active" {
		return reviewauthority.RunPin{}, reviewauthority.ErrStale
	}
	var prURL, targetSHA, evidenceJSON, triggerSource, runStatus, runProjectID string
	if err := tx.QueryRowContext(ctx, `SELECT r.pr_url,r.target_sha,r.review_evidence_json,r.trigger_source,r.status,s.project_id
		FROM review_run r JOIN sessions s ON s.id=r.session_id WHERE r.id=?`, runID).
		Scan(&prURL, &targetSHA, &evidenceJSON, &triggerSource, &runStatus, &runProjectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return reviewauthority.RunPin{}, reviewauthority.ErrMissing
		}
		return reviewauthority.RunPin{}, err
	}
	if prURL == "" || targetSHA == "" || runProjectID != revision.ProjectID || triggerSource != "auto" || runStatus != "running" {
		return reviewauthority.RunPin{}, reviewauthority.ErrInvalid
	}
	pinnedAt := time.Now().UTC()
	pin := reviewauthority.RunPin{
		RunID: runID, PRURL: prURL, TargetSHA: targetSHA, ProjectID: revision.ProjectID, SourceID: revision.SourceID,
		Sequence: revision.Sequence, PolicyDigest: revision.PolicyPin.Digest, AcceptanceDigest: revision.AcceptanceDigest,
		LineageDigest: revision.LineageDigest, Snapshot: revision, PinnedAt: pinnedAt,
	}
	pin.PinDigest = reviewauthority.NewRunPinDigest(runID, prURL, targetSHA, revision.ProjectID, revision.SourceID, revision.Sequence,
		revision.PolicyPin.Digest, revision.AcceptanceDigest, revision.LineageDigest)
	if err := reviewauthority.ValidateRunPin(pin); err != nil {
		return reviewauthority.RunPin{}, err
	}
	if previous, found, err := getOwnerReviewRunPin(ctx, tx, runID); err != nil {
		return reviewauthority.RunPin{}, err
	} else if found {
		if previous.PinDigest != pin.PinDigest {
			return reviewauthority.RunPin{}, reviewauthority.ErrConflict
		}
		return previous, nil
	}
	snapshotJSON, err := json.Marshal(pin)
	if err != nil {
		return reviewauthority.RunPin{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO owner_review_run_authority_pin
		(run_id,pr_url,target_sha,project_id,source_id,sequence,policy_digest,acceptance_digest,lineage_digest,pin_digest,snapshot_json,pinned_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, pin.RunID, pin.PRURL, pin.TargetSHA, pin.ProjectID, pin.SourceID, pin.Sequence,
		pin.PolicyDigest, pin.AcceptanceDigest, pin.LineageDigest, pin.PinDigest, string(snapshotJSON), pinnedAt); err != nil {
		if isSQLiteUnique(err) {
			return reviewauthority.RunPin{}, reviewauthority.ErrConflict
		}
		return reviewauthority.RunPin{}, err
	}
	if err := markRunAuthorityPinned(ctx, tx, runID, evidenceJSON, pin.PinDigest); err != nil {
		return reviewauthority.RunPin{}, err
	}
	if err := tx.Commit(); err != nil {
		return reviewauthority.RunPin{}, err
	}
	return pin, nil
}

// GetOwnerReviewAuthorityRunPin reads the immutable snapshot by run identity.
func (s *Store) GetOwnerReviewAuthorityRunPin(ctx context.Context, runID string) (reviewauthority.RunPin, error) {
	pin, found, err := getOwnerReviewRunPin(ctx, s.readDB, runID)
	if err != nil {
		return reviewauthority.RunPin{}, err
	}
	if !found {
		return reviewauthority.RunPin{}, reviewauthority.ErrMissing
	}
	return pin, nil
}

func validateOwnerReviewRegistration(in reviewauthority.Registration) error {
	if in.ProjectID == "" || in.SourceID == "" || in.Policy.SourceID != in.SourceID ||
		in.Policy.SourceKind != reviewcontract.PolicySourceOwnerConfig || in.Sequence < 1 ||
		in.Policy.Revision == "" || in.PreviousDigest != in.ExpectedPreviousDigest {
		return reviewauthority.ErrInvalid
	}
	if err := reviewauthority.ValidateAuthorization(in.Authorization); err != nil {
		return err
	}
	if _, err := in.Policy.Pin(); err != nil {
		return fmt.Errorf("%w: policy pin: %w", reviewauthority.ErrInvalid, err)
	}
	return nil
}

func (s *Store) getOwnerReviewPolicyRevision(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID, sourceID string, sequence int64) (reviewauthority.Revision, error) {
	var ownerID, policyRevision, policyDigest, acceptanceDigest, previousDigest, lineageDigest string
	var policyJSON, acceptanceJSON, authorizationJSON string
	var createdAt time.Time
	if err := q.QueryRowContext(ctx, `SELECT owner_id,policy_revision,policy_digest,acceptance_digest,previous_policy_digest,
		lineage_digest,policy_json,acceptance_json,authorization_json,created_at FROM owner_review_policy_revision
		WHERE project_id=? AND source_id=? AND sequence=?`, projectID, sourceID, sequence).
		Scan(&ownerID, &policyRevision, &policyDigest, &acceptanceDigest, &previousDigest, &lineageDigest,
			&policyJSON, &acceptanceJSON, &authorizationJSON, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return reviewauthority.Revision{}, reviewauthority.ErrMissing
		}
		return reviewauthority.Revision{}, err
	}
	var policy reviewcontract.Policy
	var acceptance []reviewcontract.AcceptanceClause
	var authorization reviewauthority.Authorization
	if err := json.Unmarshal([]byte(policyJSON), &policy); err != nil {
		return reviewauthority.Revision{}, reviewauthority.ErrInvalid
	}
	if err := json.Unmarshal([]byte(acceptanceJSON), &acceptance); err != nil {
		return reviewauthority.Revision{}, reviewauthority.ErrInvalid
	}
	if err := json.Unmarshal([]byte(authorizationJSON), &authorization); err != nil {
		return reviewauthority.Revision{}, reviewauthority.ErrInvalid
	}
	if !equalAcceptance(policy.Acceptance, acceptance) || policy.OwnerID != ownerID || policy.Revision != policyRevision {
		return reviewauthority.Revision{}, reviewauthority.ErrStale
	}
	pin, err := policy.Pin()
	if err != nil || pin.Digest != policyDigest {
		return reviewauthority.Revision{}, reviewauthority.ErrStale
	}
	revision := reviewauthority.Revision{ProjectID: projectID, SourceID: sourceID, Sequence: sequence, Policy: policy,
		PolicyPin: pin, AcceptanceDigest: acceptanceDigest, PreviousDigest: previousDigest, LineageDigest: lineageDigest,
		Authorization: authorization, CreatedAt: createdAt, Active: true}
	if err := reviewauthority.ValidateRevision(revision); err != nil {
		return reviewauthority.Revision{}, err
	}
	return revision, nil
}

func getOwnerReviewRunPin(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, runID string) (reviewauthority.RunPin, bool, error) {
	var raw string
	var storedPRURL, storedTargetSHA, storedProjectID, storedSourceID, storedPolicyDigest, storedAcceptanceDigest string
	var storedLineageDigest, storedPinDigest string
	var storedSequence int64
	var storedPinnedAt time.Time
	err := q.QueryRowContext(ctx, `SELECT pr_url,target_sha,project_id,source_id,sequence,policy_digest,acceptance_digest,
		lineage_digest,pin_digest,snapshot_json,pinned_at FROM owner_review_run_authority_pin WHERE run_id=?`, runID).
		Scan(&storedPRURL, &storedTargetSHA, &storedProjectID, &storedSourceID, &storedSequence, &storedPolicyDigest,
			&storedAcceptanceDigest, &storedLineageDigest, &storedPinDigest, &raw, &storedPinnedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return reviewauthority.RunPin{}, false, nil
	}
	if err != nil {
		return reviewauthority.RunPin{}, false, err
	}
	var pin reviewauthority.RunPin
	if err := json.Unmarshal([]byte(raw), &pin); err != nil {
		return reviewauthority.RunPin{}, false, reviewauthority.ErrInvalid
	}
	if pin.RunID != runID || pin.PRURL != storedPRURL || pin.TargetSHA != storedTargetSHA || pin.ProjectID != storedProjectID ||
		pin.SourceID != storedSourceID || pin.Sequence != storedSequence || pin.PolicyDigest != storedPolicyDigest ||
		pin.AcceptanceDigest != storedAcceptanceDigest || pin.LineageDigest != storedLineageDigest || pin.PinDigest != storedPinDigest ||
		!pin.PinnedAt.Equal(storedPinnedAt) {
		return reviewauthority.RunPin{}, false, reviewauthority.ErrInvalid
	}
	if err := reviewauthority.ValidateRunPin(pin); err != nil {
		return reviewauthority.RunPin{}, false, err
	}
	return pin, true, nil
}

func markRunAuthorityPinned(ctx context.Context, tx *sql.Tx, runID, evidenceJSON, pinDigest string) error {
	var envelope strictEvidence
	if evidenceJSON != "" {
		if err := json.Unmarshal([]byte(evidenceJSON), &envelope); err != nil {
			return reviewauthority.ErrInvalid
		}
		if envelope.StrictPlanDigest == "" {
			var plan domain.ReviewEvidencePlan
			if err := json.Unmarshal([]byte(evidenceJSON), &plan); err == nil && plan.Version != 0 {
				envelope.Plan = &plan
			}
		}
	}
	if envelope.StrictAuthorityPinDigest != "" && envelope.StrictAuthorityPinDigest != pinDigest {
		return reviewauthority.ErrConflict
	}
	envelope.StrictAuthorityPinDigest = pinDigest
	if envelope.StrictPlanDigest == "" {
		// This marker is intentionally not a valid full plan digest. Existing
		// strict-aware readers see a strict run with missing plan and fail closed.
		envelope.StrictPlanDigest = "authority-pin:" + pinDigest
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE review_run SET review_evidence_json=? WHERE id=?`, string(encoded), runID)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return reviewauthority.ErrMissing
	}
	return nil
}

func equalAcceptance(a, b []reviewcontract.AcceptanceClause) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
