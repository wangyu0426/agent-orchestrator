package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestReviewFindingLedgerMigrationFailureCanRecover(t *testing.T) {
	const previousVersion int64 = 20261213120145831
	dataDir := t.TempDir()
	db := openMigratedDatabaseCopyAt(t, dataDir, previousVersion, pragmas)
	if _, err := db.Exec(`CREATE TABLE pr_review_finding_ledger (injected_conflict TEXT)`); err != nil {
		t.Fatalf("inject migration conflict: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(dataDir); err == nil {
		_ = store.Close()
		t.Fatal("startup succeeded with a conflicting ledger table")
	}

	check, err := sql.Open("sqlite", databaseURI(dataDir)+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var version int64
	if err := check.QueryRow(`SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != previousVersion {
		t.Fatalf("failed migration advanced schema to %d, want %d", version, previousVersion)
	}
	for _, table := range []string{"pr_review_finding", "pr_review_finding_transition", "pr_review_finding_submission"} {
		var count int
		if err := check.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("failed migration left table %s behind", table)
		}
	}
	if _, err := check.Exec(`DROP TABLE pr_review_finding_ledger`); err != nil {
		t.Fatalf("remove injected conflict: %v", err)
	}
	if err := check.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(dataDir)
	if err != nil {
		t.Fatalf("recover migration on next startup: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	check, err = sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	for _, table := range []string{"pr_review_finding_ledger", "pr_review_finding", "pr_review_finding_transition", "pr_review_finding_submission"} {
		var count int
		if err := check.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("recovered migration table %s count = %d, want 1", table, count)
		}
	}
}
