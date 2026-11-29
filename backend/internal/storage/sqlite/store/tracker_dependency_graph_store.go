package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const maxTrackerDependencyGraphSnapshotBytes = 4 << 20

// SaveTrackerDependencyGraphSnapshot replaces the last-good project snapshot
// and clears any prior scan failure in the same write.
func (s *Store) SaveTrackerDependencyGraphSnapshot(ctx context.Context, projectID string, snapshot domain.TrackerDependencyGraphSnapshot) error {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode tracker dependency graph snapshot: %w", err)
	}
	if len(encoded) > maxTrackerDependencyGraphSnapshotBytes {
		return fmt.Errorf("tracker dependency graph snapshot exceeds %d bytes", maxTrackerDependencyGraphSnapshotBytes)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.UpsertTrackerDependencyGraphSnapshot(ctx, gen.UpsertTrackerDependencyGraphSnapshotParams{
		ProjectID:     projectID,
		SnapshotJson:  string(encoded),
		LastAttemptAt: snapshot.ObservedAt,
	}); err != nil {
		return fmt.Errorf("save tracker dependency graph snapshot for project %s: %w", projectID, err)
	}
	return nil
}

// RecordTrackerDependencyGraphFailure records the latest failed scan without
// replacing the last complete snapshot.
func (s *Store) RecordTrackerDependencyGraphFailure(ctx context.Context, projectID string, attemptedAt time.Time, safeError string) error {
	if len(safeError) > 1024 {
		safeError = safeError[:1024]
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.RecordTrackerDependencyGraphFailure(ctx, gen.RecordTrackerDependencyGraphFailureParams{
		ProjectID:     projectID,
		LastAttemptAt: attemptedAt,
		LastScanError: safeError,
	}); err != nil {
		return fmt.Errorf("record tracker dependency graph failure for project %s: %w", projectID, err)
	}
	return nil
}

// GetTrackerDependencyGraphObservation reads the project's last-good snapshot
// and latest attempt status. It never refreshes or mutates the observation.
func (s *Store) GetTrackerDependencyGraphObservation(ctx context.Context, projectID string) (domain.TrackerDependencyGraphObservation, bool, error) {
	row, err := s.qr.GetTrackerDependencyGraphObservation(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrackerDependencyGraphObservation{}, false, nil
	}
	if err != nil {
		return domain.TrackerDependencyGraphObservation{}, false, fmt.Errorf("read tracker dependency graph for project %s: %w", projectID, err)
	}
	observation := domain.TrackerDependencyGraphObservation{
		LastAttemptAt: row.LastAttemptAt,
		LastScanError: row.LastScanError,
	}
	if row.SnapshotJson != "" {
		var snapshot domain.TrackerDependencyGraphSnapshot
		if err := json.Unmarshal([]byte(row.SnapshotJson), &snapshot); err != nil {
			return domain.TrackerDependencyGraphObservation{}, false, fmt.Errorf("decode tracker dependency graph for project %s: %w", projectID, err)
		}
		if !snapshot.ObservedAt.IsZero() {
			observation.Snapshot = &snapshot
		}
	}
	return observation, true, nil
}
