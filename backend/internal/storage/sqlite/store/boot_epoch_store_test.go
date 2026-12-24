package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

func countScopes(t *testing.T, s interface {
	ListScopes(context.Context) ([]bootepoch.Scope, error)
}) int {
	t.Helper()
	scopes, err := s.ListScopes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(scopes)
}

func TestBootEpochContendedBootsOnlyOneWriterCommits(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const boots = 8
	fences := make([]bootepoch.Fence, boots)
	var wg sync.WaitGroup
	for i := range boots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := s.BeginBoot(ctx, string(rune('a'+i)), 0)
			if err != nil {
				t.Error(err)
			}
			fences[i] = f
		}()
	}
	wg.Wait()
	seen := map[int64]bool{}
	for _, f := range fences {
		if seen[f.Epoch] {
			t.Fatalf("epoch %d issued twice", f.Epoch)
		}
		seen[f.Epoch] = true
	}
	committed := 0
	for _, f := range fences {
		err := s.SetScope(ctx, f, "s-"+f.Incarnation, bootepoch.ScopeUnresolved, "x")
		switch {
		case err == nil:
			committed++
		case !errors.Is(err, bootepoch.ErrStaleEpoch):
			t.Fatal(err)
		}
	}
	if committed != 1 || countScopes(t, s) != 1 {
		t.Fatalf("committed %d writers, %d scopes; want exactly one", committed, countScopes(t, s))
	}
}

func TestBootEpochPausedOldWriterIsFenced(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	old, err := s.BeginBoot(ctx, "old", 0)
	if err != nil {
		t.Fatal(err)
	}
	gate := bootepoch.NewGate(s, old)
	if err := gate.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if err := gate.Admit(ctx, "p-1", bootepoch.ActionSend); err != nil {
		t.Fatal(err)
	}
	// The old writer pauses; a successor boots; the old writer resumes.
	next, err := s.BeginBoot(ctx, "new", old.Epoch)
	if err != nil || next.Epoch != old.Epoch+1 {
		t.Fatalf("next = %+v, %v", next, err)
	}
	wrote := false
	err = s.CommitFenced(ctx, old, "late write", func(gen.DBTX) error { wrote = true; return nil })
	if !errors.Is(err, bootepoch.ErrStaleEpoch) || wrote {
		t.Fatalf("old writer = %v, wrote=%v; want stale and no write", err, wrote)
	}
	if err := gate.Hold(ctx, "p-1", "late"); !errors.Is(err, bootepoch.ErrStaleEpoch) {
		t.Fatalf("hold = %v", err)
	}
	for _, a := range []bootepoch.Action{bootepoch.ActionSend, bootepoch.ActionSpawn, bootepoch.ActionReap} {
		if err := gate.Admit(ctx, "p-1", a); !errors.Is(err, bootepoch.ErrStaleEpoch) {
			t.Fatalf("%s after fencing = %v", a, err)
		}
	}
	// Same epoch number but another incarnation is also refused.
	if err := s.CommitFenced(ctx, bootepoch.Fence{Epoch: next.Epoch, Incarnation: "forged"}, "x", func(gen.DBTX) error { return nil }); !errors.Is(err, bootepoch.ErrStaleEpoch) {
		t.Fatalf("forged incarnation = %v", err)
	}
	if err := s.CommitFenced(ctx, next, "ok", func(gen.DBTX) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestBootEpochFencedCommitRollsBackWithFailure(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	f, _ := s.BeginBoot(ctx, "a", 0)
	boom := errors.New("boom")
	err := s.CommitFenced(ctx, f, "x", func(db gen.DBTX) error {
		if _, err := db.ExecContext(ctx, `INSERT INTO boot_recovery_scopes (scope, state, epoch, updated_at) VALUES ('s','resolved',1,CURRENT_TIMESTAMP)`); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || countScopes(t, s) != 0 {
		t.Fatalf("err=%v scopes=%d", err, countScopes(t, s))
	}
}

func TestBootEpochRestoredOldEpochIsRefused(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for range 3 {
		if _, err := s.BeginBoot(ctx, "i", 0); err != nil {
			t.Fatal(err)
		}
	}
	// The install remembers it reached epoch 10, as after a database restore.
	if _, err := s.BeginBoot(ctx, "restored", 10); !errors.Is(err, bootepoch.ErrEpochRegressed) {
		t.Fatalf("restored = %v, want regression", err)
	}
	// The refusal changed nothing: the next honest boot continues from 3.
	f, err := s.BeginBoot(ctx, "honest", 3)
	if err != nil || f.Epoch != 4 {
		t.Fatalf("after refusal = %+v, %v", f, err)
	}
}

func TestBootEpochNewerFenceVersionRefusesWriter(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.BeginBoot(ctx, "a", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitFenced(ctx, bootepoch.Fence{Epoch: 1, Incarnation: "a"}, "bump", func(db gen.DBTX) error {
		_, err := db.ExecContext(ctx, `UPDATE boot_epoch_state SET fence_version = 99`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginBoot(ctx, "b", 0); !errors.Is(err, bootepoch.ErrFenceUnsupported) {
		t.Fatalf("newer fence = %v", err)
	}
}
