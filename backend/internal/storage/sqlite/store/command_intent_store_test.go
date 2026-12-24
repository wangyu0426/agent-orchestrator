package store_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/cmdoutbox"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

var launchKinds = []string{"launch", "assign"}

func intent(origin, kind, target, rev, payload string) cmdoutbox.Intent {
	return cmdoutbox.Intent{Origin: origin, Kind: kind, Target: target, Revision: rev,
		PayloadRef: "ref:" + payload, Digest: cmdoutbox.Digest([]byte(payload))}
}

func boot(t *testing.T, s *sqlite.Store) bootepoch.Fence {
	t.Helper()
	f, err := s.BeginBoot(context.Background(), "inc", 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func mustAppend(t *testing.T, s *sqlite.Store, in cmdoutbox.Intent) cmdoutbox.Row {
	t.Helper()
	r, err := s.AppendCommandIntent(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustClaim(t *testing.T, s *sqlite.Store, f bootepoch.Fence, token string) []cmdoutbox.Row {
	t.Helper()
	rows, err := s.ClaimCommandIntents(context.Background(), f, token, launchKinds, 10)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestCommandIntentDuplicateConvergesAndConflictRejects(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := mustAppend(t, s, intent("o", "launch", "s1", "1", "p"))
	b := mustAppend(t, s, intent("o", "launch", "s1", "1", "p"))
	if a.ID != b.ID || a.Seq != b.Seq {
		t.Fatalf("duplicate did not converge: %+v vs %+v", a, b)
	}
	if _, err := s.AppendCommandIntent(ctx, intent("o", "launch", "s1", "1", "different")); !errors.Is(err, cmdoutbox.ErrConflictingPayload) {
		t.Fatalf("conflicting payload err = %v", err)
	}
	if rows, _ := s.ListPendingCommandIntents(ctx, 10); len(rows) != 1 {
		t.Fatalf("pending = %d, want 1", len(rows))
	}
	if _, err := s.AppendCommandIntent(ctx, cmdoutbox.Intent{Origin: "o"}); !errors.Is(err, cmdoutbox.ErrInvalidIntent) {
		t.Fatalf("invalid err = %v", err)
	}
}

func TestCommandIntentCrashBeforeCommitLeavesNothing(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	boom := errors.New("crash before commit")
	err := s.CommitFenced(ctx, boot(t, s), "owner write", func(db gen.DBTX) error {
		if _, err := store.AppendCommandIntentTx(ctx, db, intent("o", "launch", "s1", "1", "p"), nowUTC()); err != nil {
			return err
		}
		return boom // owner's domain write fails after the append
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if rows, _ := s.ListPendingCommandIntents(ctx, 10); len(rows) != 0 {
		t.Fatalf("rolled-back append is visible: %+v", rows)
	}
}

func TestCommandIntentCrashAfterCommitBeforeSendIsPending(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.CommitFenced(ctx, boot(t, s), "owner write", func(db gen.DBTX) error {
		_, err := store.AppendCommandIntentTx(ctx, db, intent("o", "launch", "s1", "1", "p"), nowUTC())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// "Restart": nothing was sent; the pending query alone finds the work, with
	// no change_log event involved.
	rows, err := s.ListPendingCommandIntents(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].State != cmdoutbox.StatePending {
		t.Fatalf("pending after crash = %+v, %v", rows, err)
	}
}

func TestCommandIntentCrashAfterSendBeforeAckRetriesUnderNewEpoch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	mustAppend(t, s, intent("o", "launch", "s1", "1", "p"))
	f1 := boot(t, s)
	first := mustClaim(t, s, f1, "t1")
	if len(first) != 1 {
		t.Fatalf("claim = %d", len(first))
	}
	// Sent, then the daemon dies before ACK. Same epoch cannot reclaim.
	if got := mustClaim(t, s, f1, "t1b"); len(got) != 0 {
		t.Fatalf("live claim was stolen within its epoch: %+v", got)
	}
	f2 := boot(t, s)
	// The old writer is fenced out of acknowledging.
	if err := s.AckCommandIntent(ctx, f1, first[0].ID, "t1", "rcpt"); !errors.Is(err, bootepoch.ErrStaleEpoch) {
		t.Fatalf("stale ack err = %v", err)
	}
	again := mustClaim(t, s, f2, "t2")
	if len(again) != 1 || again[0].ID != first[0].ID || again[0].Attempts != 2 {
		t.Fatalf("retry claim = %+v", again)
	}
	if err := s.AckCommandIntent(ctx, f2, first[0].ID, "t1", "rcpt"); !errors.Is(err, cmdoutbox.ErrNotClaimed) {
		t.Fatalf("old token ack err = %v", err)
	}
	if err := s.AckCommandIntent(ctx, f2, first[0].ID, "t2", ""); !errors.Is(err, cmdoutbox.ErrReceiptRequired) {
		t.Fatalf("no receipt err = %v", err)
	}
	if err := s.AckCommandIntent(ctx, f2, first[0].ID, "t2", "rcpt"); err != nil {
		t.Fatal(err)
	}
}

func TestCommandIntentCrashAfterAckDoesNotResend(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := intent("o", "launch", "s1", "1", "p")
	mustAppend(t, s, in)
	f := boot(t, s)
	r := mustClaim(t, s, f, "t")
	if err := s.AckCommandIntent(ctx, f, r[0].ID, "t", "rcpt"); err != nil {
		t.Fatal(err)
	}
	f2 := boot(t, s)
	if got := mustClaim(t, s, f2, "t2"); len(got) != 0 {
		t.Fatalf("acknowledged intent resent: %+v", got)
	}
	if rows, _ := s.ListPendingCommandIntents(ctx, 10); len(rows) != 0 {
		t.Fatalf("acknowledged intent still pending: %+v", rows)
	}
	if again := mustAppend(t, s, in); again.State != cmdoutbox.StateAcknowledged {
		t.Fatalf("duplicate append after ack = %+v", again)
	}
	if err := s.AckCommandIntent(ctx, f2, r[0].ID, "t", "rcpt"); !errors.Is(err, cmdoutbox.ErrNotClaimed) {
		t.Fatalf("double ack err = %v", err)
	}
}

func TestCommandIntentOrderGapAndUnknownKindHold(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	f := boot(t, s)
	a := mustAppend(t, s, intent("o", "launch", "s1", "1", "a"))
	b := mustAppend(t, s, intent("o", "assign", "s1", "2", "b"))
	c := mustAppend(t, s, intent("o", "launch", "s2", "1", "c"))
	other := mustAppend(t, s, intent("p", "launch", "s9", "1", "z"))

	// Only the head of each origin is claimable; the origins are independent.
	got := mustClaim(t, s, f, "t")
	if len(got) != 2 || got[0].ID != a.ID || got[1].ID != other.ID {
		t.Fatalf("claim heads = %+v", got)
	}
	if err := s.AckCommandIntent(ctx, f, a.ID, "t", "r"); err != nil {
		t.Fatal(err)
	}
	// A sequence gap (b lost) holds c, though c is pending and deliverable.
	if err := s.CommitFenced(ctx, f, "lose b", func(db gen.DBTX) error {
		_, err := db.ExecContext(ctx, `DELETE FROM command_intents WHERE id = ?`, b.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := mustClaim(t, s, f, "t2"); len(got) != 0 {
		t.Fatalf("gap did not hold: %+v", got)
	}
	_ = c

	// An unknown kind at the head holds the origin.
	mustAppend(t, s, intent("q", "teleport", "s1", "1", "x"))
	mustAppend(t, s, intent("q", "launch", "s1", "2", "y"))
	for _, r := range mustClaim(t, s, f, "t3") {
		if r.Origin == "q" {
			t.Fatalf("unknown kind did not hold origin: %+v", r)
		}
	}
}

func TestCommandIntentAckOutOfOrderRefused(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	f := boot(t, s)
	mustAppend(t, s, intent("o", "launch", "s1", "1", "a"))
	b := mustAppend(t, s, intent("o", "launch", "s2", "1", "b"))
	mustClaim(t, s, f, "t")
	if err := s.AckCommandIntent(ctx, f, b.ID, "t", "r"); !errors.Is(err, cmdoutbox.ErrNotClaimed) {
		t.Fatalf("out-of-order ack err = %v", err)
	}
}

func TestCommandIntentReleaseReturnsToPending(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	f := boot(t, s)
	r := mustAppend(t, s, intent("o", "launch", "s1", "1", "a"))
	mustClaim(t, s, f, "t")
	if err := s.ReleaseCommandIntent(ctx, f, r.ID, "other", "x"); !errors.Is(err, cmdoutbox.ErrNotClaimed) {
		t.Fatalf("wrong token release = %v", err)
	}
	if err := s.ReleaseCommandIntent(ctx, f, r.ID, "t", "send failed"); err != nil {
		t.Fatal(err)
	}
	if got := mustClaim(t, s, f, "t2"); len(got) != 1 {
		t.Fatalf("released intent not reclaimable: %+v", got)
	}
}

func TestCommandIntentFullDiskRefusesAck(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	f := boot(t, s)
	r := mustAppend(t, s, intent("o", "launch", "s1", "1", "a"))
	mustClaim(t, s, f, "t")

	if err := s.CommitFenced(ctx, f, "cap", func(db gen.DBTX) error {
		var pages int64
		if err := db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
			return err
		}
		var got int64
		return db.QueryRowContext(ctx, `PRAGMA max_page_count = `+itoa(pages)).Scan(&got)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.CommitFenced(ctx, f, "uncap", func(db gen.DBTX) error {
			_, err := db.ExecContext(ctx, `PRAGMA max_page_count = 1073741823`)
			return err
		})
	})
	err := s.AckCommandIntent(ctx, f, r.ID, "t", strings.Repeat("r", 4<<20))
	if err == nil {
		t.Fatal("ACK succeeded on a full disk")
	}
	got, ok, gerr := s.GetCommandIntent(ctx, r.ID)
	if gerr != nil || !ok || got.State != cmdoutbox.StateClaimed || got.Receipt != "" {
		t.Fatalf("failed ack left %+v, %v", got, gerr)
	}
}

func TestCommandIntentCompactionRespectsReplayHorizon(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	f := boot(t, s)
	var rows []cmdoutbox.Row
	for _, id := range []string{"1", "2", "3"} {
		rows = append(rows, mustAppend(t, s, intent("o", "launch", "s"+id, "1", id)))
	}
	for range 2 {
		for _, c := range mustClaim(t, s, f, "t") {
			if err := s.AckCommandIntent(ctx, f, c.ID, "t", "r"); err != nil {
				t.Fatal(err)
			}
		}
	}
	// rows[2] is unsettled-or-acked above the horizon; horizon = rows[1].Seq
	// keeps rows[1] and everything after replayable.
	n, err := s.CompactCommandIntents(ctx, f, rows[1].Seq)
	if err != nil || n != 1 {
		t.Fatalf("compacted %d, %v; want 1", n, err)
	}
	for i, want := range []string{"", "ref:2", "ref:3"} {
		got, _, _ := s.GetCommandIntent(ctx, rows[i].ID)
		if got.PayloadRef != want {
			t.Fatalf("row %d payload_ref = %q, want %q", i, got.PayloadRef, want)
		}
	}
	// A compacted duplicate still converges (no resend) and still conflicts.
	if again := mustAppend(t, s, intent("o", "launch", "s1", "1", "1")); again.State != cmdoutbox.StateAcknowledged {
		t.Fatalf("compacted duplicate = %+v", again)
	}
	if _, err := s.AppendCommandIntent(ctx, intent("o", "launch", "s1", "1", "other")); !errors.Is(err, cmdoutbox.ErrConflictingPayload) {
		t.Fatalf("compacted conflict err = %v", err)
	}
	// Unsettled work is never compacted, whatever the horizon.
	mustAppend(t, s, intent("o", "launch", "s4", "1", "4"))
	if n, _ := s.CompactCommandIntents(ctx, f, 1<<40); n != 1 {
		t.Fatalf("second compaction touched %d rows, want only the one remaining acked", n)
	}
}

func TestCommandIntentSyncPolicyIsDurableAcrossCrash(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	// The writer runs WAL with synchronous NORMAL: a commit survives a process
	// crash but may roll back on power loss. The outbox tolerates that because
	// an append lost with its owner's domain write is lost together, and an
	// ACK lost on power loss only repeats an idempotent send. Pin the policy so
	// changing it is a deliberate decision.
	var mode string
	var sync int64
	if err := s.CommitFenced(ctx, boot(t, s), "pragma", func(db gen.DBTX) error {
		if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync)
	}); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" || sync < 1 {
		t.Fatalf("journal_mode=%s synchronous=%d; outbox assumes WAL with synchronous>=NORMAL", mode, sync)
	}
}

func nowUTC() time.Time { return time.Now().UTC() }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestCommandIntentFieldBoundaryTuplesAppendAsDistinctIntents(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := intent("a\x00b", "c", "d", "e", "p")
	b := intent("a", "b", "c", "d\x00e", "p")
	if a.ID() == b.ID() {
		t.Fatal("formerly colliding tuples share an ID")
	}
	ra, err := s.AppendCommandIntent(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := s.AppendCommandIntent(ctx, b)
	if err != nil {
		t.Fatalf("distinct tuple was converged or rejected: %v", err)
	}
	if ra.ID == rb.ID || ra.Seq == rb.Seq {
		t.Fatalf("tuples converged onto one row: %+v %+v", ra, rb)
	}
	if rows, _ := s.ListPendingCommandIntents(ctx, 10); len(rows) != 2 {
		t.Fatalf("pending = %d, want 2", len(rows))
	}
}
