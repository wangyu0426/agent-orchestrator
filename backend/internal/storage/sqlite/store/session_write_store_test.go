package store_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionwrite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// signalActivity lands an activity signal the way lifecycle does.
func signalActivity(t *testing.T, s *sqlite.Store, id domain.SessionID, prompt string) {
	t.Helper()
	rec, found, err := s.GetSession(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("read session: found=%v err=%v", found, err)
	}
	rec.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: rec.UpdatedAt.Add(time.Minute)}
	rec.Metadata.LatestUserPrompt = prompt
	if applied, err := s.UpdateSessionFromActivitySignal(context.Background(), rec, rec.Revision); err != nil || !applied {
		t.Fatalf("activity signal: applied=%v err=%v", applied, err)
	}
}

func TestSessionWriteFromAnOlderReadIsAConflict(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "mer")
	stale, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatal(err)
	}
	signalActivity(t, s, stale.ID, "from the signal")
	stale.Metadata.Model = "stale"
	for name, write := range map[string]func(context.Context, domain.SessionRecord) error{
		"update": s.UpdateSession, "launch": s.LaunchSession,
	} {
		if err := write(ctx, stale); !errors.Is(err, ports.ErrSessionRevisionConflict) || errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("%s = %v, want a conflict", name, err)
		}
	}
	got, _, err := s.GetSession(ctx, stale.ID)
	if err != nil || got.Metadata.LatestUserPrompt != "from the signal" || got.Metadata.Model == "stale" {
		t.Fatalf("a stale write landed: %+v err=%v", got.Metadata, err)
	}
	// The revision is spent by the write it admitted.
	if err := s.UpdateSession(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSession(ctx, got); !errors.Is(err, ports.ErrSessionRevisionConflict) {
		t.Fatalf("second write from one read = %v, want a conflict", err)
	}
}

func TestSessionWriteToAMissingRowIsNotAConflict(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "mer")
	rec := sampleRecord("mer")
	rec.ID = "mer-404"
	for name, err := range map[string]error{
		"update": s.UpdateSession(ctx, rec), "launch": s.LaunchSession(ctx, rec), "adopt": s.AdoptSessionImport(ctx, rec.ID),
	} {
		if !errors.Is(err, ports.ErrSessionNotFound) || errors.Is(err, ports.ErrSessionRevisionConflict) {
			t.Fatalf("%s = %v, want the missing session", name, err)
		}
	}
}

// Ordinary writers keep re-reading and writing while the session is terminated.
// None may bring it back, and none may lose the race silently.
func TestTerminationSurvivesConcurrentOrdinaryWrites(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "mer")
	created, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, apply func(*domain.SessionRecord)) error {
		return sessionwrite.Retry(ctx, created.ID, name, func() error {
			rec, _, err := s.GetSession(ctx, created.ID)
			if err != nil {
				return err
			}
			apply(&rec)
			return s.UpdateSession(ctx, rec)
		})
	}
	var writers sync.WaitGroup
	for n := range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := range 25 {
				err := write("ordinary", func(rec *domain.SessionRecord) { rec.Metadata.Model = strconv.Itoa(n*100 + i) })
				if err != nil && !errors.Is(err, ports.ErrSessionRevisionConflict) {
					t.Errorf("ordinary write: %v", err)
				}
			}
		}()
	}
	for {
		err := write("terminate", func(rec *domain.SessionRecord) { rec.IsTerminated = true })
		if err == nil {
			break
		}
		if !errors.Is(err, ports.ErrSessionRevisionConflict) {
			t.Fatalf("terminate: %v", err)
		}
	}
	writers.Wait()
	got, _, err := s.GetSession(ctx, created.ID)
	if err != nil || !got.IsTerminated {
		t.Fatalf("terminated = %v, err = %v", got.IsTerminated, err)
	}
}

func TestMarkAutomationLaunchCompletedWritesOneFact(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "mer")
	plain, err := s.CreateSession(ctx, sampleRecord("mer"))
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := s.MarkAutomationLaunchCompleted(ctx, plain.ID, time.Now()); err != nil || changed {
		t.Fatalf("a session without an automation run was marked: %v %v", changed, err)
	}
}
