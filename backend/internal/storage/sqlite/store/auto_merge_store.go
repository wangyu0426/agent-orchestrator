package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// GetAutoMergeEvaluation returns the latest gate result for one PR.
func (s *Store) GetAutoMergeEvaluation(ctx context.Context, prURL string) (domain.AutoMergeEvaluation, bool, error) {
	row, err := s.qr.GetAutoMergeEvaluation(ctx, prURL)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AutoMergeEvaluation{}, false, nil
	}
	if err != nil {
		return domain.AutoMergeEvaluation{}, false, fmt.Errorf("get auto-merge evaluation %s: %w", prURL, err)
	}
	out, err := autoMergeEvaluationFromRow(row)
	return out, err == nil, err
}

// UpsertAutoMergeEvaluation replaces one PR's gate result.
func (s *Store) UpsertAutoMergeEvaluation(ctx context.Context, e domain.AutoMergeEvaluation) error {
	gates, err := json.Marshal(nonNilSlice(e.Gates))
	if err != nil {
		return fmt.Errorf("encode auto-merge gates: %w", err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.UpsertAutoMergeEvaluation(ctx, gen.UpsertAutoMergeEvaluationParams{
		PRURL: e.PRURL, ProjectID: string(e.ProjectID), SessionID: string(e.SessionID), PRNumber: int64(e.PRNumber),
		HeadSha: e.HeadSHA, Gates: string(gates), FailingGate: string(e.FailingGate), Detail: e.Detail,
		Fingerprint: e.Fingerprint, EvaluatedAt: e.EvaluatedAt,
	}); err != nil {
		return fmt.Errorf("upsert auto-merge evaluation %s: %w", e.PRURL, err)
	}
	return nil
}

// ListOpenAutoMergeEvaluations returns the gate results of a project's still
// open PRs.
func (s *Store) ListOpenAutoMergeEvaluations(ctx context.Context, project domain.ProjectID) ([]domain.AutoMergeEvaluation, error) {
	rows, err := s.qr.ListOpenAutoMergeEvaluations(ctx, string(project))
	if err != nil {
		return nil, fmt.Errorf("list auto-merge evaluations: %w", err)
	}
	out := make([]domain.AutoMergeEvaluation, 0, len(rows))
	for _, row := range rows {
		e, err := autoMergeEvaluationFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// InsertAutoMergeRecord appends one audit record.
func (s *Store) InsertAutoMergeRecord(ctx context.Context, r domain.AutoMergeRecord) error {
	gates, err := json.Marshal(nonNilSlice(r.Gates))
	if err != nil {
		return fmt.Errorf("encode auto-merge gates: %w", err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.InsertAutoMergeRecord(ctx, gen.InsertAutoMergeRecordParams{
		ID: r.ID, ProjectID: string(r.ProjectID), SessionID: string(r.SessionID), PRURL: r.PRURL, PRNumber: int64(r.PRNumber),
		HeadSha: r.HeadSHA, Gates: string(gates), Outcome: string(r.Outcome), MergeCommitSha: r.MergeCommitSHA,
		Error: r.Error, CreatedAt: r.CreatedAt,
	}); err != nil {
		return fmt.Errorf("insert auto-merge record: %w", err)
	}
	return nil
}

// SettleAutoMergeRecord records how an attempt ended.
func (s *Store) SettleAutoMergeRecord(ctx context.Context, id string, outcome domain.AutoMergeOutcome, mergeCommitSHA, message string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.SettleAutoMergeRecord(ctx, gen.SettleAutoMergeRecordParams{
		ID: id, Outcome: string(outcome), MergeCommitSha: mergeCommitSHA, Error: message,
	}); err != nil {
		return fmt.Errorf("settle auto-merge record %s: %w", id, err)
	}
	return nil
}

// ListUnsettledAutoMergeRecords returns attempts whose result is not known.
func (s *Store) ListUnsettledAutoMergeRecords(ctx context.Context, project domain.ProjectID) ([]domain.AutoMergeRecord, error) {
	rows, err := s.qr.ListUnsettledAutoMergeRecords(ctx, string(project))
	if err != nil {
		return nil, fmt.Errorf("list unsettled auto-merge records: %w", err)
	}
	return autoMergeRecordsFromRows(rows)
}

// ListAutoMergeRecords returns a project's audit records, newest first.
func (s *Store) ListAutoMergeRecords(ctx context.Context, project domain.ProjectID, limit int) ([]domain.AutoMergeRecord, error) {
	rows, err := s.qr.ListAutoMergeRecords(ctx, gen.ListAutoMergeRecordsParams{ProjectID: string(project), Limit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("list auto-merge records: %w", err)
	}
	return autoMergeRecordsFromRows(rows)
}

// GetAutoMergeOverride returns what the switch API has set for a project, or a
// zero override.
func (s *Store) GetAutoMergeOverride(ctx context.Context, project domain.ProjectID) (domain.AutoMergeOverride, error) {
	row, err := s.qr.GetAutoMergeOverride(ctx, string(project))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AutoMergeOverride{ProjectID: project}, nil
	}
	if err != nil {
		return domain.AutoMergeOverride{}, fmt.Errorf("get auto-merge override %s: %w", project, err)
	}
	out := domain.AutoMergeOverride{ProjectID: project, ProjectRegisteredAt: row.ProjectRegisteredAt}
	if row.Enabled.Valid {
		enabled := row.Enabled.Int64 != 0
		out.Enabled = &enabled
	}
	if row.Paused.Valid {
		paused := row.Paused.Int64 != 0
		out.Paused = &paused
	}
	return out, nil
}

// SaveAutoMergeSwitch persists an override and its audit record together.
func (s *Store) SaveAutoMergeSwitch(ctx context.Context, o domain.AutoMergeOverride, change domain.AutoMergePolicyChange) error {
	flag := func(v *bool) sql.NullInt64 {
		if v == nil {
			return sql.NullInt64{}
		}
		return sql.NullInt64{Int64: boolInt(*v), Valid: true}
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "save auto-merge switch", func(q *gen.Queries) error {
		if err := q.UpsertAutoMergeOverride(ctx, gen.UpsertAutoMergeOverrideParams{
			ProjectID: string(o.ProjectID), ProjectRegisteredAt: o.ProjectRegisteredAt,
			Enabled: flag(o.Enabled), Paused: flag(o.Paused),
		}); err != nil {
			return err
		}
		return insertAutoMergePolicyChange(ctx, q, change)
	})
}

// SaveAutoMergeConfig replaces a project's config, if nothing else wrote it
// since row was read, and records the change in the same transaction.
func (s *Store) SaveAutoMergeConfig(ctx context.Context, row domain.ProjectRecord, next domain.ProjectConfig, change domain.AutoMergePolicyChange) (bool, error) {
	expected, err := marshalProjectConfig(row.Config)
	if err != nil {
		return false, err
	}
	encoded, err := marshalProjectConfig(next)
	if err != nil {
		return false, err
	}
	gate := s.dependencyGraphGate(row.ID)
	gate.Lock()
	defer gate.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	updated := false
	err = s.inTx(ctx, "save auto-merge config", func(q *gen.Queries) error {
		rows, err := q.UpdateProjectSettingsIfUnchanged(ctx, gen.UpdateProjectSettingsIfUnchangedParams{
			DisplayName: row.DisplayName, Config: encoded, ID: domain.ProjectID(row.ID),
			DisplayName_2: row.DisplayName, Config_2: expected,
		})
		if err != nil || rows == 0 {
			return err
		}
		updated = true
		return insertAutoMergePolicyChange(ctx, q, change)
	})
	if err != nil {
		return false, fmt.Errorf("save auto-merge config %s: %w", row.ID, err)
	}
	return updated, nil
}

func insertAutoMergePolicyChange(ctx context.Context, q *gen.Queries, c domain.AutoMergePolicyChange) error {
	before, err := json.Marshal(c.Before)
	if err != nil {
		return fmt.Errorf("encode auto-merge policy change: %w", err)
	}
	after, err := json.Marshal(c.After)
	if err != nil {
		return fmt.Errorf("encode auto-merge policy change: %w", err)
	}
	if err := q.InsertAutoMergePolicyChange(ctx, gen.InsertAutoMergePolicyChangeParams{
		ID: c.ID, ProjectID: string(c.ProjectID), Actor: c.Actor, Target: c.Target,
		BeforeState: string(before), AfterState: string(after), ChangedAt: c.ChangedAt,
	}); err != nil {
		return fmt.Errorf("insert auto-merge policy change: %w", err)
	}
	return nil
}

// ListAutoMergePolicyChanges returns a project's policy changes, newest first.
func (s *Store) ListAutoMergePolicyChanges(ctx context.Context, project domain.ProjectID, limit int) ([]domain.AutoMergePolicyChange, error) {
	rows, err := s.qr.ListAutoMergePolicyChanges(ctx, gen.ListAutoMergePolicyChangesParams{ProjectID: string(project), Limit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("list auto-merge policy changes: %w", err)
	}
	out := make([]domain.AutoMergePolicyChange, 0, len(rows))
	for _, row := range rows {
		c := domain.AutoMergePolicyChange{
			ID: row.ID, ProjectID: domain.ProjectID(row.ProjectID), Actor: row.Actor, Target: row.Target, ChangedAt: row.ChangedAt,
		}
		if err := json.Unmarshal([]byte(row.BeforeState), &c.Before); err != nil {
			return nil, fmt.Errorf("decode auto-merge policy change %s: %w", row.ID, err)
		}
		if err := json.Unmarshal([]byte(row.AfterState), &c.After); err != nil {
			return nil, fmt.Errorf("decode auto-merge policy change %s: %w", row.ID, err)
		}
		out = append(out, c)
	}
	return out, nil
}

func autoMergeEvaluationFromRow(row gen.AutoMergeEvaluation) (domain.AutoMergeEvaluation, error) {
	out := domain.AutoMergeEvaluation{
		PRURL: row.PRURL, ProjectID: domain.ProjectID(row.ProjectID), SessionID: domain.SessionID(row.SessionID),
		PRNumber: int(row.PRNumber), HeadSHA: row.HeadSha, FailingGate: domain.AutoMergeGate(row.FailingGate),
		Detail: row.Detail, Fingerprint: row.Fingerprint, EvaluatedAt: row.EvaluatedAt,
	}
	if err := json.Unmarshal([]byte(row.Gates), &out.Gates); err != nil {
		return domain.AutoMergeEvaluation{}, fmt.Errorf("decode auto-merge gates %s: %w", row.PRURL, err)
	}
	return out, nil
}

func autoMergeRecordsFromRows(rows []gen.AutoMergeRecord) ([]domain.AutoMergeRecord, error) {
	out := make([]domain.AutoMergeRecord, 0, len(rows))
	for _, row := range rows {
		r := domain.AutoMergeRecord{
			ID: row.ID, ProjectID: domain.ProjectID(row.ProjectID), SessionID: domain.SessionID(row.SessionID),
			PRURL: row.PRURL, PRNumber: int(row.PRNumber), HeadSHA: row.HeadSha,
			Outcome: domain.AutoMergeOutcome(row.Outcome), MergeCommitSHA: row.MergeCommitSha,
			Error: row.Error, CreatedAt: row.CreatedAt,
		}
		if err := json.Unmarshal([]byte(row.Gates), &r.Gates); err != nil {
			return nil, fmt.Errorf("decode auto-merge gates %s: %w", row.ID, err)
		}
		out = append(out, r)
	}
	return out, nil
}
