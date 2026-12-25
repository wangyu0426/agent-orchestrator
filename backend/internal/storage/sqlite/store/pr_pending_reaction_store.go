//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reactpending"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const pendingReactionColumns = `pr_url, session_id, revision, state, signature, head_sha, observed_at, partial, blockers, hold_reason`

type pendingScanner interface{ Scan(dest ...any) error }

func scanPendingReaction(r pendingScanner) (reactpending.Row, error) {
	var (
		row      reactpending.Row
		partial  int64
		blockers string
	)
	if err := r.Scan(&row.PRURL, &row.SessionID, &row.Revision, &row.State, &row.Signature, &row.HeadSHA,
		&row.ObservedAt, &partial, &blockers, &row.HoldReason); err != nil {
		return reactpending.Row{}, err
	}
	row.Partial = partial != 0
	if err := json.Unmarshal([]byte(blockers), &row.Blockers); err != nil {
		return reactpending.Row{}, fmt.Errorf("decode pending reaction blockers: %w", err)
	}
	return row, nil
}

func getPendingReactionTx(ctx context.Context, db gen.DBTX, prURL string) (reactpending.Row, bool, error) {
	row, err := scanPendingReaction(db.QueryRowContext(ctx,
		`SELECT `+pendingReactionColumns+` FROM pr_pending_reactions WHERE pr_url = ?`, prURL))
	if errors.Is(err, sql.ErrNoRows) {
		return reactpending.Row{}, false, nil
	}
	return row, err == nil, err
}

// AppendPendingReactionTx records the reaction an observation owes, inside the
// caller's transaction, bound to the PR's current owner. Rules, in order:
// an observation older than the recorded one, or whose checks all belong to
// another head, owes nothing (Stale); a repeated signature changes nothing
// (Duplicate); otherwise the revision advances and the newest revision is the
// only one owed, so a burst collapses into one current reaction. A partial
// observation unions its blockers with the recorded ones and never clears a
// held row. A full observation replaces blockers and releases a held row.
func AppendPendingReactionTx(ctx context.Context, db gen.DBTX, in reactpending.Intent, now time.Time) (reactpending.AppendOutcome, error) {
	if err := in.Validate(); err != nil {
		return "", err
	}
	var owner string
	if err := db.QueryRowContext(ctx, `SELECT session_id FROM pr WHERE url = ?`, in.PRURL).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", reactpending.ErrUnknownPR
		}
		return "", err
	}
	existing, found, err := getPendingReactionTx(ctx, db, in.PRURL)
	if err != nil {
		return "", err
	}
	if reactpending.CheckHeadsStale(in.HeadSHA, in.CheckHeads) || (found && in.ObservedAt.Before(existing.ObservedAt)) {
		return reactpending.Stale, nil
	}
	if found && existing.Signature == in.Signature && existing.State != reactpending.StateHeld {
		return reactpending.Duplicate, nil
	}
	revision := int64(1)
	blockers := in.Blockers
	state, hold := reactpending.StatePending, in.Hold
	if hold != "" {
		state = reactpending.StateHeld
	}
	if found {
		revision = existing.Revision + 1
		if in.Partial {
			blockers = reactpending.MergeBlockers(existing.Blockers, in.Blockers)
			if existing.State == reactpending.StateHeld && hold == "" {
				state, hold = reactpending.StateHeld, existing.HoldReason
			}
		}
	}
	raw, err := json.Marshal(append([]string{}, blockers...))
	if err != nil {
		return "", err
	}
	partial := int64(0)
	if in.Partial {
		partial = 1
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO pr_pending_reactions (pr_url, session_id, revision, state, signature, head_sha, observed_at, partial, blockers, hold_reason, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(pr_url) DO UPDATE SET session_id = excluded.session_id, revision = excluded.revision, state = excluded.state,
  signature = excluded.signature, head_sha = excluded.head_sha, observed_at = excluded.observed_at, partial = excluded.partial,
  blockers = excluded.blockers, hold_reason = excluded.hold_reason, updated_at = excluded.updated_at, consumed_at = NULL`,
		in.PRURL, owner, revision, state, in.Signature, in.HeadSHA, in.ObservedAt.UTC(), partial, string(raw), hold, now.UTC()); err != nil {
		return "", err
	}
	if state == reactpending.StateHeld {
		return reactpending.Held, nil
	}
	return reactpending.Appended, nil
}

// WriteSCMObservationWithReaction persists the observation and its pending
// reaction in one write transaction, so a crash can never leave one without the
// other. The observation is committed whatever the append outcome.
func (s *Store) WriteSCMObservationWithReaction(ctx context.Context, pr domain.PullRequest, checks []domain.PullRequestCheck, reviews []domain.PullRequestReview, threads []domain.PullRequestReviewThread, comments []domain.PullRequestComment, reviewMode ports.ReviewWriteMode, in reactpending.Intent) (reactpending.AppendOutcome, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var outcome reactpending.AppendOutcome
	err := s.inTxDB(ctx, "write pr observation with reaction", func(q *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("write pr observation with reaction needs its own transaction")
		}
		if err := writePRRows(ctx, q, pr, checks, reviews, threads, comments, reviewMode, false, true, s.usageAllowed()); err != nil {
			return err
		}
		// writePRRows may have stored the PR under a canonical URL different from
		// the one observed (a weak or stable-identity alias). Bind the reaction to
		// the stored PR, not to the alias.
		for _, candidate := range []string{in.PRURL, pr.URL} {
			if candidate == "" {
				continue
			}
			stored, err := q.GetPRByURLOrAlias(ctx, candidate)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			in.PRURL = stored.URL
			break
		}
		var err error
		outcome, err = AppendPendingReactionTx(ctx, db, in, time.Now())
		return err
	})
	return outcome, err
}

// ListPendingReactions returns pending rows, oldest first. It refuses until
// ReconcileHistoricalReactions has run, so historical facts are never scanned
// as if they were new.
func (s *Store) ListPendingReactions(ctx context.Context, limit int) ([]reactpending.Row, error) {
	if limit <= 0 {
		limit = 100
	}
	var on int
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pr_reaction_scan_state`).Scan(&on); err != nil {
		return nil, err
	}
	if on == 0 {
		return nil, reactpending.ErrScanDisabled
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+pendingReactionColumns+
		` FROM pr_pending_reactions WHERE state = 'pending' ORDER BY updated_at, pr_url LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []reactpending.Row
	for rows.Next() {
		r, err := scanPendingReaction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetPendingReaction returns the row for one PR.
func (s *Store) GetPendingReaction(ctx context.Context, prURL string) (reactpending.Row, bool, error) {
	return getPendingReactionTx(ctx, s.readDB, prURL)
}

// ConsumePendingReaction settles the named revision for the PR's current owner.
// It is a compare-and-set: a newer revision, a transfer since the row was
// written, or a row that is not pending settles nothing and reports why, so the
// caller applies the current reaction once instead of a stale one. A transfer
// re-binds the row to the new owner in the same transaction.
func (s *Store) ConsumePendingReaction(ctx context.Context, prURL string, revision int64) (reactpending.Row, reactpending.ConsumeOutcome, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var (
		row     reactpending.Row
		outcome reactpending.ConsumeOutcome
	)
	err := s.inTxDB(ctx, "consume pending reaction", func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("consume pending reaction needs its own transaction")
		}
		var found bool
		var err error
		row, found, err = getPendingReactionTx(ctx, db, prURL)
		if err != nil {
			return err
		}
		if !found || row.State != reactpending.StatePending {
			outcome = reactpending.NotPending
			return nil
		}
		if row.Revision != revision {
			outcome = reactpending.Superseded
			return nil
		}
		var owner string
		if err := db.QueryRowContext(ctx, `SELECT session_id FROM pr WHERE url = ?`, prURL).Scan(&owner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				outcome = reactpending.NotPending
				return nil
			}
			return err
		}
		if owner != row.SessionID {
			if _, err := db.ExecContext(ctx, `UPDATE pr_pending_reactions SET session_id = ?, updated_at = ? WHERE pr_url = ? AND revision = ?`,
				owner, time.Now().UTC(), prURL, revision); err != nil {
				return err
			}
			row.SessionID = owner
			outcome = reactpending.OwnerChanged
			return nil
		}
		now := time.Now().UTC()
		if _, err := db.ExecContext(ctx, `UPDATE pr_pending_reactions SET state = 'consumed', consumed_at = ?, updated_at = ? WHERE pr_url = ? AND revision = ? AND state = 'pending'`,
			now, now, prURL, revision); err != nil {
			return err
		}
		row.State = reactpending.StateConsumed
		outcome = reactpending.Consumed
		return nil
	})
	return row, outcome, err
}

// ReconcileHistoricalReactions seeds rows for every open PR that has none, then
// enables pending scans. A PR with a durable nudge signature is recorded as
// consumed: lifecycle already acted on it. A PR with no signature whose facts
// would owe a reaction (failing CI, requested changes, conflicts) is held,
// because whether it was delivered cannot be proven. A PR with nothing owed is
// recorded consumed. Held rows are never listed as pending. Re-running changes
// nothing for PRs that already have a row.
func (s *Store) ReconcileHistoricalReactions(ctx context.Context, now time.Time) (consumed, held int, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err = s.inTxDB(ctx, "reconcile historical reactions", func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("reconcile historical reactions needs its own transaction")
		}
		all, lerr := listUnreconciledPRs(ctx, db)
		if lerr != nil {
			return lerr
		}
		for _, h := range all {
			state, hold := reactpending.StateConsumed, ""
			var consumedAt any = now.UTC()
			if !h.signed && h.owes {
				state, hold, consumedAt = reactpending.StateHeld, reactpending.HoldUncertainHistorical, nil
				held++
			} else {
				consumed++
			}
			if _, err := db.ExecContext(ctx, `
INSERT INTO pr_pending_reactions (pr_url, session_id, revision, state, signature, head_sha, observed_at, hold_reason, updated_at, consumed_at)
VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
				h.url, h.session, state, reactpending.HistoricalSignature, h.head, h.observed.UTC(), hold, now.UTC(), consumedAt); err != nil {
				return err
			}
		}
		_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO pr_reaction_scan_state (id, reconciled_at) VALUES (1, ?)`, now.UTC())
		return err
	})
	return consumed, held, err
}

type historicalPR struct {
	url, session, head string
	observed, updated  time.Time
	signed, owes       bool
}

func listUnreconciledPRs(ctx context.Context, db gen.DBTX) ([]historicalPR, error) {
	rows, err := db.QueryContext(ctx, `
SELECT p.url, p.session_id, p.head_sha, p.observed_at, p.updated_at,
       p.last_nudge_signature <> '' AS signed,
       (p.ci_state = ? OR p.review_decision = ? OR p.mergeability = ?) AS owes
FROM pr p
WHERE p.pr_state IN (?, ?) AND NOT EXISTS (SELECT 1 FROM pr_pending_reactions r WHERE r.pr_url = p.url)`,
		domain.CIFailing, domain.ReviewChangesRequest, domain.MergeConflicting, domain.PRStateDraft, domain.PRStateOpen)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var all []historicalPR
	for rows.Next() {
		var h historicalPR
		var observed sql.NullTime
		if err := rows.Scan(&h.url, &h.session, &h.head, &observed, &h.updated, &h.signed, &h.owes); err != nil {
			return nil, err
		}
		h.observed = h.updated
		if observed.Valid {
			h.observed = observed.Time
		}
		all = append(all, h)
	}
	return all, rows.Err()
}
