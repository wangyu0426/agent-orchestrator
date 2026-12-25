//ao:lifecycle dormant

package store

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

// drainAdmission serializes barrier commits with admission sections. A section
// takes the read side only for its check and registration, never for the work
// it admits, so a barrier commit waits microseconds, not for a launch.
type drainAdmission struct {
	mu       sync.RWMutex
	imu      sync.Mutex
	next     int64
	inflight map[int64]drainSection
}

type drainSection struct {
	source drainbarrier.Source
	scope  string
}

func newDrainAdmission() *drainAdmission {
	return &drainAdmission{inflight: map[int64]drainSection{}}
}

// Admit implements drainbarrier.Guard. The barrier check and the registration
// are atomic with a barrier commit: a section registered before the commit is
// inventoried as in flight; one after it sees the barrier. With no bridge row
// nothing is held and the cost is one indexed read.
func (s *Store) Admit(ctx context.Context, scope string, source drainbarrier.Source) (func(), error) {
	if !source.Valid() {
		return nil, fmt.Errorf("%w: source %q", drainbarrier.ErrInvalid, source)
	}
	a := s.admission
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := requireAdmissionOpen(ctx, s.readDB, scope); err != nil {
		return nil, err
	}
	a.imu.Lock()
	a.next++
	id := a.next
	a.inflight[id] = drainSection{source: source, scope: scope}
	a.imu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.imu.Lock()
			delete(a.inflight, id)
			a.imu.Unlock()
		})
	}, nil
}

// inflightInventory reports the open sections of one source.
func (s *Store) inflightInventory(source drainbarrier.Source) DrainInventoryFunc {
	return func(context.Context) ([]drainbarrier.Item, error) {
		a := s.admission
		a.imu.Lock()
		defer a.imu.Unlock()
		out := make([]drainbarrier.Item, 0, len(a.inflight))
		for id, sec := range a.inflight {
			if sec.source == source {
				out = append(out, drainbarrier.Item{
					Kind: "admission:" + string(source), ID: strconv.FormatInt(id, 10),
					Scope: sec.scope, State: drainbarrier.ItemInflight,
				})
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out, nil
	}
}

// RegisterGuardedDrainSources declares every source in sources as gated through
// Admit, reporting its open sections as in-flight work. extra adds a source's
// own provider on top, for work that outlives a section such as queued
// automation runs.
func (s *Store) RegisterGuardedDrainSources(sources []drainbarrier.Source, extra map[drainbarrier.Source]DrainInventoryFunc) error {
	for _, src := range sources {
		inv := s.inflightInventory(src)
		if more := extra[src]; more != nil {
			base := inv
			inv = func(ctx context.Context) ([]drainbarrier.Item, error) {
				a, err := base(ctx)
				if err != nil {
					return nil, err
				}
				b, err := more(ctx)
				if err != nil {
					return nil, err
				}
				return append(a, b...), nil
			}
		}
		if err := s.RegisterDrainSource(src, inv); err != nil {
			return err
		}
	}
	return nil
}

// RegisterProductionDrainSources gates every admission source through Admit and
// adds the durable work that outlives a section: automation runs mid-launch
// and interface transitions that are still running. Call it once at daemon
// startup, before any admission source starts.
func (s *Store) RegisterProductionDrainSources() error {
	return s.RegisterGuardedDrainSources(drainbarrier.Sources, map[drainbarrier.Source]DrainInventoryFunc{
		drainbarrier.SourceAutomation: func(ctx context.Context) ([]drainbarrier.Item, error) {
			runs, err := s.ListActiveAutomationRuns(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]drainbarrier.Item, 0, len(runs))
			for _, run := range runs {
				if run.Status != domain.AutomationRunSpawning {
					continue
				}
				scope := ""
				if def, found, err := s.GetAutomation(ctx, run.AutomationID); err == nil && found && def.ProjectID != "" {
					scope = drainbarrier.ScopeForProject(string(def.ProjectID))
				}
				out = append(out, drainbarrier.Item{Kind: "automation_run", ID: string(run.ID), Scope: scope, State: drainbarrier.ItemInflight})
			}
			return out, nil
		},
		drainbarrier.SourceInterface: func(ctx context.Context) ([]drainbarrier.Item, error) {
			active, err := s.ListActiveSessionInterfaceTransitions(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]drainbarrier.Item, 0, len(active))
			for _, t := range active {
				scope := ""
				if rec, found, err := s.GetSession(ctx, t.SessionID); err == nil && found && rec.ProjectID != "" {
					scope = drainbarrier.ScopeForProject(string(rec.ProjectID))
				}
				out = append(out, drainbarrier.Item{Kind: "interface_transition", ID: t.ID, Scope: scope, State: drainbarrier.ItemInflight})
			}
			return out, nil
		},
	})
}
