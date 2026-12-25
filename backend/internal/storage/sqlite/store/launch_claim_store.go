//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/cmdoutbox"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/launchclaim"
	"github.com/aoagents/agent-orchestrator/backend/internal/launchsettle"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const launchClaimColumns = `id, request_key, variant, session_id, attempt_id, intent_id, policy_version,
quota_decision, quota_evidence, evidence_observed_at, evidence_valid_until, capacity_mode, state,
receipt, release_reason, created_at`

// CommitLaunchClaim commits exactly one launch claim and its launch command
// intent in one fenced transaction, bound to the existing session seed and task
// attempt. A retry of the same request key converges on the stored claim, also
// while the admission gate is closed, because it is not a new admission. A
// closed gate, an exhausted route, stale evidence, a seed not bound to the
// attempt or a seed already holding a live claim commit nothing.
func (s *Store) CommitLaunchClaim(ctx context.Context, fence bootepoch.Fence, req launchclaim.Request, now time.Time) (launchclaim.Claim, error) {
	if err := req.Validate(); err != nil {
		return launchclaim.Claim{}, err
	}
	var out launchclaim.Claim
	err := s.CommitFenced(ctx, fence, "commit launch claim", func(db gen.DBTX) error {
		id := launchclaim.ID(req.Key)
		existing, err := scanLaunchClaim(db.QueryRowContext(ctx,
			`SELECT `+launchClaimColumns+` FROM launch_claims WHERE request_key = ?`, req.Key))
		switch {
		case err == nil:
			if existing.Variant != req.Variant || existing.SessionID != req.SessionID ||
				existing.AttemptID != req.AttemptID || existing.PolicyVersion != req.PolicyVersion {
				return launchclaim.ErrConflictingRequest
			}
			out = existing
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var open int
		if err := db.QueryRowContext(ctx, `SELECT open FROM launch_admission_gate WHERE id = 1`).Scan(&open); err != nil {
			return fmt.Errorf("read admission gate: %w", err)
		}
		if open != 1 {
			return launchclaim.ErrAdmissionsDisabled
		}
		var project string
		if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT project_id FROM sessions WHERE id = ?), '')`, req.SessionID).Scan(&project); err != nil {
			return err
		}
		scope := ""
		if project != "" {
			scope = drainbarrier.ProjectScope(project)
		}
		if err := requireAdmissionOpen(ctx, db, scope); err != nil {
			return err
		}
		admission, err := launchclaim.Evaluate(req, now)
		if err != nil {
			return err
		}
		var attempt sql.NullString
		var terminated bool
		err = db.QueryRowContext(ctx, `SELECT task_attempt_id, is_terminated FROM sessions WHERE id = ?`, req.SessionID).
			Scan(&attempt, &terminated)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (terminated || !attempt.Valid || attempt.String != req.AttemptID)) {
			return launchclaim.ErrSeedMismatch
		}
		if err != nil {
			return err
		}
		var live int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM launch_claims WHERE session_id = ? AND state <> 'released'`, req.SessionID).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return launchclaim.ErrSessionClaimed
		}
		payload, err := json.Marshal(struct {
			Key, Variant, Session, Attempt, Policy, Decision string
		}{req.Key, string(req.Variant), req.SessionID, req.AttemptID, req.PolicyVersion, string(admission.Decision)})
		if err != nil {
			return err
		}
		intent, err := AppendCommandIntentTx(ctx, db, cmdoutbox.Intent{
			Origin: launchclaim.IntentOrigin, Kind: launchclaim.IntentKind, Target: req.SessionID,
			Revision: req.Key, PayloadRef: "launch-claim:" + id, Digest: cmdoutbox.Digest(payload),
		}, now)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `
INSERT INTO launch_claims (id, request_key, variant, session_id, attempt_id, intent_id, policy_version,
    quota_decision, quota_evidence, evidence_observed_at, evidence_valid_until, capacity_mode, state, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'claimed', ?)`,
			id, req.Key, string(req.Variant), req.SessionID, req.AttemptID, intent.ID, req.PolicyVersion,
			string(admission.Decision), admission.EvidenceRaw, nullTime(admission.ObservedAt), nullTime(admission.ValidUntil),
			launchclaim.CapacityUnbounded, now.UTC()); err != nil {
			return err
		}
		out, err = scanLaunchClaim(db.QueryRowContext(ctx, `SELECT `+launchClaimColumns+` FROM launch_claims WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return launchclaim.Claim{}, err
	}
	return out, nil
}

// ConfirmLaunchClaim settles a claim once its launch effect was received.
func (s *Store) ConfirmLaunchClaim(ctx context.Context, fence bootepoch.Fence, id, receipt string, now time.Time) error {
	if strings.TrimSpace(receipt) == "" {
		return cmdoutbox.ErrReceiptRequired
	}
	return s.CommitFenced(ctx, fence, "confirm launch claim", func(db gen.DBTX) error {
		if err := refuseOpenSettlement(ctx, db, id); err != nil {
			return err
		}
		res, err := db.ExecContext(ctx, `
UPDATE launch_claims SET state = 'confirmed', receipt = ?, settled_at = ? WHERE id = ? AND state = 'claimed'`,
			receipt, now.UTC(), id)
		if err != nil {
			return err
		}
		return requireOneRow(res, launchclaim.ErrNotSettleable)
	})
}

// MinReceiptKeyLen is the shortest receiver key the store accepts.
const MinReceiptKeyLen = 32

// Option configures a Store at construction.
type Option func(*Store)

// WithLaunchReceiptKey binds the key shared with the receiver's adapter at
// construction. The store has no method to install, replace or clear it
// afterwards, so a caller holding an opened Store cannot choose the key. Only
// the trusted wiring that opens the store and builds the receiver adapter
// passes it. A key shorter than MinReceiptKeyLen is ignored, which leaves
// receipts refused and every ambiguous claim held. Without the option the
// store refuses all receipts.
func WithLaunchReceiptKey(key []byte) Option {
	return func(s *Store) {
		if len(key) >= MinReceiptKeyLen {
			s.launchReceiptVerifier.Store(&launchclaim.HMACVerifier{Key: append([]byte(nil), key...)})
		}
	}
}

func (s *Store) verifyNoLaunch(intentID string, attempt int64, receiver, receipt string) error {
	v := s.launchReceiptVerifier.Load()
	if v == nil {
		return launchclaim.ErrReceiptUntrusted
	}
	return v.VerifyNoLaunch(intentID, attempt, receiver, receipt)
}

// RecordLaunchNoLaunchReceipt persists the receiver's negative receipt for a
// launch intent: its durable statement that nothing launched. It is accepted
// only for a pending intent that was handed out before, and it covers exactly
// the attempts made so far, so a later attempt voids it. The receipt must
// authenticate against the installed verifier for this intent and attempt, and
// is verified again at release, so a row written any other way is never honored.
func (s *Store) RecordLaunchNoLaunchReceipt(ctx context.Context, fence bootepoch.Fence, intentID, receiver, receipt string, now time.Time) error {
	if strings.TrimSpace(receiver) == "" || strings.TrimSpace(receipt) == "" {
		return cmdoutbox.ErrReceiptRequired
	}
	return s.CommitFenced(ctx, fence, "record launch no-launch receipt", func(db gen.DBTX) error {
		var state string
		var attempts int64
		err := db.QueryRowContext(ctx, `SELECT state, attempts FROM command_intents WHERE id = ? AND effect_kind = ?`,
			intentID, launchclaim.IntentKind).Scan(&state, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return launchclaim.ErrNotSettleable
		}
		if err != nil {
			return err
		}
		if state != cmdoutbox.StatePending || attempts < 1 {
			return launchclaim.ErrLaunchInFlight
		}
		if err := s.verifyNoLaunch(intentID, attempts, receiver, receipt); err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
INSERT INTO launch_no_launch_receipts (intent_id, receiver, receipt, covers_attempts, recorded_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (intent_id) DO UPDATE SET receiver = excluded.receiver, receipt = excluded.receipt,
    covers_attempts = excluded.covers_attempts, recorded_at = excluded.recorded_at`,
			intentID, receiver, receipt, attempts, now.UTC())
		return err
	})
}

// ReleaseLaunchClaim rolls back a claim whose launch did not happen, and
// cancels its still-pending launch intent in the same transaction. A database
// state cannot retract an external send, so the claim and the seed stay held
// unless the store itself holds evidence that no launch occurred: the intent
// was never handed to a deliverer (attempts is zero), or a persisted
// receiver-side negative receipt covers every attempt made. A claimed intent
// may be mid-send and an acknowledged one was delivered; both are refused. A
// returned send without a covering receipt stays ambiguous. Nothing releases a
// claim by elapsed time or on the caller's say-so.
func (s *Store) ReleaseLaunchClaim(ctx context.Context, fence bootepoch.Fence, id, reason string, now time.Time) error {
	if strings.TrimSpace(reason) == "" {
		return launchclaim.ErrInvalidRequest
	}
	return s.CommitFenced(ctx, fence, "release launch claim", func(db gen.DBTX) error {
		if err := refuseOpenSettlement(ctx, db, id); err != nil {
			return err
		}
		var intentID, origin, intentState string
		var attempts int64
		err := db.QueryRowContext(ctx, `
SELECT lc.intent_id, ci.origin, ci.state, ci.attempts FROM launch_claims lc JOIN command_intents ci ON ci.id = lc.intent_id
WHERE lc.id = ? AND lc.state = 'claimed'`, id).Scan(&intentID, &origin, &intentState, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return launchclaim.ErrNotSettleable
		}
		if err != nil {
			return err
		}
		if intentState != cmdoutbox.StatePending {
			return launchclaim.ErrLaunchInFlight
		}
		evidence := launchclaim.NeverSent
		if attempts > 0 {
			var receiver, receipt string
			err := db.QueryRowContext(ctx,
				`SELECT receiver, receipt FROM launch_no_launch_receipts WHERE intent_id = ? AND covers_attempts = ?`,
				intentID, attempts).Scan(&receiver, &receipt)
			if errors.Is(err, sql.ErrNoRows) {
				return launchclaim.ErrLaunchAmbiguous
			}
			if err != nil {
				return err
			}
			if err := s.verifyNoLaunch(intentID, attempts, receiver, receipt); err != nil {
				return fmt.Errorf("%w: %w", launchclaim.ErrLaunchAmbiguous, err)
			}
			evidence = receiver + ":" + receipt
		}
		res, err := db.ExecContext(ctx, `
UPDATE command_intents SET state = 'acknowledged', receipt = ?, acknowledged_at = ?, last_error = '',
    claim_token = 'launchclaim-release', claim_epoch = ?
WHERE id = ? AND state = 'pending'`, "cancelled:"+reason, now.UTC(), fence.Epoch, intentID)
		if err != nil {
			return err
		}
		if err := requireOneRow(res, launchclaim.ErrLaunchInFlight); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO command_intent_watermarks (origin, applied_seq) VALUES (?, 0) ON CONFLICT (origin) DO NOTHING`, origin); err != nil {
			return err
		}
		if err := advanceIntentWatermark(ctx, db, origin); err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
UPDATE launch_claims SET state = 'released', release_reason = ?, no_launch_receipt = ?, settled_at = ? WHERE id = ?`,
			reason, evidence, now.UTC(), id)
		return err
	})
}

// SetLaunchAdmissionOpen opens or closes the gate for new claims. Closing it
// never touches an existing claim, uncertain ones included.
func (s *Store) SetLaunchAdmissionOpen(ctx context.Context, fence bootepoch.Fence, open bool, now time.Time) error {
	return s.CommitFenced(ctx, fence, "set launch admission gate", func(db gen.DBTX) error {
		_, err := db.ExecContext(ctx, `UPDATE launch_admission_gate SET open = ?, updated_at = ? WHERE id = 1`, open, now.UTC())
		return err
	})
}

// LaunchAdmissionOpen reports whether new claims may be committed.
func (s *Store) LaunchAdmissionOpen(ctx context.Context) (bool, error) {
	var open int
	if err := s.readDB.QueryRowContext(ctx, `SELECT open FROM launch_admission_gate WHERE id = 1`).Scan(&open); err != nil {
		return false, err
	}
	return open == 1, nil
}

// GetLaunchClaim returns the claim for a request key.
func (s *Store) GetLaunchClaim(ctx context.Context, key string) (launchclaim.Claim, bool, error) {
	c, err := scanLaunchClaim(s.readDB.QueryRowContext(ctx, `SELECT `+launchClaimColumns+` FROM launch_claims WHERE request_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return launchclaim.Claim{}, false, nil
	}
	return c, err == nil, err
}

// ListLiveLaunchClaims returns every claim that is not released, uncertain
// ones included, oldest first.
func (s *Store) ListLiveLaunchClaims(ctx context.Context) ([]launchclaim.Claim, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT `+launchClaimColumns+` FROM launch_claims WHERE state <> 'released' ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list live launch claims: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []launchclaim.Claim
	for rows.Next() {
		c, err := scanLaunchClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ReconcileLaunchClaims rebuilds the claim picture from stored claims and the
// host inventory. It reads only, so a rebuilt view never discards a claim.
func (s *Store) ReconcileLaunchClaims(ctx context.Context, inv launchclaim.Inventory) (launchclaim.Reconciliation, error) {
	live, err := s.ListLiveLaunchClaims(ctx)
	if err != nil {
		return launchclaim.Reconciliation{}, err
	}
	return launchclaim.Reconcile(live, inv), nil
}

func scanLaunchClaim(r rowScanner) (launchclaim.Claim, error) {
	var c launchclaim.Claim
	var variant string
	var observed, valid sql.NullTime
	err := r.Scan(&c.ID, &c.Key, &variant, &c.SessionID, &c.AttemptID, &c.IntentID, &c.PolicyVersion,
		&c.Decision, &c.Evidence, &observed, &valid, &c.Capacity, &c.State, &c.Receipt, &c.ReleaseReason, &c.CreatedAt)
	c.Variant = launchclaim.Variant(variant)
	c.ObservedAt, c.ValidUntil = observed.Time, valid.Time
	return c, err
}

// refuseOpenSettlement keeps a claim and its settlement from diverging: while a
// settlement is settling or frozen, only SettleLaunch may confirm the claim, and
// release is refused so a frozen launch stays held.
func refuseOpenSettlement(ctx context.Context, db gen.DBTX, claimID string) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM launch_settlements WHERE claim_id = ? AND state IN ('settling', 'frozen')`, claimID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return launchsettle.ErrSettlementOpen
	}
	return nil
}

func requireOneRow(res sql.Result, notFound error) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return notFound
	}
	return nil
}
