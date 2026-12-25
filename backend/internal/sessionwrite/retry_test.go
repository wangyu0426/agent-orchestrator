package sessionwrite

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestRetry(t *testing.T) {
	conflict := fmt.Errorf("wrapped: %w", ports.ErrSessionRevisionConflict)
	for _, tc := range []struct {
		name      string
		conflicts int
		then      error
		want      error
		attempts  int
	}{
		{"first try lands", 0, nil, nil, 1},
		{"lands after losing races", 3, nil, nil, 4},
		{"exhaustion is a recognizable conflict", 100, nil, ports.ErrSessionRevisionConflict, 4},
		{"a missing session is not a conflict", 0, ports.ErrSessionNotFound, ports.ErrSessionNotFound, 1},
		{"a refused revival is not retried", 1, ports.ErrSessionTerminated, ports.ErrSessionTerminated, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			err := Retry(context.Background(), "s-1", "test", func() error {
				if attempts++; attempts <= tc.conflicts {
					return conflict
				}
				return tc.then
			})
			if !errors.Is(err, tc.want) || attempts != tc.attempts {
				t.Fatalf("err = %v after %d attempts, want %v after %d", err, attempts, tc.want, tc.attempts)
			}
			if !errors.Is(tc.want, ports.ErrSessionRevisionConflict) && errors.Is(err, ports.ErrSessionRevisionConflict) {
				t.Fatalf("err = %v reads as a conflict", err)
			}
		})
	}
}

func TestRetryStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	err := Retry(ctx, "s-1", "test", func() error {
		attempts++
		cancel()
		return ports.ErrSessionRevisionConflict
	})
	if attempts != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, ports.ErrSessionRevisionConflict) {
		t.Fatalf("err = %v after %d attempts", err, attempts)
	}
}
