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
