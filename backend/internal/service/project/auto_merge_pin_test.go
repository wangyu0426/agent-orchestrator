package project_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	automergesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/automerge"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/project"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Only the owner's policy write may change auto-merge: agents can write
// project config, so a generic write must neither enable it nor lift it.
func TestManager_GenericConfigWritesCannotChangeAutoMerge(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpen(t)
	m := project.NewWithDeps(project.Deps{Store: store})
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "demo", Path: t.TempDir(), RegisteredAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stored := func() *domain.AutoMergeConfig {
		row, _, err := store.GetProject(ctx, "demo")
		if err != nil {
			t.Fatal(err)
		}
		return row.Config.AutoMerge
	}
	set := func(policy *domain.AutoMergeConfig) {
		t.Helper()
		if _, err := m.SetConfig(ctx, "demo", project.SetConfigInput{Config: domain.ProjectConfig{AutoMerge: policy}}); err != nil {
			t.Fatal(err)
		}
	}

	set(&domain.AutoMergeConfig{Enabled: true, RequiredChecks: []string{"test"}})
	if stored() != nil {
		t.Fatal("a generic write enabled auto-merge")
	}

	switchPath := filepath.Join(t.TempDir(), automergesvc.WriteSwitchFile)
	if err := os.WriteFile(switchPath, []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	owner := automergesvc.New(store, switchPath)
	yes := true
	if _, err := owner.SetConfig(ctx, "demo", "operator:test", automergesvc.ConfigUpdate{Enabled: &yes}); !errors.Is(err, automergesvc.ErrInvalidPolicy) {
		t.Fatalf("enabling without a required check: %v", err)
	}
	if _, err := owner.SetConfig(ctx, "demo", "operator:test", automergesvc.ConfigUpdate{Enabled: &yes, Paused: &yes, RequiredChecks: []string{"test"}}); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []*domain.AutoMergeConfig{nil, {Enabled: true, RequiredChecks: []string{"other"}}} {
		set(attempt)
		if got := stored(); got == nil || !got.Paused || got.RequiredChecks[0] != "test" {
			t.Fatalf("a generic write changed the policy to %+v", got)
		}
	}
}
