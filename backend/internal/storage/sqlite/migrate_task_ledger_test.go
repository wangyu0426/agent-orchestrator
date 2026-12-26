package sqlite

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

const taskLedgerPriorMigration = 20261216041436898

func TestTaskLedgerMigrationRoundTrip(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", databaseURI(dir)+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	upTo(t, db, taskLedgerPriorMigration)
	schemaBefore := taskLedgerTestSchema(t, db)
	for _, query := range []string{
		`INSERT INTO projects (id, path, registered_at) VALUES ('p', '/p', CURRENT_TIMESTAMP)`,
		`INSERT INTO sessions (id, project_id, num, issue_id, workspace_path, activity_last_at, created_at, updated_at)
			VALUES ('p-1', 'p', 1, 'github:acme/app#1', '/ws', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`UPDATE sessions SET display_name = 'kept' WHERE id = 'p-1'`,
		`INSERT INTO session_worktrees (session_id, repo_name, branch, base_sha, worktree_path) VALUES ('p-1', 'api', 'b', 'sha', '/ws/api')`,
		`INSERT INTO pr (url, session_id, number, updated_at) VALUES ('https://github.com/acme/app/pull/1', 'p-1', 1, CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	check := func(query string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, %v; want %d", query, got, err, want)
		}
	}
	check(`SELECT COUNT(*) FROM sessions WHERE id = 'p-1' AND display_name = 'kept' AND revision = 1 AND task_attempt_id IS NULL`, 1)
	check(`SELECT COUNT(*) FROM session_worktrees WHERE worktree_path = '/ws/api' AND task_attempt_id IS NULL`, 1)
	check(`SELECT COUNT(*) FROM pr WHERE session_id = 'p-1' AND task_attempt_id IS NULL`, 1)
	check(`SELECT COUNT(*) FROM task_ledger_tasks`, 0)

	// An empty ledger rolls back to the exact prior schema and applies again.
	downTo(t, db, taskLedgerPriorMigration)
	if after := taskLedgerTestSchema(t, db); after != schemaBefore {
		t.Fatalf("schema after down:\n%s\nwant\n%s", after, schemaBefore)
	}
	check(`SELECT COUNT(*) FROM sessions WHERE id = 'p-1' AND display_name = 'kept' AND revision = 1`, 1)
	if err := migrate(db); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}

	// The migration writes no mapping. Once one exists, Down refuses.
	for _, query := range []string{
		`INSERT INTO task_ledger_tasks (id, project_id, origin_kind, origin_key, created_at) VALUES ('t', 'p', 'session', 'p-1', CURRENT_TIMESTAMP)`,
		`INSERT INTO task_ledger_attempts (id, task_id, ordinal, session_id, reason, created_at) VALUES ('a', 't', 1, 'p-1', 'backfill', CURRENT_TIMESTAMP)`,
		`UPDATE sessions SET task_attempt_id = 'a'`,
		`UPDATE session_worktrees SET task_attempt_id = 'a'`,
		`UPDATE pr SET task_attempt_id = 'a'`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	gooseMu.Lock()
	err = goose.DownTo(db, "migrations", taskLedgerPriorMigration)
	gooseMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "task_ledger_must_be_empty") {
		t.Fatalf("down with mappings = %v, want refusal", err)
	}
	mapped := `SELECT COUNT(*) FROM sessions s JOIN task_ledger_attempts a ON a.id = s.task_attempt_id JOIN pr ON pr.task_attempt_id = a.id`
	check(mapped, 1)
	check(`SELECT COUNT(*) FROM goose_db_version WHERE version_id = 20261223222638342 AND is_applied = 1`, 1)

	// The next upgrade starts normally, with the mappings in place.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("open after refused down: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	check(mapped, 1)
}

func taskLedgerTestSchema(t *testing.T, db *sql.DB) string {
	t.Helper()
	var schema string
	if err := db.QueryRow(`SELECT group_concat(sql, char(10)) FROM (SELECT sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY type, name)`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestBootEpochMigrationDownRefusesOnceInitialized(t *testing.T) {
	const prior = 20261223222638342
	dir := t.TempDir()
	db, err := sql.Open("sqlite", databaseURI(dir)+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	// Uninitialized: rolls back and applies again.
	downTo(t, db, prior)
	if err := migrate(db); err != nil {
		t.Fatalf("reapply: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO boot_epoch_state (id, epoch, incarnation, fence_version, booted_at) VALUES (1, 1, 'i', 1, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	gooseMu.Lock()
	err = goose.DownTo(db, "migrations", prior)
	gooseMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "boot_epoch_must_be_uninitialized") {
		t.Fatalf("down after init = %v, want refusal", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM goose_db_version WHERE version_id = 20261224010000000 AND is_applied = 1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("version recorded = %d, %v", n, err)
	}
}

func TestCommandIntentMigrationDownRefusesWhileUnsettled(t *testing.T) {
	const prior = 20261224010000000
	dir := t.TempDir()
	db, err := sql.Open("sqlite", databaseURI(dir)+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	downTo(t, db, prior)
	if err := migrate(db); err != nil {
		t.Fatalf("reapply: %v", err)
	}
	digest := strings.Repeat("a", 64)
	if _, err := db.Exec(`INSERT INTO command_intents (id, origin, origin_seq, effect_kind, target, payload_digest, created_at) VALUES ('i', 'o', 1, 'launch', 't', ?, CURRENT_TIMESTAMP)`, digest); err != nil {
		t.Fatal(err)
	}
	gooseMu.Lock()
	err = goose.DownTo(db, "migrations", prior)
	gooseMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "command_intents_must_be_settled") {
		t.Fatalf("down with unsettled intent = %v, want refusal", err)
	}
	if _, err := db.Exec(`UPDATE command_intents SET state='acknowledged', claim_token='t', receipt='r', acknowledged_at=CURRENT_TIMESTAMP`); err != nil {
		t.Fatal(err)
	}
	downTo(t, db, prior) // settled: rollback is allowed
}

func TestLaunchClaimsMigrationShipsClosedAndDownRefusesWhileUncertain(t *testing.T) {
	const prior = 20261224032808907
	dir := t.TempDir()
	db, err := sql.Open("sqlite", databaseURI(dir)+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := db.QueryRow(`SELECT open FROM launch_admission_gate WHERE id = 1`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("gate open = %d, %v; want closed", open, err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO launch_claims (id, request_key, variant, session_id, attempt_id, intent_id, policy_version, quota_decision, created_at)
		VALUES ('c', 'k', 'worker', 's', 'a', 'i', 'v', 'admitted', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	gooseMu.Lock()
	err = goose.DownTo(db, "migrations", prior)
	gooseMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "launch_claims_must_be_settled") {
		t.Fatalf("down with uncertain claim = %v, want refusal", err)
	}
	if _, err := db.Exec(`UPDATE launch_claims SET state='released', release_reason='r', no_launch_receipt='never-sent', settled_at=CURRENT_TIMESTAMP`); err != nil {
		t.Fatal(err)
	}
	downTo(t, db, prior)
}
