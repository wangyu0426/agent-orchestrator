package daemon

import (
	"context"
	"log/slog"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	trackerintake "github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// startTrackerIntake starts the intake observer when cfg.TrackerIntake is on.
// The observer then runs unconditionally: Poll re-reads each project's config
// every tick, so a project enabling intake after boot is picked up without a
// restart.
func startTrackerIntake(ctx context.Context, cfg config.Config, store *sqlite.Store, sessions *sessionsvc.Service, tracker ports.Tracker, logger *slog.Logger) <-chan struct{} {
	if !cfg.TrackerIntake {
		logGatedOffIntake(ctx, store, logger)
		return nil
	}
	// SingleTrackerResolver with an empty Provider matches any provider,
	// letting the multi-tracker dispatch based on each project's configured
	// provider. A nil tracker (no credentials) causes Resolve to return an
	// error for every project, which triggers backoff — correct behavior.
	resolver := trackerintake.SingleTrackerResolver{
		Adapter: tracker,
	}
	observer := trackerintake.New(resolver, store, intakeSessions{sessions}, trackerintake.Config{
		Logger:          logger,
		ProjectDefaults: cfg.ProjectDefaults,
	})
	return observer.Start(ctx)
}

// newTrackerDependencyResolver shares the normal tracker adapter and is gated
// by the same daemon-wide kill switch as issue intake; it returns nil when that
// switch is off. The observer reads project roots on every poll.
func newTrackerDependencyResolver(cfg config.Config, store *sqlite.Store, tracker ports.Tracker, logger *slog.Logger) *dependencyresolver.Observer {
	if !cfg.TrackerIntake {
		return nil
	}
	resolver := trackerintake.SingleTrackerResolver{Adapter: tracker}
	return dependencyresolver.New(resolver, store, dependencyresolver.Config{
		Tick:            cfg.TrackerDependencyResolverInterval,
		Logger:          logger,
		ProjectDefaults: cfg.ProjectDefaults,
	})
}

// startTrackerDependencyResolver starts the resolver's poll loop, which begins
// with an immediate scan. A nil observer (intake gated off) starts nothing.
func startTrackerDependencyResolver(ctx context.Context, observer *dependencyresolver.Observer) <-chan struct{} {
	if observer == nil {
		return nil
	}
	return observer.Start(ctx)
}

func logGatedOffIntake(ctx context.Context, store *sqlite.Store, logger *slog.Logger) {
	const hint = "tracker intake: gated off, set AO_TRACKER_INTAKE=on to enable"
	projects, err := store.ListProjects(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// Boot was interrupted; the scan failed because the daemon is
			// shutting down, not because projects are unreadable.
			return
		}
		logger.Warn(hint, "projectScanErr", err)
		return
	}
	stranded := 0
	for _, project := range projects {
		if project.Config.TrackerIntake.Enabled {
			stranded++
		}
	}
	if stranded == 0 {
		logger.Info(hint)
		return
	}
	logger.Warn(hint, "projectsWithIntakeEnabled", stranded)
}
