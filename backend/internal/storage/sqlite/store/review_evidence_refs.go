package store

import (
	"context"
	"fmt"
	"strings"
)

// ListRunningReviewEvidenceRefs returns the evidence ids and incremental scope
// digests of review runs that are still running. Ephemeral review inputs for
// these runs must not be reclaimed; everything else is reconstructible from Git.
func (s *Store) ListRunningReviewEvidenceRefs(ctx context.Context) (evidenceIDs, scopeDigests []string, err error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT
			COALESCE(json_extract(review_evidence_json, '$.fullEvidence.evidenceId'), json_extract(review_evidence_json, '$.evidenceId'), ''),
			COALESCE(json_extract(review_evidence_json, '$.reviewPlan.impact.digest'), '')
		FROM review_run
		WHERE status = 'running' AND review_evidence_json != '' AND json_valid(review_evidence_json) = 1`)
	if err != nil {
		return nil, nil, fmt.Errorf("list running review evidence refs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, digest string
		if err := rows.Scan(&id, &digest); err != nil {
			return nil, nil, fmt.Errorf("scan running review evidence ref: %w", err)
		}
		if id != "" {
			evidenceIDs = append(evidenceIDs, id)
		}
		if digest != "" {
			scopeDigests = append(scopeDigests, strings.TrimPrefix(digest, "sha256:"))
		}
	}
	return evidenceIDs, scopeDigests, rows.Err()
}
