package automerge_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/automerge"
)

func flag(v bool) *bool { return &v }

// switchService is the API over f's store, with its write kill switch on.
func switchService(f *fixture) (*automerge.Service, string) {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), automerge.WriteSwitchFile)
	if err := os.WriteFile(path, []byte(`{"enabled":true}`), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return automerge.New(f.store, path), path
}

func (f *fixture) setSwitch(s *automerge.Service, update automerge.SwitchUpdate) domain.AutoMergeState {
	f.t.Helper()
	state, err := s.SetSwitch(f.ctx, "mer", "operator:abc", update)
	if err != nil {
		f.t.Fatal(err)
	}
	return state
}

func (f *fixture) status(s *automerge.Service) automerge.Status {
	f.t.Helper()
	status, err := s.Status(f.ctx, "mer")
	if err != nil {
		f.t.Fatal(err)
	}
	return status
}

func TestSwitchTakesEffectWithoutRestartAndSurvivesOne(t *testing.T) {
	config := &domain.AutoMergeConfig{Enabled: true, RequiredChecks: []string{"test"}}
	f := newFixture(t, config)
	f.addPR(1)
	api, path := switchService(f)
	if got := f.status(api).Policy; !got.Enabled || got.EnabledSource != domain.AutoMergeSourceConfig {
		t.Fatalf("boot default = %+v", got)
	}

	f.setSwitch(api, automerge.SwitchUpdate{Enabled: flag(false)})
	f.sweep()
	// A daemon restart: a new engine and service over the same database.
	f.restart()
	f.sweep()
	got := f.status(automerge.New(f.store, path)).Policy
	if len(f.gh.merges) != 0 || got.Enabled || got.EnabledSource != domain.AutoMergeSourceAPI || got.PausedSource != domain.AutoMergeSourceConfig {
		t.Fatalf("disabled by API: merges=%d policy=%+v", len(f.gh.merges), got)
	}

	f.setSwitch(api, automerge.SwitchUpdate{Enabled: flag(true), Paused: flag(true)})
	f.sweep()
	if len(f.gh.merges) != 0 {
		t.Fatal("merged with the kill switch on")
	}
	f.setSwitch(api, automerge.SwitchUpdate{Paused: flag(false)})
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatal("not merged once re-enabled")
	}
}

func TestSwitchEnablesOverDisabledConfigAndAudits(t *testing.T) {
	f := newFixture(t, &domain.AutoMergeConfig{RequiredChecks: []string{"test"}})
	f.addPR(1)
	api, _ := switchService(f)
	f.setSwitch(api, automerge.SwitchUpdate{Enabled: flag(true)})
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatal("not merged after enabling by API")
	}
	changes := f.status(api).PolicyChanges
	if len(changes) != 1 || changes[0].Actor != "operator:abc" || changes[0].Target != "switch" ||
		changes[0].ChangedAt.IsZero() || changes[0].Before.Enabled || !changes[0].After.Enabled {
		t.Fatalf("changes = %+v", changes)
	}
}

func TestSwitchWriteKillSwitchAndRefusals(t *testing.T) {
	f := newFixture(t, nil)
	api, _ := switchService(f)
	if _, err := api.SetSwitch(f.ctx, "mer", "operator:abc", automerge.SwitchUpdate{Enabled: flag(true)}); !errors.Is(err, automerge.ErrInvalidPolicy) {
		t.Fatalf("enabled with no required checks: %v", err)
	}
	// Turning it off needs no configuration.
	f.setSwitch(api, automerge.SwitchUpdate{Paused: flag(true)})
}

// With the write kill switch off, a running auto-merge can still be stopped and
// nothing can be loosened.
func TestWriteKillSwitchStillAllowsStopping(t *testing.T) {
	for name, contents := range map[string]string{"absent": "", "off": `{"enabled":false}`, "unreadable": "nonsense"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, enabled())
			f.addPR(1)
			path := filepath.Join(t.TempDir(), automerge.WriteSwitchFile)
			if contents != "" {
				if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			api := automerge.New(f.store, path)

			f.setSwitch(api, automerge.SwitchUpdate{Paused: flag(true)})
			f.setSwitch(api, automerge.SwitchUpdate{Enabled: flag(false)})
			f.setSwitch(api, automerge.SwitchUpdate{Enabled: flag(false), Paused: flag(true)})
			f.sweep()
			if len(f.gh.merges) != 0 {
				t.Fatal("merged after being stopped")
			}
			for _, update := range []automerge.ConfigUpdate{{Paused: flag(true)}, {Enabled: flag(false)}} {
				if _, err := api.SetConfig(f.ctx, "mer", "operator:abc", update); err != nil {
					t.Fatalf("config stop: %v", err)
				}
			}

			for _, update := range []automerge.SwitchUpdate{
				{}, {Enabled: flag(true)}, {Paused: flag(false)},
				{Enabled: flag(false), Paused: flag(false)}, {Enabled: flag(true), Paused: flag(true)},
			} {
				if _, err := api.SetSwitch(f.ctx, "mer", "operator:abc", update); !errors.Is(err, automerge.ErrWritesDisabled) {
					t.Fatalf("switch %+v: %v", update, err)
				}
			}
			for _, update := range []automerge.ConfigUpdate{
				{}, {Enabled: flag(true)}, {Paused: flag(false)}, {RequiredChecks: []string{"other"}},
				{Enabled: flag(false), RequiredChecks: []string{}},
				{Enabled: flag(false), Paused: flag(false)}, {Enabled: flag(true), Paused: flag(true)},
			} {
				if _, err := api.SetConfig(f.ctx, "mer", "operator:abc", update); !errors.Is(err, automerge.ErrWritesDisabled) {
					t.Fatalf("config %+v: %v", update, err)
				}
			}
			status := f.status(api)
			if status.Policy.Enabled || !status.Policy.Paused || status.PolicyWritesEnabled || len(status.PolicyChanges) != 5 {
				t.Fatalf("status = %+v", status)
			}
		})
	}
}

func TestReaddedProjectStartsFromConfig(t *testing.T) {
	f := newFixture(t, nil)
	api, _ := switchService(f)
	f.setSwitch(api, automerge.SwitchUpdate{Paused: flag(true)})
	row, _, err := f.store.GetProject(f.ctx, "mer")
	if err != nil {
		t.Fatal(err)
	}
	override, err := f.store.GetAutoMergeOverride(f.ctx, "mer")
	if err != nil {
		t.Fatal(err)
	}
	row.RegisteredAt = row.RegisteredAt.Add(1)
	if got := domain.EffectiveAutoMerge(row, override); got.Paused || got.PausedSource != domain.AutoMergeSourceDefault {
		t.Fatalf("override carried to a new registration: %+v", got)
	}
}
