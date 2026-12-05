package daemon

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/observe/sentryobs"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
)

func startNativeReviewRecovery(ctx context.Context, reviews *reviewsvc.Service, ready <-chan struct{}, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	var sweeps sync.WaitGroup
	for _, publication := range []bool{false, true} {
		sweeps.Go(func() {
			defer sentryobs.RecoverBackground()
			select {
			case <-ready:
			case <-ctx.Done():
				return
			}
			interval := 30 * time.Second
			if publication {
				interval = 2 * time.Minute
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				if err := reviews.ReconcileNativeReviews(ctx, publication); err != nil && ctx.Err() == nil {
					log.Warn("native review recovery deferred", "publication", publication, "error", err)
				}
				if publication {
					if err := reviewsvc.ReconcileExternalPublications(ctx, reviews); err != nil && ctx.Err() == nil {
						log.Warn("external review publication recovery deferred", "error", err)
					}
				} else {
					if err := reviewsvc.ReconcileExternalRunningRuns(ctx, reviews); err != nil && ctx.Err() == nil {
						log.Warn("external review running-run recovery deferred", "error", err)
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	go func() {
		sweeps.Wait()
		close(done)
	}()
	return done
}
