package store_test

import (
	"context"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/reviewfeedback"
)

func TestReviewFeedbackCrashAfterPublishBeforeReceiptResumes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	v := reviewfeedback.Verdict{PRURL: "https://x/pr/1", RunID: "run-1", TargetSHA: "abc", Verdict: domain.VerdictApproved}
	plan, err := reviewfeedback.Plan(v)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range plan {
		mustAppend(t, s, in)
	}
	// Redelivered duplicate feedback converges: still three pending rows.
	for _, in := range plan {
		mustAppend(t, s, in)
	}
	if rows, _ := s.ListPendingCommandIntents(ctx, 10); len(rows) != 3 {
		t.Fatalf("pending = %d, want 3", len(rows))
	}

	f1 := boot(t, s)
	// Debit is delivered and acknowledged.
	rows, err := s.ClaimCommandIntents(ctx, f1, "t1", reviewfeedback.Kinds, 10)
	if err != nil || len(rows) != 1 || rows[0].Kind != reviewfeedback.KindDebit {
		t.Fatalf("first claim = %+v err=%v", rows, err)
	}
	if err := s.AckCommandIntent(ctx, f1, rows[0].ID, "t1", "debit:ok"); err != nil {
		t.Fatal(err)
	}
	// Publish is sent but the daemon crashes before the receipt is stored.
	rows, _ = s.ClaimCommandIntents(ctx, f1, "t1", reviewfeedback.Kinds, 10)
	if len(rows) != 1 || rows[0].Kind != reviewfeedback.KindPublish {
		t.Fatalf("second claim = %+v", rows)
	}
	publishID := rows[0].ID

	// Replacement daemon re-claims the same publish intent, not the handoff,
	// and the debit is not repeated.
	f2 := boot(t, s)
	rows, err = s.ClaimCommandIntents(ctx, f2, "t2", reviewfeedback.Kinds, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != publishID || rows[0].Attempts != 2 {
		t.Fatalf("resume claim = %+v err=%v", rows, err)
	}
	if err := s.AckCommandIntent(ctx, f2, publishID, "t2", "publish:ok"); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.ClaimCommandIntents(ctx, f2, "t2", reviewfeedback.Kinds, 10)
	if len(rows) != 1 || rows[0].Kind != reviewfeedback.KindHandoff {
		t.Fatalf("handoff claim = %+v", rows)
	}
	if err := s.AckCommandIntent(ctx, f2, rows[0].ID, "t2", "handoff:ok"); err != nil {
		t.Fatal(err)
	}
	// A late duplicate append after settlement adds nothing and sends nothing.
	for _, in := range plan {
		mustAppend(t, s, in)
	}
	if rows, _ := s.ListPendingCommandIntents(ctx, 10); len(rows) != 0 {
		t.Fatalf("settled verdict reappeared: %+v", rows)
	}
}

func TestReviewFeedbackLanesAreOrderedPerPR(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, pr := range []string{"https://x/pr/1", "https://x/pr/2"} {
		plan, _ := reviewfeedback.Plan(reviewfeedback.Verdict{PRURL: pr, RunID: "r-" + pr, TargetSHA: "a", Verdict: domain.VerdictChangesRequested})
		for _, in := range plan {
			mustAppend(t, s, in)
		}
	}
	rows, err := s.ClaimCommandIntents(ctx, boot(t, s), "t", reviewfeedback.Kinds, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("claim = %+v err=%v", rows, err)
	}
	for _, r := range rows {
		if r.Kind != reviewfeedback.KindDebit {
			t.Fatalf("lane head must be the debit, got %s", r.Kind)
		}
	}
}
