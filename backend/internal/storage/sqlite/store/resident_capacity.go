package store

import (
	"context"
	"fmt"
)

// CountResidentReviewers counts reviewer surfaces that still hold a process
// or controller: a TUI handle not confirmed exited (the engine keeps the
// handle id of a dead reviewer for restore, so the stored id alone is not
// proof of a process), or a Chat reviewer with an owned
// controller generation. Archived reviewers are retired and do not count.
// A reviewer is resident whether it is working or idle between passes.
func (s *Store) CountResidentReviewers(ctx context.Context) (int, error) {
	var n int
	err := s.readDB.QueryRowContext(ctx, `
SELECT COUNT(*) FROM review
WHERE is_archived = 0
  AND ((reviewer_handle_id != '' AND reviewer_activity_state != 'exited') OR (interface_mode = 'chat' AND controller_generation != ''))`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count resident reviewers: %w", err)
	}
	return n, nil
}
