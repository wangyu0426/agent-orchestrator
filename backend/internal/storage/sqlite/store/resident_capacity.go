package store

import (
	"context"
	"fmt"
)

// CountResidentReviewers counts reviewer surfaces that still hold a process
// or controller: a live TUI handle, or a Chat reviewer with an owned
// controller generation. Archived reviewers are retired and do not count.
// A reviewer is resident whether it is working or idle between passes.
func (s *Store) CountResidentReviewers(ctx context.Context) (int, error) {
	var n int
	err := s.readDB.QueryRowContext(ctx, `
SELECT COUNT(*) FROM review
WHERE is_archived = 0
  AND (reviewer_handle_id != '' OR (interface_mode = 'chat' AND controller_generation != ''))`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count resident reviewers: %w", err)
	}
	return n, nil
}
