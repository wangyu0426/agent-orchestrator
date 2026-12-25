package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/cifailure"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const ciIncidentColumns = `pr_url, head_sha, check_name, state, class, reason, job_id, rerun_job_id, attempts, last_attempt_at, next_retry_at, run_url, updated_at`

func scanCIIncident(r pendingScanner) (cifailure.Incident, error) {
	var (
		inc        cifailure.Incident
		state, cls string
		last, next sql.NullTime
	)
	if err := r.Scan(&inc.PRURL, &inc.HeadSHA, &inc.CheckName, &state, &cls, &inc.Reason, &inc.JobID,
		&inc.RerunJobID, &inc.Attempts, &last, &next, &inc.RunURL, &inc.UpdatedAt); err != nil {
		return cifailure.Incident{}, err
	}
	inc.State, inc.Class = cifailure.State(state), cifailure.Class(cls)
	inc.LastAttempt, inc.NextRetryAt = last.Time, next.Time
	return inc, nil
}

// UpdateCIIncident reads the incident for (prURL, headSHA, check), hands it to
// fn (nil when absent), and persists what fn returns, all under the write lock
// and one transaction. Two daemons' worth of duplicate events or a restart
// therefore cannot both spend the same retry attempt.
func (s *Store) UpdateCIIncident(ctx context.Context, key cifailure.Incident, fn func(prev *cifailure.Incident) (cifailure.Incident, error)) (cifailure.Incident, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var out cifailure.Incident
	err := s.inTxDB(ctx, "update ci incident", func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("update ci incident needs its own transaction")
		}
		var prev *cifailure.Incident
		row, err := scanCIIncident(db.QueryRowContext(ctx,
			`SELECT `+ciIncidentColumns+` FROM ci_infra_incidents WHERE pr_url = ? AND head_sha = ? AND check_name = ?`,
			key.PRURL, key.HeadSHA, key.CheckName))
		switch {
		case err == nil:
			prev = &row
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		next, err := fn(prev)
		if err != nil {
			return err
		}
		next.PRURL, next.HeadSHA, next.CheckName = key.PRURL, key.HeadSHA, key.CheckName
		_, err = db.ExecContext(ctx, `INSERT INTO ci_infra_incidents (`+ciIncidentColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(pr_url, head_sha, check_name) DO UPDATE SET state=excluded.state, class=excluded.class, reason=excluded.reason,
 job_id=excluded.job_id, rerun_job_id=excluded.rerun_job_id, attempts=excluded.attempts, last_attempt_at=excluded.last_attempt_at,
 next_retry_at=excluded.next_retry_at, run_url=excluded.run_url, updated_at=excluded.updated_at`,
			next.PRURL, next.HeadSHA, next.CheckName, string(next.State), string(next.Class), next.Reason, next.JobID,
			next.RerunJobID, next.Attempts, nullTime(next.LastAttempt), nullTime(next.NextRetryAt), next.RunURL, next.UpdatedAt)
		out = next
		return err
	})
	return out, err
}

// ListCIIncidents returns every incident recorded for a PR URL.
func (s *Store) ListCIIncidents(ctx context.Context, prURL string) ([]cifailure.Incident, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+ciIncidentColumns+` FROM ci_infra_incidents WHERE pr_url = ? ORDER BY check_name`, prURL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []cifailure.Incident
	for rows.Next() {
		inc, err := scanCIIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inc)
	}
	return out, rows.Err()
}
