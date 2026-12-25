//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/cmdoutbox"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const intentColumns = `seq, id, origin, origin_seq, effect_kind, target, revision, payload_ref,
payload_digest, state, claim_token, claim_epoch, attempts, receipt`

// AppendCommandIntentTx appends an intent inside the caller's transaction, so
// the effect owner's domain write and its pending command commit together or
// not at all. Repeating the same origin, kind, target and revision with the
// same digest converges on the existing row; a different digest is rejected.
// Per-origin sequence numbers are assigned gaplessly in this transaction.
func AppendCommandIntentTx(ctx context.Context, db gen.DBTX, in cmdoutbox.Intent, now time.Time) (cmdoutbox.Row, error) {
	if err := in.Validate(); err != nil {
		return cmdoutbox.Row{}, err
	}
	row, err := scanIntent(db.QueryRowContext(ctx,
		`SELECT `+intentColumns+` FROM command_intents WHERE id = ?`, in.ID()))
	switch {
	case err == nil:
		if row.Digest != in.Digest {
			return cmdoutbox.Row{}, cmdoutbox.ErrConflictingPayload
		}
		return row, nil
	case !errors.Is(err, sql.ErrNoRows):
		return cmdoutbox.Row{}, err
	}
	var next int64
	if err := db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(origin_seq), 0) + 1 FROM command_intents WHERE origin = ?`, in.Origin).Scan(&next); err != nil {
		return cmdoutbox.Row{}, err
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO command_intents (id, origin, origin_seq, effect_kind, target, revision, payload_ref, payload_digest, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID(), in.Origin, next, in.Kind, in.Target, in.Revision, in.PayloadRef, in.Digest, now.UTC()); err != nil {
		return cmdoutbox.Row{}, err
	}
	return scanIntent(db.QueryRowContext(ctx, `SELECT `+intentColumns+` FROM command_intents WHERE id = ?`, in.ID()))
}

// AppendCommandIntent appends one intent in its own writer transaction.
func (s *Store) AppendCommandIntent(ctx context.Context, in cmdoutbox.Intent) (cmdoutbox.Row, error) {
	if err := in.Validate(); err != nil {
		return cmdoutbox.Row{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var out cmdoutbox.Row
	err := s.inTxDB(ctx, "append command intent", func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("append command intent needs its own transaction")
		}
		var err error
		out, err = AppendCommandIntentTx(ctx, db, in, time.Now())
		return err
	})
	return out, err
}

// ListPendingCommandIntents is the pending query: every unsettled intent in
// ordered-ID order. It reads the table, never change_log, so a lost or late
// CDC event cannot hide work; CDC only invalidates caches.
func (s *Store) ListPendingCommandIntents(ctx context.Context, limit int) ([]cmdoutbox.Row, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT `+intentColumns+` FROM command_intents WHERE state <> 'acknowledged' ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending command intents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []cmdoutbox.Row
	for rows.Next() {
		r, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetCommandIntent returns one intent by ID.
func (s *Store) GetCommandIntent(ctx context.Context, id string) (cmdoutbox.Row, bool, error) {
	r, err := scanIntent(s.readDB.QueryRowContext(ctx, `SELECT `+intentColumns+` FROM command_intents WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return cmdoutbox.Row{}, false, nil
	}
	return r, err == nil, err
}

// ClaimCommandIntents claims, under fence, the next intent of each origin whose
// kind the caller can deliver. Delivery is strictly in origin order: an intent
// is claimable only when its predecessor has been acknowledged, so a sequence
// gap, an unsupported kind or an unsettled predecessor holds everything behind
// it. A claim left by an earlier epoch is retried under the new fence; its
// receipt-bearing ID makes the repeated send idempotent for the receiver.
func (s *Store) ClaimCommandIntents(ctx context.Context, fence bootepoch.Fence, token string, kinds []string, limit int) ([]cmdoutbox.Row, error) {
	if token == "" || len(kinds) == 0 {
		return nil, cmdoutbox.ErrInvalidIntent
	}
	if limit <= 0 {
		limit = 1
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	args := []any{fence.Epoch}
	for _, k := range kinds {
		args = append(args, k)
	}
	args = append(args, limit)
	var out []cmdoutbox.Row
	err := s.CommitFenced(ctx, fence, "claim command intents", func(db gen.DBTX) error {
		var err error
		out, err = queryIntents(ctx, db, `
SELECT `+prefixed("ci.", intentColumns)+` FROM command_intents ci
LEFT JOIN command_intent_watermarks w ON w.origin = ci.origin
WHERE ci.origin_seq = COALESCE(w.applied_seq, 0) + 1
  AND (ci.state = 'pending' OR (ci.state = 'claimed' AND ci.claim_epoch < ?))
  AND ci.effect_kind IN (`+marks+`)
ORDER BY ci.seq LIMIT ?`, args...)
		if err != nil {
			return err
		}
		for i := range out {
			if _, err := db.ExecContext(ctx, `
UPDATE command_intents SET state = 'claimed', claim_token = ?, claim_epoch = ?,
    attempts = attempts + 1, claimed_at = ? WHERE id = ?`,
				token, fence.Epoch, time.Now().UTC(), out[i].ID); err != nil {
				return err
			}
			out[i].State, out[i].Token, out[i].Epoch = cmdoutbox.StateClaimed, token, fence.Epoch
			out[i].Attempts++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AckCommandIntent records the durable receipt and advances the origin's
// applied watermark in one fenced transaction. It refuses without a receipt,
// with a token or epoch that does not hold the claim, or out of order. If the
// commit fails, for example on a full disk, the intent stays claimed and is
// retried; a failed ACK is never reported as success.
func (s *Store) AckCommandIntent(ctx context.Context, fence bootepoch.Fence, id, token, receipt string) error {
	if strings.TrimSpace(receipt) == "" {
		return cmdoutbox.ErrReceiptRequired
	}
	return s.CommitFenced(ctx, fence, "acknowledge command intent", func(db gen.DBTX) error {
		var origin string
		var originSeq int64
		err := db.QueryRowContext(ctx, `
SELECT origin, origin_seq FROM command_intents
WHERE id = ? AND state = 'claimed' AND claim_token = ? AND claim_epoch = ?`,
			id, token, fence.Epoch).Scan(&origin, &originSeq)
		if errors.Is(err, sql.ErrNoRows) {
			return cmdoutbox.ErrNotClaimed
		}
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO command_intent_watermarks (origin, applied_seq) VALUES (?, 0) ON CONFLICT (origin) DO NOTHING`, origin); err != nil {
			return err
		}
		res, err := db.ExecContext(ctx,
			`UPDATE command_intent_watermarks SET applied_seq = ? WHERE origin = ? AND applied_seq = ?`,
			originSeq, origin, originSeq-1)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return cmdoutbox.ErrNotClaimed
		}
		if _, err = db.ExecContext(ctx, `
UPDATE command_intents SET state = 'acknowledged', receipt = ?, acknowledged_at = ?, last_error = ''
WHERE id = ?`, receipt, time.Now().UTC(), id); err != nil {
			return err
		}
		return advanceIntentWatermark(ctx, db, origin)
	})
}

// advanceIntentWatermark moves an origin's applied watermark across intents
// already settled out of order, for example one cancelled while a predecessor
// was still unsettled, so they never block the intents behind them.
func advanceIntentWatermark(ctx context.Context, db gen.DBTX, origin string) error {
	for {
		res, err := db.ExecContext(ctx, `
UPDATE command_intent_watermarks SET applied_seq = applied_seq + 1
WHERE origin = ? AND EXISTS (
    SELECT 1 FROM command_intents ci
    WHERE ci.origin = command_intent_watermarks.origin
      AND ci.origin_seq = command_intent_watermarks.applied_seq + 1
      AND ci.state = 'acknowledged')`, origin)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
	}
}

// ReleaseCommandIntent returns a claimed intent to pending after a failed send.
func (s *Store) ReleaseCommandIntent(ctx context.Context, fence bootepoch.Fence, id, token, lastError string) error {
	return s.CommitFenced(ctx, fence, "release command intent", func(db gen.DBTX) error {
		res, err := db.ExecContext(ctx, `
UPDATE command_intents SET state = 'pending', claim_token = '', claim_epoch = 0, claimed_at = NULL, last_error = ?
WHERE id = ? AND state = 'claimed' AND claim_token = ? AND claim_epoch = ?`,
			lastError, id, token, fence.Epoch)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return cmdoutbox.ErrNotClaimed
		}
		return nil
	})
}

// CompactCommandIntents drops the payload reference of acknowledged intents
// below replayHorizon, the lowest ordered ID a replaying consumer may still
// need. The row, digest and receipt stay, so a late duplicate append still
// converges or conflicts instead of resending. Nothing at or above the horizon
// and nothing unsettled is touched.
func (s *Store) CompactCommandIntents(ctx context.Context, fence bootepoch.Fence, replayHorizon int64) (int64, error) {
	var n int64
	err := s.CommitFenced(ctx, fence, "compact command intents", func(db gen.DBTX) error {
		res, err := db.ExecContext(ctx, `
UPDATE command_intents SET payload_ref = ''
WHERE state = 'acknowledged' AND seq < ? AND payload_ref <> ''`, replayHorizon)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

func scanIntent(r rowScanner) (cmdoutbox.Row, error) {
	var o cmdoutbox.Row
	err := r.Scan(&o.Seq, &o.ID, &o.Origin, &o.OriginSeq, &o.Kind, &o.Target, &o.Revision, &o.PayloadRef,
		&o.Digest, &o.State, &o.Token, &o.Epoch, &o.Attempts, &o.Receipt)
	return o, err
}

func prefixed(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = p + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

func queryIntents(ctx context.Context, db gen.DBTX, query string, args ...any) ([]cmdoutbox.Row, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []cmdoutbox.Row
	for rows.Next() {
		r, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
