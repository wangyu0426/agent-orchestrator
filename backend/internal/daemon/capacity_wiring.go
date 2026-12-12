package daemon

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacity"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/procmem"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// newCapacityGate builds the resident-process admission gate, or nil when no
// limit is configured (the default), leaving every launch path unchanged.
func newCapacityGate(cfg config.Config, store *sqlite.Store) *capacity.Gate {
	if !cfg.Capacity.Enabled() {
		return nil
	}
	return capacity.New(cfg.Capacity, residentUsage(store), hostAvailableMemory)
}

// residentUsage counts resident processes from durable facts. A live worker is
// any non-terminated worker session, including idle and CI-waiting ones: AO
// cannot yet release those processes safely, so they keep their slot.
func residentUsage(store *sqlite.Store) capacity.UsageSource {
	return func(ctx context.Context) (capacity.Usage, error) {
		sessions, err := store.ListAllSessions(ctx)
		if err != nil {
			return capacity.Usage{}, err
		}
		u := capacity.Usage{ProjectWorkers: map[string]int{}}
		for _, s := range sessions {
			if s.Kind != domain.KindWorker || s.IsTerminated || s.IsTaskPreparation {
				continue
			}
			u.Workers++
			u.ProjectWorkers[string(s.ProjectID)]++
		}
		if u.Reviewers, err = store.CountResidentReviewers(ctx); err != nil {
			return capacity.Usage{}, err
		}
		return u, nil
	}
}

// hostAvailableMemory is the optional memory guard's input: the kernel's own
// available-memory estimate, never a sum of process RSS. Any read failure
// (including unsupported platforms) reports unknown, which admits.
func hostAvailableMemory() (uint64, bool) {
	sys, err := procmem.ReadSystem()
	if err != nil || sys.TotalBytes == 0 {
		return 0, false
	}
	return sys.AvailableBytes, true
}
