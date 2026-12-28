package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

var errQueryCaptured = errors.New("query captured")

// queryCapture records the query generated code issues instead of running it.
type queryCapture struct {
	*sql.DB
	query string
	args  []any
}

func (c *queryCapture) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	c.query, c.args = query, args
	return nil, errQueryCaptured
}

// Break caught: the session list full-scanned review_run once per candidate
// run, so the list took seconds and timed out at the gateway on a busy host.
func TestSessionListReviewRunsUseSessionIndex(t *testing.T) {
	db := openMigratedTestDB(t)
	captured := &queryCapture{DB: db}
	if _, err := gen.New(captured).ListCurrentHeadReviewRunsBySessions(context.Background(), `["s-1"]`); !errors.Is(err, errQueryCaptured) {
		t.Fatalf("capture query: %v", err)
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+captured.query, captured.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	indexed := 0
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, step)
		for _, table := range []string{"review_run", "newer", "failed", "settled"} {
			if step == "SCAN "+table || strings.HasPrefix(step, "SCAN "+table+" ") {
				t.Errorf("full scan of review_run: %q", step)
			}
		}
		if strings.Contains(step, "INDEX idx_review_run_session_head") {
			indexed++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// The run itself plus its newer, failed (body and count) and settled lookups.
	if indexed != 5 {
		t.Errorf("%d lookups use idx_review_run_session_head, want 5; plan:\n%s", indexed, strings.Join(plan, "\n"))
	}
}
