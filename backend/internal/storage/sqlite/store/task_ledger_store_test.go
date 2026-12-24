package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

var ledgerEpoch = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

type ledgerFixture struct {
	t    *testing.T
	dir  string
	st   *sqlite.Store
	db   *sql.DB
	nums int
}

// ledgerSession is one historical session row. hour orders creation, and ended
// is the hour it terminated (0 while live).
type ledgerSession struct {
	id, project, issue, run, request, workspace string
	hour, ended                                 int
	hibernated, preparation, endUnrecorded      bool
}

func newLedgerFixture(t *testing.T, opts ...store.Option) *ledgerFixture {
	t.Helper()
	dir := t.TempDir()
	f := &ledgerFixture{t: t, dir: dir, st: sqlitetest.MustOpenAt(t, dir, opts...)}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db")+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f.db = db
	f.exec(`INSERT INTO projects (id, path, repo_origin_url, registered_at) VALUES ('p', '/p', 'https://github.com/acme/app', ?)`, ledgerEpoch)
	return f
}

func (f *ledgerFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *ledgerFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *ledgerFixture) add(rows ...ledgerSession) {
	f.t.Helper()
	for _, r := range rows {
		f.nums++
		created := ledgerEpoch.Add(time.Duration(r.hour) * time.Hour)
		nullable := func(v string) any {
			if v == "" {
				return nil
			}
			return v
		}
		f.exec(`INSERT INTO sessions (id, project_id, num, issue_id, automation_run_id, client_request_id, workspace_path,
			is_task_preparation, activity_last_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.id, nullable(r.project), f.nums, r.issue, nullable(r.run), r.request, r.workspace, r.preparation, created, created, created)
		if r.hibernated {
			f.exec(`UPDATE sessions SET hibernated_at = ? WHERE id = ?`, created, r.id)
		}
		if r.ended > 0 {
			f.exec(`UPDATE sessions SET is_terminated = 1 WHERE id = ?`, r.id)
			var ended any = ledgerEpoch.Add(time.Duration(r.ended) * time.Hour)
			if r.endUnrecorded {
				ended = nil
			}
			f.exec(`UPDATE sessions SET terminated_at = ? WHERE id = ?`, ended, r.id)
		}
	}
}

func (f *ledgerFixture) addRun(id, session string) {
	f.t.Helper()
	f.exec(`INSERT OR IGNORE INTO automations (id, project_id, display_name, prompt, kind, rrule_text, timezone, next_run_at, created_at, updated_at)
		VALUES ('auto', 'p', 'nightly', 'go', 'worker', 'FREQ=DAILY', 'UTC', ?, ?, ?)`, ledgerEpoch, ledgerEpoch, ledgerEpoch)
	var owner any
	if session != "" {
		owner = session
	}
	f.exec(`INSERT INTO automation_runs (id, automation_id, scheduled_for, session_id, status, created_at, updated_at)
		VALUES (?, 'auto', ?, ?, 'completed', ?, ?)`, id, ledgerEpoch.Add(time.Duration(f.count(`SELECT COUNT(*) FROM automation_runs`))*time.Hour), owner, ledgerEpoch, ledgerEpoch)
}

func (f *ledgerFixture) addPR(url, session string) {
	f.t.Helper()
	f.exec(`INSERT INTO pr (url, session_id, number, updated_at) VALUES (?, ?, 1, ?)`, url, session, ledgerEpoch)
}

func (f *ledgerFixture) addWorktree(session, repo, path string) {
	f.t.Helper()
	f.exec(`INSERT INTO session_worktrees (session_id, repo_name, branch, base_sha, worktree_path) VALUES (?, ?, 'b', 'sha', ?)`, session, repo, path)
}

// backfill runs steps until done.
func (f *ledgerFixture) backfill(limit int) {
	f.t.Helper()
	for range 200 {
		batch, err := f.st.BackfillTaskLedger(context.Background(), limit, ledgerEpoch)
		if err != nil {
			f.t.Fatal(err)
		}
		if batch.SessionsBound+batch.SessionsQuarantined > limit || batch.PRsBound > limit || batch.WorktreesBound > limit {
			f.t.Fatalf("batch %+v exceeds limit %d", batch, limit)
		}
		if batch.Done {
			return
		}
	}
	f.t.Fatal("backfill did not finish")
}

func (f *ledgerFixture) attempt(id string) domain.TaskAttempt {
	f.t.Helper()
	attempt, ok, err := f.st.GetSessionTaskAttempt(context.Background(), domain.SessionID(id))
	if err != nil || !ok {
		f.t.Fatalf("attempt for %s: ok=%v err=%v", id, ok, err)
	}
	return attempt
}

func (f *ledgerFixture) held() map[string]domain.TaskQuarantineReason {
	f.t.Helper()
	rows, err := f.st.ListTaskLedgerQuarantine(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]domain.TaskQuarantineReason{}
	for _, row := range rows {
		out[string(row.SessionID)] = row.Reason
	}
	return out
}

func (f *ledgerFixture) parity() domain.TaskLedgerParity {
	f.t.Helper()
	report, err := f.st.TaskLedgerParity(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return report
}

func (f *ledgerFixture) claim(id string) (domain.TaskAttempt, error) {
	return f.st.ClaimTaskAttempt(context.Background(), domain.TaskClaimRequest{
		SessionID: domain.SessionID(id), Reason: "test", Evidence: "fixture",
	}, ledgerEpoch)
}

// dump returns every row of a table except the ledger's own column.
func (f *ledgerFixture) dump(table string) []string {
	f.t.Helper()
	rows, err := f.db.Query(`SELECT * FROM ` + table + ` ORDER BY 1, 2`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			f.t.Fatal(err)
		}
		var line strings.Builder
		for i, column := range columns {
			if column != "task_attempt_id" {
				fmt.Fprintf(&line, "%s=%v;", column, values[i])
			}
		}
		out = append(out, line.String())
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// seedHistories writes every history the card names.
func (f *ledgerFixture) seedHistories() {
	f.exec(`INSERT INTO projects (id, path, registered_at, kind) VALUES ('scratch', '/scratch', ?, 'scratch'), ('multi', '/multi', ?, 'workspace')`, ledgerEpoch, ledgerEpoch)
	f.exec(`INSERT INTO repository_renames (host, old_name, name) VALUES ('github.com', 'old/app', 'mid/app'), ('github.com', 'mid/app', 'acme/app')`)
	f.addRun("run-1", "")
	f.addRun("run-2", "")
	f.add(
		// Repeated issue: three workers one after another, the last one live.
		ledgerSession{id: "rep-1", project: "p", issue: "github:acme/app#7", workspace: "/ws/rep-1", hour: 1, ended: 2},
		ledgerSession{id: "rep-2", project: "p", issue: "github:Acme/App#7", workspace: "/ws/rep-2", hour: 3, ended: 4},
		ledgerSession{id: "rep-3", project: "p", issue: "github:acme/app#7", workspace: "/ws/rep-3", hour: 5},
		// Renamed repository, across two recorded renames.
		ledgerSession{id: "ren-1", project: "p", issue: "github:old/app#8", hour: 1, ended: 2},
		ledgerSession{id: "ren-2", project: "p", issue: "github:mid/app#8", hour: 3, ended: 4},
		ledgerSession{id: "ren-3", project: "p", issue: "github:acme/app#8", hour: 5},
		// Overlapping or unrecorded ends prove no lineage.
		ledgerSession{id: "gap-1", project: "p", issue: "github:acme/app#9", hour: 1, ended: 6},
		ledgerSession{id: "gap-2", project: "p", issue: "github:acme/app#9", hour: 3, ended: 7, endUnrecorded: true},
		ledgerSession{id: "gap-3", project: "p", issue: "github:acme/app#9", hour: 9},
		// Manual sessions, with and without a retry key.
		ledgerSession{id: "man-1", project: "p", request: "req-1", hour: 1},
		ledgerSession{id: "man-2", project: "p", hour: 1},
		ledgerSession{id: "man-3", project: "p", hour: 1},
		// Automation runs.
		ledgerSession{id: "auto-1", project: "p", run: "run-1", hour: 1, ended: 2},
		ledgerSession{id: "auto-2", project: "p", run: "run-2", hour: 3},
		// Scratch project and standalone chat.
		ledgerSession{id: "scr-1", project: "scratch", workspace: "/scratch/1", hour: 1},
		ledgerSession{id: "standalone-1", hour: 1},
		// Multi-repository workspace.
		ledgerSession{id: "multi-1", project: "multi", issue: "gitlab:grp/sub/app#3@git.example.com", workspace: "/ws/multi", hour: 1},
		// Suspended and terminated.
		ledgerSession{id: "sus-1", project: "p", issue: "github:acme/app#10", workspace: "/ws/sus", hour: 1, hibernated: true},
		ledgerSession{id: "term-1", project: "p", hour: 1, ended: 2},
		// A hidden preparation is not a session yet.
		ledgerSession{id: "prep-1", project: "p", hour: 1, preparation: true},
	)
	f.exec(`UPDATE automation_runs SET session_id = 'auto-1' WHERE id = 'run-1'`)
	f.addWorktree("multi-1", "__root__", "/ws/multi")
	f.addWorktree("multi-1", "api", "/ws/multi/api")
	f.addPR("https://github.com/acme/app/pull/1", "rep-1")
	f.addPR("https://github.com/acme/app/pull/2", "rep-3")
	f.addPR("https://github.com/acme/app/pull/3", "rep-3")
}

func TestTaskLedgerBackfillBindsHistories(t *testing.T) {
	f := newLedgerFixture(t)
	f.seedHistories()
	tables := []string{"sessions", "session_worktrees", "pr", "change_log", "automation_runs"}
	before := map[string][]string{}
	for _, table := range tables {
		before[table] = f.dump(table)
	}

	f.backfill(store.MaxTaskLedgerBatch)

	if held := f.held(); len(held) != 0 {
		t.Fatalf("quarantined %v, want none", held)
	}
	chain := func(want ...string) {
		t.Helper()
		first := f.attempt(want[0])
		for i, id := range want {
			attempt := f.attempt(id)
			if attempt.TaskID != first.TaskID || attempt.Ordinal != i+1 || attempt.SessionID != domain.SessionID(id) {
				t.Fatalf("%s attempt = %+v, want ordinal %d of task %s", id, attempt, i+1, first.TaskID)
			}
			if i > 0 && attempt.PredecessorID != f.attempt(want[i-1]).ID {
				t.Fatalf("%s predecessor = %q, want %s's attempt", id, attempt.PredecessorID, want[i-1])
			}
		}
	}
	chain("rep-1", "rep-2", "rep-3")
	chain("ren-1", "ren-2", "ren-3")
	for _, id := range []string{"gap-2", "gap-3"} {
		if got := f.attempt(id); got.TaskID != f.attempt("gap-1").TaskID || got.PredecessorID != "" {
			t.Fatalf("%s = %+v, want the shared task with no asserted predecessor", id, got)
		}
	}
	tasks := map[string]string{}
	for _, id := range []string{"rep-1", "ren-1", "gap-1", "man-1", "man-2", "man-3", "auto-1", "auto-2", "scr-1", "standalone-1", "multi-1", "sus-1", "term-1"} {
		task := f.attempt(id).TaskID
		if other, ok := tasks[task]; ok {
			t.Fatalf("%s and %s share task %s", other, id, task)
		}
		tasks[task] = id
	}
	for id, kind := range map[string]domain.TaskOriginKind{
		"rep-1": domain.TaskOriginIssue, "man-1": domain.TaskOriginClientRequest, "man-2": domain.TaskOriginSession, "auto-1": domain.TaskOriginAutomationRun,
	} {
		if n := f.count(`SELECT COUNT(*) FROM task_ledger_tasks WHERE id = ? AND origin_kind = ? AND incarnation = 1`, f.attempt(id).TaskID, string(kind)); n != 1 {
			t.Fatalf("%s is not keyed on %s", id, kind)
		}
	}
	if _, ok, err := f.st.GetSessionTaskAttempt(context.Background(), "prep-1"); ok || err != nil {
		t.Fatalf("preparation bound: ok=%v err=%v", ok, err)
	}

	// Existing rows keep every value, including the revision lifecycle compares.
	for _, table := range tables {
		if after := f.dump(table); !reflect.DeepEqual(after, before[table]) {
			t.Fatalf("%s changed:\n before %v\n after  %v", table, before[table], after)
		}
	}

	report := f.parity()
	if !report.Complete() || !report.Consistent() {
		t.Fatalf("parity = %+v, want complete and consistent", report)
	}
	if report.Sessions.Total != 19 || report.Sessions.Bound != 19 || report.Preparations != 1 || report.PRs.Bound != 3 ||
		report.Worktrees.Bound != 2 || report.Attempts != 19 || report.Tasks != 13 || report.ActiveClaims != 0 {
		t.Fatalf("parity counts = %+v", report)
	}
}

func TestTaskLedgerBackfillRestarts(t *testing.T) {
	// shape describes the ledger without its random ids.
	shape := func(f *ledgerFixture) []string {
		rows, err := f.db.Query(`SELECT s.id || '|' || t.origin_kind || '|' || t.origin_key || '|' || a.ordinal || '|' || COALESCE(b.session_id, '')
			FROM sessions s JOIN task_ledger_attempts a ON a.id = s.task_attempt_id JOIN task_ledger_tasks t ON t.id = a.task_id
			LEFT JOIN task_ledger_attempts b ON b.id = a.predecessor_attempt_id ORDER BY s.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	whole := newLedgerFixture(t)
	whole.seedHistories()
	whole.backfill(store.MaxTaskLedgerBatch)

	f := newLedgerFixture(t)
	f.seedHistories()
	// Fail part-way through a batch: nothing of that batch may survive.
	f.exec(`CREATE TRIGGER ledger_crash BEFORE INSERT ON task_ledger_attempts WHEN NEW.session_id = 'rep-2' BEGIN SELECT RAISE(ABORT, 'crash'); END`)
	if _, err := f.st.BackfillTaskLedger(context.Background(), store.MaxTaskLedgerBatch, ledgerEpoch); err == nil {
		t.Fatal("backfill succeeded through an injected failure")
	}
	if n := f.count(`SELECT (SELECT COUNT(*) FROM task_ledger_tasks) + (SELECT COUNT(*) FROM task_ledger_attempts) + (SELECT COUNT(*) FROM sessions WHERE task_attempt_id IS NOT NULL)`); n != 0 {
		t.Fatalf("failed batch left %d rows", n)
	}
	f.exec(`DROP TRIGGER ledger_crash`)

	// Resume one row at a time, reopening the store between steps.
	for step := 0; ; step++ {
		if step > 100 {
			t.Fatal("backfill did not finish")
		}
		st, err := sqlite.Open(f.dir)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := st.BackfillTaskLedger(context.Background(), 1, ledgerEpoch)
		if closeErr := st.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		if batch.Done {
			break
		}
	}
	if got, want := shape(f), shape(whole); !reflect.DeepEqual(got, want) {
		t.Fatalf("restarted backfill differs:\n got  %v\n want %v", got, want)
	}
	bound := f.attempt("rep-3")
	f.backfill(10)
	if again := f.attempt("rep-3"); again != bound {
		t.Fatalf("rerun changed %+v to %+v", bound, again)
	}
	for _, limit := range []int{0, store.MaxTaskLedgerBatch + 1} {
		if _, err := f.st.BackfillTaskLedger(context.Background(), limit, ledgerEpoch); err == nil {
			t.Fatalf("limit %d accepted", limit)
		}
	}
}

func TestTaskLedgerQuarantinesConflictsAndUnknowns(t *testing.T) {
	f := newLedgerFixture(t)
	f.exec(`INSERT INTO repository_renames (host, old_name, name) VALUES ('github.com', 'loop/a', 'loop/b'), ('github.com', 'loop/b', 'loop/a')`)
	f.addRun("run-1", "")
	f.addRun("run-2", "")
	f.add(
		ledgerSession{id: "raw", project: "p", issue: "191", hour: 1, ended: 2},
		ledgerSession{id: "url", project: "p", issue: "https://github.com/acme/app/issues/1", hour: 1, ended: 2},
		ledgerSession{id: "both", project: "p", issue: "github:acme/app#1", run: "run-1", hour: 1, ended: 2},
		ledgerSession{id: "stolen", project: "p", run: "run-2", hour: 1, ended: 2},
		ledgerSession{id: "loop", project: "p", issue: "github:loop/a#1", hour: 1, ended: 2},
		ledgerSession{id: "live-0", project: "p", issue: "github:acme/app#2", hour: 1, ended: 2},
		ledgerSession{id: "live-1", project: "p", issue: "github:acme/app#2", hour: 3},
		ledgerSession{id: "live-2", project: "p", issue: "github:acme/app#2", hour: 4, hibernated: true},
		ledgerSession{id: "ws-0", project: "p", workspace: "/ws/shared", hour: 1, ended: 2},
		ledgerSession{id: "ws-1", project: "p", workspace: "/ws/shared", hour: 3},
		ledgerSession{id: "ws-2", project: "p", workspace: "/ws/other", hour: 3},
	)
	f.addWorktree("ws-2", "api", "/ws/shared/")
	f.exec(`UPDATE automation_runs SET session_id = 'raw' WHERE id = 'run-2'`)
	f.addPR("https://github.com/acme/app/pull/9", "live-1")

	f.backfill(2)

	want := map[string]domain.TaskQuarantineReason{
		"raw": domain.TaskQuarantineUnrecognizedIssue, "url": domain.TaskQuarantineUnrecognizedIssue,
		"both": domain.TaskQuarantineAmbiguousOrigin, "stolen": domain.TaskQuarantineAutomationRun,
		"loop":   domain.TaskQuarantineRepositoryAlias,
		"live-1": domain.TaskQuarantineActiveIssue, "live-2": domain.TaskQuarantineActiveIssue,
		"ws-1": domain.TaskQuarantineActiveWorkspace, "ws-2": domain.TaskQuarantineActiveWorkspace,
	}
	if got := f.held(); !reflect.DeepEqual(got, want) {
		t.Fatalf("quarantine = %v\nwant %v", got, want)
	}
	f.attempt("live-0")
	f.attempt("ws-0")
	report := f.parity()
	if !report.Complete() || !report.Consistent() || report.Sessions.Bound != 2 || report.PRs.Bound != 0 ||
		report.Quarantined[domain.TaskQuarantineActiveIssue] != 2 {
		t.Fatalf("parity = %+v", report)
	}

	f.st.SetTaskClaimsEnabled(true)
	var held store.TaskQuarantinedError
	if _, err := f.claim("live-1"); !errors.As(err, &held) || held.Reason != domain.TaskQuarantineActiveIssue {
		t.Fatalf("claim on a quarantined session = %v", err)
	}

	// Once the overlap ends, a requeue binds the survivor and its PR.
	f.exec(`UPDATE sessions SET is_terminated = 1 WHERE id = 'live-2'`)
	if n, err := f.st.RequeueTaskLedgerQuarantine(context.Background()); err != nil || n != len(want) {
		t.Fatalf("requeue = %d, %v", n, err)
	}
	f.backfill(2)
	if f.attempt("live-1").TaskID != f.attempt("live-0").TaskID || f.parity().PRs.Bound != 1 {
		t.Fatal("survivor was not bound to the existing task")
	}
}

func TestTaskLedgerFollowsLaterRename(t *testing.T) {
	f := newLedgerFixture(t)
	f.add(ledgerSession{id: "a", project: "p", issue: "github:old/app#1", hour: 1, ended: 2})
	f.backfill(10)
	if err := f.st.RecordRepositoryRename(context.Background(), domain.RepositoryRename{Host: "github.com", OldName: "old/app", Name: "acme/app"}); err != nil {
		t.Fatal(err)
	}
	f.add(ledgerSession{id: "b", project: "p", issue: "github:acme/app#1", hour: 3})
	f.backfill(10)
	if f.attempt("a").TaskID != f.attempt("b").TaskID {
		t.Fatal("rename recorded after the first binding created a second task")
	}
	if report := f.parity(); !report.Consistent() {
		t.Fatalf("parity = %+v", report)
	}

	// Both names bound before the rename is known: ambiguous from then on.
	f.add(
		ledgerSession{id: "c", project: "p", issue: "github:was/lib#1", hour: 1, ended: 2},
		ledgerSession{id: "d", project: "p", issue: "github:now/lib#1", hour: 3, ended: 4},
	)
	f.backfill(10)
	if err := f.st.RecordRepositoryRename(context.Background(), domain.RepositoryRename{Host: "github.com", OldName: "was/lib", Name: "now/lib"}); err != nil {
		t.Fatal(err)
	}
	f.add(ledgerSession{id: "e", project: "p", issue: "github:now/lib#1", hour: 5})
	f.backfill(10)
	if got := f.held()["e"]; got != domain.TaskQuarantineRepositoryAlias {
		t.Fatalf("quarantine for e = %q", got)
	}
}

func TestTaskLedgerParityReportsDrift(t *testing.T) {
	f := newLedgerFixture(t)
	f.add(
		ledgerSession{id: "a", project: "p", issue: "github:acme/app#1", hour: 1},
		ledgerSession{id: "b", project: "p", issue: "github:acme/app#2", hour: 1},
	)
	f.addPR("https://github.com/acme/app/pull/1", "a")
	if f.parity().Complete() {
		t.Fatal("unbound rows reported as complete")
	}
	f.backfill(10)
	f.exec(`UPDATE pr SET session_id = 'b'`)
	f.exec(`UPDATE sessions SET issue_id = 'github:acme/app#3' WHERE id = 'a'`)
	report := f.parity()
	if report.Consistent() || report.PRs.Mismatched != 1 || !reflect.DeepEqual(report.IdentityMismatches, []domain.SessionID{"a"}) {
		t.Fatalf("parity = %+v", report)
	}
	f.st.SetTaskClaimsEnabled(true)
	if _, err := f.claim("a"); !errors.Is(err, store.ErrTaskClaimIneligible) {
		t.Fatalf("claim on a drifted binding = %v", err)
	}
}

// A pointer write must not fail a lifecycle transition already in flight, while
// a real write beside it still must.
func TestTaskLedgerKeepsSessionRevision(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	rec, err := f.st.CreateSession(ctx, sampleRecord("p"))
	if err != nil {
		t.Fatal(err)
	}
	f.backfill(10)
	rec.Activity.State = domain.ActivityIdle
	if applied, err := f.st.UpdateSessionFromActivitySignal(ctx, rec, rec.Revision); err != nil || !applied {
		t.Fatalf("transition read before the backfill: applied=%v err=%v", applied, err)
	}
	if applied, err := f.st.UpdateSessionFromActivitySignal(ctx, rec, rec.Revision); err != nil || applied {
		t.Fatalf("stale transition: applied=%v err=%v", applied, err)
	}
}

func TestTaskLedgerSeparatesReusedSessionID(t *testing.T) {
	f := newLedgerFixture(t)
	f.add(ledgerSession{id: "p-1", project: "p", hour: 1})
	f.backfill(10)
	first := f.attempt("p-1")
	f.exec(`DELETE FROM change_log`)
	f.exec(`DELETE FROM sessions WHERE id = 'p-1'`)
	f.add(ledgerSession{id: "p-1", project: "p", hour: 2})
	f.backfill(10)
	if second := f.attempt("p-1"); second.TaskID == first.TaskID {
		t.Fatal("a reused session id inherited the deleted session's task")
	}
	if n := f.count(`SELECT COUNT(*) FROM task_ledger_attempts`); n != 2 {
		t.Fatalf("attempts = %d, want the deleted session's lineage kept", n)
	}
}

func TestTaskClaimsAreDisabledByDefault(t *testing.T) {
	f := newLedgerFixture(t)
	f.add(ledgerSession{id: "a", project: "p", hour: 1})
	if _, err := f.claim("a"); !errors.Is(err, store.ErrTaskClaimsDisabled) {
		t.Fatalf("claim = %v, want disabled", err)
	}
	f.st.SetTaskClaimsEnabled(true)
	attempt, err := f.claim("a")
	if err != nil {
		t.Fatal(err)
	}

	// Reverting keeps the mapping and the claim, and can still drain it.
	f.st.SetTaskClaimsEnabled(false)
	if _, err := f.claim("a"); !errors.Is(err, store.ErrTaskClaimsDisabled) {
		t.Fatalf("claim after revert = %v", err)
	}
	if f.attempt("a") != attempt || f.parity().ActiveClaims != 1 {
		t.Fatal("disabling claims lost the mapping or the claim")
	}
	if err := f.st.ReleaseTaskAttempt(context.Background(), attempt.ID, "process exit proven", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if f.attempt("a") != attempt || f.parity().ActiveClaims != 0 {
		t.Fatal("release did not keep the mapping")
	}
}

func TestTaskClaimLifecycle(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.st.SetTaskClaimsEnabled(true)
	f.add(
		ledgerSession{id: "a", project: "p", issue: "github:acme/app#1", workspace: "/ws/a", hour: 1},
		ledgerSession{id: "gone", project: "p", hour: 1, ended: 2},
		ledgerSession{id: "prep", project: "p", hour: 1, preparation: true},
	)
	for _, id := range []string{"gone", "prep", "absent"} {
		if _, err := f.claim(id); !errors.Is(err, store.ErrTaskClaimIneligible) {
			t.Fatalf("claim(%s) = %v, want ineligible", id, err)
		}
	}
	first, err := f.claim("a")
	if err != nil {
		t.Fatal(err)
	}

	// The holder reattaches: same attempt, plus the PR and worktree added since.
	f.addPR("https://github.com/acme/app/pull/1", "a")
	f.addWorktree("a", "api", "/ws/a/api")
	if again, err := f.claim("a"); err != nil || again != first {
		t.Fatalf("reattach = %+v, %v; want %+v", again, err, first)
	}
	if n := f.count(`SELECT COUNT(*) FROM task_ledger_claims WHERE attempt_id = ? AND released_at IS NULL`, first.ID); n != 4 {
		t.Fatalf("active claims = %d, want task, two workspaces and a PR", n)
	}

	// A replacement cannot take over until the holder is released with evidence.
	f.exec(`UPDATE sessions SET is_terminated = 1 WHERE id = 'a'`)
	f.add(ledgerSession{id: "b", project: "p", issue: "github:acme/app#1", workspace: "/ws/b", hour: 30 * 24})
	var conflict store.TaskClaimConflictError
	if _, err := f.claim("b"); !errors.As(err, &conflict) || conflict.Kind != domain.TaskResourceTask || conflict.Holder != first.ID {
		t.Fatalf("takeover = %v, want a task conflict with %s", err, first.ID)
	}
	if f.parity().StaleClaims != 4 {
		t.Fatalf("parity = %+v, want the dead holder's claims reported", f.parity())
	}
	if err := f.st.ReleaseTaskAttempt(ctx, first.ID, "  ", ledgerEpoch); err == nil {
		t.Fatal("released without evidence")
	}
	if err := f.st.ReleaseTaskAttempt(ctx, first.ID, "process exit proven", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseTaskAttempt(ctx, first.ID, "again", ledgerEpoch); !errors.Is(err, store.ErrTaskClaimNotActive) {
		t.Fatalf("second release = %v", err)
	}
	second, err := f.claim("b")
	if err != nil || second.TaskID != first.TaskID || second.Ordinal != 2 {
		t.Fatalf("successor = %+v, %v", second, err)
	}

	// The first session comes back: a new attempt succeeds the second.
	if err := f.st.ReleaseTaskAttempt(ctx, second.ID, "handed back", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE sessions SET is_terminated = 0 WHERE id = 'a'`)
	third, err := f.claim("a")
	if err != nil || third.Ordinal != 3 || third.PredecessorID != second.ID || third.Reason != "test" || third.SessionID != "a" {
		t.Fatalf("returning session = %+v, %v", third, err)
	}
	if report := f.parity(); !report.Consistent() {
		t.Fatalf("parity = %+v", report)
	}
}

func TestConcurrentTaskClaimsHaveOneWinner(t *testing.T) {
	const contenders = 8
	for _, tc := range []struct {
		name string
		kind domain.TaskResourceKind
		row  func(i int) ledgerSession
	}{
		{"task", domain.TaskResourceTask, func(i int) ledgerSession {
			return ledgerSession{issue: "github:acme/app#1", workspace: fmt.Sprintf("/ws/%d", i)}
		}},
		{"workspace", domain.TaskResourceWorkspace, func(i int) ledgerSession {
			return ledgerSession{issue: fmt.Sprintf("github:acme/app#%d", i+1), workspace: "/ws/shared"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLedgerFixture(t)
			f.st.SetTaskClaimsEnabled(true)
			for i := range contenders {
				row := tc.row(i)
				row.id, row.project, row.hour = fmt.Sprintf("s-%d", i), "p", 1
				f.add(row)
			}
			start := make(chan struct{})
			errs := make([]error, contenders)
			var wg sync.WaitGroup
			for i := range contenders {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, errs[i] = f.claim(fmt.Sprintf("s-%d", i))
				}()
			}
			close(start)
			wg.Wait()
			wins := 0
			for i, err := range errs {
				var conflict store.TaskClaimConflictError
				switch {
				case err == nil:
					wins++
				case !errors.As(err, &conflict) || conflict.Kind != tc.kind:
					t.Fatalf("contender %d: %v", i, err)
				}
			}
			if wins != 1 {
				t.Fatalf("%d claims won, want 1", wins)
			}
			// Losers leave nothing behind.
			if n := f.count(`SELECT COUNT(*) FROM task_ledger_attempts`); n != 1 {
				t.Fatalf("attempts = %d, want the winner's only", n)
			}
			if n := f.count(`SELECT COUNT(*) FROM task_ledger_claims`); n != 2 {
				t.Fatalf("claims = %d, want the winner's task and workspace", n)
			}
		})
	}
}

// A PR moved to another session stays fenced to the attempt that claimed it.
func TestTaskClaimFencesTransferredPR(t *testing.T) {
	f := newLedgerFixture(t)
	f.st.SetTaskClaimsEnabled(true)
	f.add(
		ledgerSession{id: "a", project: "p", hour: 1},
		ledgerSession{id: "b", project: "p", hour: 1},
	)
	f.addPR("https://github.com/acme/app/pull/1", "a")
	first, err := f.claim("a")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE pr SET session_id = 'b'`)
	var conflict store.TaskClaimConflictError
	if _, err := f.claim("b"); !errors.As(err, &conflict) || conflict.Kind != domain.TaskResourcePR || conflict.Holder != first.ID {
		t.Fatalf("claim on a transferred PR = %v", err)
	}
	if err := f.st.ReleaseTaskAttempt(context.Background(), first.ID, "writer revoked", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.claim("b"); err != nil {
		t.Fatal(err)
	}
	if report := f.parity(); !report.Consistent() {
		t.Fatalf("parity = %+v", report)
	}
}

// Canonicalizing a PR replaces its row. The claim must follow the new URL.
func TestTaskClaimFollowsCanonicalizedPR(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.st.SetTaskClaimsEnabled(true)
	f.add(ledgerSession{id: "a", project: "p", hour: 1})
	pr := domain.PullRequest{
		URL: "https://github.com/old/app/pull/1", SessionID: "a", Number: 1, Provider: "github", Host: "github.com",
		Repo: "old/app", ProviderID: "PR_1", UpdatedAt: ledgerEpoch,
	}
	if err := f.st.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if _, err := f.claim("a"); err != nil {
		t.Fatal(err)
	}
	pr.URL, pr.Repo = "https://github.com/acme/app/pull/1", "acme/app"
	if err := f.st.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT COUNT(*) FROM task_ledger_claims WHERE resource_kind = 'pr' AND resource_key = ? AND released_at IS NULL`, pr.URL); n != 1 {
		t.Fatal("the claim stayed on the replaced URL")
	}
	f.backfill(10)
	if report := f.parity(); !report.Complete() || !report.Consistent() {
		t.Fatalf("parity = %+v", report)
	}
}

// The schema itself refuses a second active writer, whatever the code does.
func TestTaskLedgerSchemaConstraints(t *testing.T) {
	f := newLedgerFixture(t)
	f.add(ledgerSession{id: "a", project: "p", hour: 1}, ledgerSession{id: "b", project: "p", hour: 1})
	f.backfill(10)
	a, b := f.attempt("a"), f.attempt("b")
	insert := func(attempt string, kind domain.TaskResourceKind) error {
		_, err := f.db.Exec(`INSERT INTO task_ledger_claims (attempt_id, resource_kind, resource_key, claimed_at) VALUES (?, ?, 'k', ?)`, attempt, string(kind), ledgerEpoch)
		return err
	}
	for _, kind := range []domain.TaskResourceKind{domain.TaskResourceTask, domain.TaskResourceWorkspace, domain.TaskResourcePR} {
		if err := insert(a.ID, kind); err != nil {
			t.Fatal(err)
		}
		if err := insert(b.ID, kind); err == nil {
			t.Fatalf("two active %s claims were stored", kind)
		}
	}
	if _, err := f.db.Exec(`UPDATE task_ledger_attempts SET predecessor_attempt_id = ? WHERE id = ?`, a.ID, b.ID); err == nil {
		t.Fatal("a predecessor from another task was stored")
	}
}

// The ledger reads recorded paths only, so a dirty checkout is left as it is.
func TestTaskLedgerLeavesDirtyTreeAlone(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("tracked", "one")
	git("add", ".")
	git("commit", "-qm", "init")
	write("tracked", "edited")
	write("untracked", "new")
	state := func() string { return git("status", "--porcelain") + git("diff") + git("rev-parse", "HEAD") }
	before := state()

	f := newLedgerFixture(t)
	f.st.SetTaskClaimsEnabled(true)
	f.add(ledgerSession{id: "a", project: "p", workspace: repo, hour: 1})
	f.backfill(10)
	attempt, err := f.claim("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseTaskAttempt(context.Background(), attempt.ID, "done", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if after := state(); after != before {
		t.Fatalf("checkout changed:\n%s\nwant\n%s", after, before)
	}
}
