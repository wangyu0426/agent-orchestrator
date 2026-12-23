package sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

const taskLedgerPriorMigration = 20261216041436898

func TestTaskLedgerMigrationIsAdditive(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", databaseURI(dir)+pragmas)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", taskLedgerPriorMigration, goose.WithAllowMissing()); err != nil {
		t.Fatal(err)
	}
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

	// The migration writes no mapping. The backfill does, and Down keeps it.
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := store.BackfillTaskLedger(context.Background(), 10, time.Now())
	if closeErr := store.Close(); err != nil || closeErr != nil || batch.SessionsBound != 1 || batch.PRsBound != 1 || batch.WorktreesBound != 1 {
		t.Fatalf("backfill = %+v, %v, %v", batch, err, closeErr)
	}
	if err := goose.DownTo(db, "migrations", taskLedgerPriorMigration, goose.WithAllowMissing()); err != nil {
		t.Fatal(err)
	}
	check(`SELECT COUNT(*) FROM sessions s JOIN task_ledger_attempts a ON a.id = s.task_attempt_id JOIN pr ON pr.task_attempt_id = a.id`, 1)
}
