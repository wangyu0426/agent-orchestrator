package sqlite

import (
	"testing"
)

func TestAutomaticReviewRoundBudgetMigrationPreservesKnownExhaustion(t *testing.T) {
	const previousMigration int64 = 20261202151720163
	const currentMigration int64 = 20261207092648580
	const prURL = "https://github.com/acme/repo/pull/41"
	db := openMigratedDatabaseCopyNoForeignKeys(t, previousMigration)

	rows := []struct {
		id, head, status, verdict, source, createdAt string
	}{
		{"auto-1", "head-1", "complete", "changes_requested", "auto", "2026-12-01T00:00:00Z"},
		{"auto-2", "head-2", "complete", "approved", "auto", "2026-12-02T00:00:00Z"},
		{"auto-3", "head-3", "complete", "changes_requested", "auto", "2026-12-03T00:00:00Z"},
		{"auto-failed", "head-4", "failed", "", "auto", "2026-12-04T00:00:00Z"},
		{"legacy-manual", "head-5", "complete", "approved", "manual", "2026-12-05T00:00:00Z"},
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO review_run (
			id, review_id, session_id, harness, pr_url, target_sha, status, verdict, created_at, trigger_source
		) VALUES (?, 'review', 'session', 'codex', ?, ?, ?, ?, ?, ?)`,
			row.id, prURL, row.head, row.status, row.verdict, row.createdAt, row.source); err != nil {
			t.Fatalf("seed review run %s: %v", row.id, err)
		}
	}

	upTo(t, db, currentMigration)

	var roundsUsed, effectiveLimit, exhausted int
	var latestHead, latestVerdict, reason string
	if err := db.QueryRow(`SELECT rounds_used, effective_limit, exhausted, latest_head_sha, latest_verdict, exhaustion_reason
		FROM pr_review_round_budget WHERE pr_url = ?`, prURL).Scan(
		&roundsUsed, &effectiveLimit, &exhausted, &latestHead, &latestVerdict, &reason); err != nil {
		t.Fatalf("read migrated round budget: %v", err)
	}
	if roundsUsed != 3 || effectiveLimit != 3 || exhausted != 1 || latestHead != "head-3" || latestVerdict != "changes_requested" || reason == "" {
		t.Fatalf("migrated round budget = (%d, %d, %d, %q, %q, %q); want 3, 3, 1, head-3, changes_requested, and exhaustion reason",
			roundsUsed, effectiveLimit, exhausted, latestHead, latestVerdict, reason)
	}

	var roundRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pr_review_round WHERE pr_url = ?`, prURL).Scan(&roundRows); err != nil || roundRows != 3 {
		t.Fatalf("migrated round identities = %d, err=%v; want 3 authoritative automatic verdicts", roundRows, err)
	}
}
