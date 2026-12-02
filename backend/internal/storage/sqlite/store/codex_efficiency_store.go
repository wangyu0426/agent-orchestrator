package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// Fixed-width UTC timestamps sort lexicographically, including subsecond events.
const codexEfficiencyTime = "2006-01-02T15:04:05.000000000Z"

// GetCodexEfficiencyCursor reads the committed offset and parser context for a rollout file.
func (s *Store) GetCodexEfficiencyCursor(ctx context.Context, key string) (string, error) {
	state, err := s.qr.GetCodexEfficiencyCursor(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// GetCodexEfficiencyWatermark reads the last committed counters for a native thread.
func (s *Store) GetCodexEfficiencyWatermark(ctx context.Context, nativeID string) (string, error) {
	state, err := s.qr.GetCodexEfficiencyWatermark(ctx, nativeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// ApplyCodexEfficiencyChunk commits the observations and read progress in one transaction.
func (s *Store) ApplyCodexEfficiencyChunk(ctx context.Context, key, cursor, nativeID, watermark string, events []domain.CodexEfficiencyEvent, snapshots []domain.CodexQuotaSnapshot) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "apply Codex usage chunk", func(q *gen.Queries) error {
		for _, e := range events {
			if err := q.InsertCodexEfficiencyEvent(ctx, gen.InsertCodexEfficiencyEventParams{
				EventKey: e.Key, NativeID: e.NativeID, TurnID: e.TurnID, Model: e.Model, Effort: e.Effort,
				Kind: e.Kind, ObservedAt: e.At.UTC().Format(codexEfficiencyTime),
				InputTokens: ptrInt64ToNull(e.Input), CachedTokens: ptrInt64ToNull(e.Cached),
				OutputTokens: ptrInt64ToNull(e.Output), ReasoningTokens: ptrInt64ToNull(e.Reasoning),
				DurationMs: ptrInt64ToNull(e.Duration),
			}); err != nil {
				return err
			}
		}
		for _, reading := range snapshots {
			if err := q.InsertCodexQuotaSnapshot(ctx, gen.InsertCodexQuotaSnapshotParams{
				SnapshotKey: reading.Key, ObservedAt: reading.At.UTC().Format(codexEfficiencyTime),
				LimitID: reading.LimitID, WindowSlot: reading.Slot, UsedPercent: reading.UsedPercent,
				WindowMinutes: ptrInt64ToNull(reading.WindowMinutes), ResetsAt: ptrInt64ToNull(reading.ResetsAt),
			}); err != nil {
				return err
			}
		}
		if err := q.PutCodexEfficiencyCursor(ctx, gen.PutCodexEfficiencyCursorParams{FileKey: key, StateJson: cursor}); err != nil {
			return err
		}
		return q.PutCodexEfficiencyWatermark(ctx, gen.PutCodexEfficiencyWatermarkParams{NativeID: nativeID, StateJson: watermark})
	})
}

// ListCodexEfficiencySamples aggregates observations by native turn and observed configuration.
func (s *Store) ListCodexEfficiencySamples(ctx context.Context, since, until time.Time) ([]domain.CodexEfficiencySample, error) {
	rows, err := s.qr.ListCodexEfficiencySamples(ctx, gen.ListCodexEfficiencySamplesParams{
		Since: since.UTC().Format(codexEfficiencyTime), Until: until.UTC().Format(codexEfficiencyTime),
	})
	if err != nil {
		return nil, err
	}
	samples := make([]domain.CodexEfficiencySample, 0, len(rows))
	for _, r := range rows {
		first, err := time.Parse(codexEfficiencyTime, r.FirstAt)
		if err != nil {
			return nil, err
		}
		last, err := time.Parse(codexEfficiencyTime, r.LastAt)
		if err != nil {
			return nil, err
		}
		samples = append(samples, domain.CodexEfficiencySample{
			NativeID: r.NativeID, TurnID: r.TurnID, Model: r.Model, Effort: r.Effort,
			FirstAt: first, LastAt: last, Usage: r.UsageEvents, Gaps: r.Gaps, Started: r.Started,
			Completed: r.Completed, Interrupted: r.Interrupted, Configured: r.Configured,
			Input: int64PtrWhen(r.InputTokens, r.InputTokens >= 0), Cached: int64PtrWhen(r.CachedTokens, r.CachedTokens >= 0),
			Output: int64PtrWhen(r.OutputTokens, r.OutputTokens >= 0), Reasoning: int64PtrWhen(r.ReasoningTokens, r.ReasoningTokens >= 0),
			Duration: int64PtrWhen(r.DurationMs, r.DurationMs >= 0), MissingCached: r.MissingCached, MissingReasoning: r.MissingReasoning,
		})
	}
	return samples, nil
}

// ListCodexEfficiencyOwners returns the durable AO ownership candidates for native threads.
func (s *Store) ListCodexEfficiencyOwners(ctx context.Context) ([]domain.CodexEfficiencyOwner, error) {
	rows, err := s.qr.ListCodexEfficiencyOwners(ctx)
	if err != nil {
		return nil, err
	}
	owners := make([]domain.CodexEfficiencyOwner, 0, len(rows))
	for _, r := range rows {
		owner := domain.CodexEfficiencyOwner{
			NativeID: strings.ToLower(r.NativeID), SessionID: r.SessionID,
			IssueID: string(r.IssueID), Role: r.Role, ReviewID: r.ReviewID,
		}
		if r.ProjectID != nil {
			owner.ProjectID = *r.ProjectID
		}
		owners = append(owners, owner)
	}
	return owners, nil
}

// ListCodexEfficiencyReviewTurnLinks returns review run links proven by dispatched batch IDs.
func (s *Store) ListCodexEfficiencyReviewTurnLinks(ctx context.Context) ([]domain.CodexEfficiencyReviewTurnLink, error) {
	rows, err := s.qr.ListCodexEfficiencyReviewTurnLinks(ctx)
	if err != nil {
		return nil, err
	}
	links := make([]domain.CodexEfficiencyReviewTurnLink, 0, len(rows))
	for _, r := range rows {
		links = append(links, domain.CodexEfficiencyReviewTurnLink{
			NativeID: strings.ToLower(r.NativeID), TurnID: r.ProviderTurnID, ReviewRunID: r.ReviewRunID,
		})
	}
	return links, nil
}

// ListCodexQuotaSnapshots reads account-level observations in the requested range.
func (s *Store) ListCodexQuotaSnapshots(ctx context.Context, since, until time.Time) ([]domain.CodexQuotaSnapshot, error) {
	rows, err := s.qr.ListCodexQuotaSnapshots(ctx, gen.ListCodexQuotaSnapshotsParams{
		Since: since.UTC().Format(codexEfficiencyTime), Until: until.UTC().Format(codexEfficiencyTime),
	})
	if err != nil {
		return nil, err
	}
	out := make([]domain.CodexQuotaSnapshot, 0, len(rows))
	for _, r := range rows {
		at, err := time.Parse(codexEfficiencyTime, r.ObservedAt)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.CodexQuotaSnapshot{
			At: at, LimitID: r.LimitID, Slot: r.WindowSlot, UsedPercent: r.UsedPercent,
			WindowMinutes: nullInt64Ptr(r.WindowMinutes), ResetsAt: nullInt64Ptr(r.ResetsAt),
		})
	}
	return out, nil
}

// ListCodexEfficiencyTaskSessions reads durable worker and PR evidence across the issue lifecycle.
func (s *Store) ListCodexEfficiencyTaskSessions(ctx context.Context, project domain.ProjectID, issue string) ([]domain.CodexEfficiencyTaskSession, error) {
	rows, err := s.qr.ListCodexEfficiencyTaskSessions(ctx, gen.ListCodexEfficiencyTaskSessionsParams{
		ProjectID: optionalProjectID(project), IssueID: domain.IssueID(issue),
	})
	if err != nil {
		return nil, err
	}
	sessions := make([]domain.CodexEfficiencyTaskSession, 0, len(rows))
	for _, r := range rows {
		sessions = append(sessions, domain.CodexEfficiencyTaskSession{
			SessionID: r.ID, Unsupported: r.Unsupported != 0, Delivered: r.Delivered != 0, MissingTurn: r.MissingTurn != 0,
		})
	}
	return sessions, nil
}

// ListCodexEfficiencyLifecycleTurns reads full turn coverage for the candidate native threads.
func (s *Store) ListCodexEfficiencyLifecycleTurns(ctx context.Context, nativeIDs []string) ([]domain.CodexEfficiencyLifecycleTurn, error) {
	var turns []domain.CodexEfficiencyLifecycleTurn
	for ids := range slices.Chunk(nativeIDs, 500) {
		rows, err := s.qr.ListCodexEfficiencyLifecycleTurns(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			turns = append(turns, domain.CodexEfficiencyLifecycleTurn{
				NativeID: r.NativeID, TurnID: r.TurnID, Model: r.Model, Effort: r.Effort,
				Configurations: r.Configurations, UnknownConfigs: r.UnknownConfigs,
				UsageEvents: r.UsageEvents, Starts: r.Starts, Ends: r.Ends, Gaps: r.Gaps,
			})
		}
	}
	return turns, nil
}
