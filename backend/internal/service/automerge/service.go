package automerge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const statusRecordLimit = 100

// WriteSwitchFile is the policy write routes' own kill switch, in the data
// dir. Unless it holds {"enabled": true} they accept only writes that disable
// or pause; it is read on every write, so turning it off needs no restart.
const WriteSwitchFile = "auto-merge-policy-write.json"

// The refusals a caller can act on. Anything else is an internal failure.
var (
	ErrProjectNotFound = errors.New("automerge: unknown project")
	ErrInvalidPolicy   = errors.New("automerge: invalid policy")
	ErrSettingsChanged = errors.New("automerge: project settings changed during the update; retry")
	ErrWritesDisabled  = errors.New("automerge: policy writes are switched off")
)

// SettingsStore is the durable state behind the policy and its status.
type SettingsStore interface {
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	SaveAutoMergeConfig(context.Context, domain.ProjectRecord, domain.ProjectConfig, domain.AutoMergePolicyChange) (bool, error)
	GetAutoMergeOverride(context.Context, domain.ProjectID) (domain.AutoMergeOverride, error)
	SaveAutoMergeSwitch(context.Context, domain.AutoMergeOverride, domain.AutoMergePolicyChange) error
	ListAutoMergePolicyChanges(context.Context, domain.ProjectID, int) ([]domain.AutoMergePolicyChange, error)
	ListOpenAutoMergeEvaluations(context.Context, domain.ProjectID) ([]domain.AutoMergeEvaluation, error)
	ListAutoMergeRecords(context.Context, domain.ProjectID, int) ([]domain.AutoMergeRecord, error)
}

// Service reads auto-merge status and applies the owner's policy.
type Service struct {
	store      SettingsStore
	switchPath string
	// mu keeps each audit record's before and after true under concurrent writes.
	mu sync.Mutex
}

// New builds the service. switchPath is the policy write kill switch.
func New(store SettingsStore, switchPath string) *Service {
	return &Service{store: store, switchPath: switchPath}
}

// Status is a project's policy, why each open PR has not merged, and what did.
type Status struct {
	ProjectID domain.ProjectID      `json:"projectId"`
	Policy    domain.AutoMergeState `json:"policy"`
	// PolicyWritesEnabled reports the write routes' own kill switch. Disabling
	// and pausing are accepted either way.
	PolicyWritesEnabled bool `json:"policyWritesEnabled"`
	// PullRequests is empty while the policy is off.
	PullRequests []domain.AutoMergeEvaluation `json:"pullRequests"`
	// Records is the merge audit trail, newest first.
	Records []domain.AutoMergeRecord `json:"records"`
	// PolicyChanges is the policy audit trail, newest first.
	PolicyChanges []domain.AutoMergePolicyChange `json:"policyChanges"`
}

// SwitchUpdate is all the switch API can write. An omitted field keeps its value.
type SwitchUpdate struct {
	Enabled *bool `json:"enabled,omitempty"`
	Paused  *bool `json:"paused,omitempty"`
}

// ConfigUpdate changes the boot default. An omitted field keeps its value.
type ConfigUpdate struct {
	Enabled        *bool    `json:"enabled,omitempty"`
	Paused         *bool    `json:"paused,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty" nullable:"false"`
}

// Status reports the project's auto-merge state.
func (s *Service) Status(ctx context.Context, id domain.ProjectID) (Status, error) {
	row, override, err := s.load(ctx, id)
	if err != nil {
		return Status{}, err
	}
	out := Status{
		ProjectID: id, Policy: domain.EffectiveAutoMerge(row, override), PolicyWritesEnabled: s.writesEnabled(),
		PullRequests: []domain.AutoMergeEvaluation{}, Records: []domain.AutoMergeRecord{}, PolicyChanges: []domain.AutoMergePolicyChange{},
	}
	if out.Policy.Enabled {
		evaluations, err := s.store.ListOpenAutoMergeEvaluations(ctx, id)
		if err != nil {
			return Status{}, fmt.Errorf("load auto-merge status: %w", err)
		}
		out.PullRequests = append(out.PullRequests, evaluations...)
	}
	records, err := s.store.ListAutoMergeRecords(ctx, id, statusRecordLimit)
	if err != nil {
		return Status{}, fmt.Errorf("load auto-merge records: %w", err)
	}
	out.Records = append(out.Records, records...)
	changes, err := s.store.ListAutoMergePolicyChanges(ctx, id, statusRecordLimit)
	if err != nil {
		return Status{}, fmt.Errorf("load auto-merge policy changes: %w", err)
	}
	out.PolicyChanges = append(out.PolicyChanges, changes...)
	return out, nil
}

// SetSwitch persists the owner's enabled and kill switch over config. Only the
// owner route may call it.
func (s *Service) SetSwitch(ctx context.Context, id domain.ProjectID, actor string, update SwitchUpdate) (domain.AutoMergeState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, override, err := s.writable(ctx, id, onlyStops(update.Enabled, update.Paused))
	if err != nil {
		return domain.AutoMergeState{}, err
	}
	if update.Enabled == nil && update.Paused == nil {
		return domain.AutoMergeState{}, fmt.Errorf("%w: set enabled, paused or both", ErrInvalidPolicy)
	}
	before := domain.EffectiveAutoMerge(row, override)
	// An override from an earlier registration of the project is dropped.
	if !override.ProjectRegisteredAt.Equal(row.RegisteredAt) {
		override = domain.AutoMergeOverride{ProjectID: id, ProjectRegisteredAt: row.RegisteredAt}
	}
	if update.Enabled != nil {
		override.Enabled = update.Enabled
	}
	if update.Paused != nil {
		override.Paused = update.Paused
	}
	after := domain.EffectiveAutoMerge(row, override)
	// Turning it off or pausing it must always work, whatever config holds.
	if update.Enabled != nil && *update.Enabled {
		if err := validatePolicy(row, after.AutoMergeConfig); err != nil {
			return domain.AutoMergeState{}, err
		}
	}
	if err := s.store.SaveAutoMergeSwitch(ctx, override, change(id, actor, "switch", before, after)); err != nil {
		return domain.AutoMergeState{}, fmt.Errorf("update auto-merge switch: %w", err)
	}
	return after, nil
}

// SetConfig changes the boot default, including the required checks. Only the
// owner route may call it.
func (s *Service) SetConfig(ctx context.Context, id domain.ProjectID, actor string, update ConfigUpdate) (domain.AutoMergeState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stop := update.RequiredChecks == nil && onlyStops(update.Enabled, update.Paused)
	row, override, err := s.writable(ctx, id, stop)
	if err != nil {
		return domain.AutoMergeState{}, err
	}
	var policy domain.AutoMergeConfig
	if row.Config.AutoMerge != nil {
		policy = *row.Config.AutoMerge
	}
	if update.Enabled != nil {
		policy.Enabled = *update.Enabled
	}
	if update.Paused != nil {
		policy.Paused = *update.Paused
	}
	if update.RequiredChecks != nil {
		policy.RequiredChecks = update.RequiredChecks
	}
	// As for the switch, stopping must work whatever the stored config holds.
	if !stop {
		if err := validatePolicy(row, policy); err != nil {
			return domain.AutoMergeState{}, err
		}
	}
	before := domain.EffectiveAutoMerge(row, override)
	next := row
	next.Config.AutoMerge = &policy
	after := domain.EffectiveAutoMerge(next, override)
	// Compare-and-swap: a concurrent settings write is never overwritten.
	ok, err := s.store.SaveAutoMergeConfig(ctx, row, next.Config, change(id, actor, "config", before, after))
	if err != nil {
		return domain.AutoMergeState{}, fmt.Errorf("update auto-merge config: %w", err)
	}
	if !ok {
		return domain.AutoMergeState{}, ErrSettingsChanged
	}
	return after, nil
}

func validatePolicy(row domain.ProjectRecord, policy domain.AutoMergeConfig) error {
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPolicy, err)
	}
	if policy.Enabled && row.Kind.WithDefault() == domain.ProjectKindScratch {
		return fmt.Errorf("%w: scratch projects have no pull requests", ErrInvalidPolicy)
	}
	return nil
}

func change(id domain.ProjectID, actor, target string, before, after domain.AutoMergeState) domain.AutoMergePolicyChange {
	return domain.AutoMergePolicyChange{
		ID: uuid.NewString(), ProjectID: id, Actor: actor, Target: target,
		Before: before, After: after, ChangedAt: time.Now().UTC(),
	}
}

func (s *Service) writesEnabled() bool {
	data, err := os.ReadFile(s.switchPath)
	if err != nil {
		return false
	}
	var file struct {
		Enabled bool `json:"enabled"`
	}
	return json.Unmarshal(data, &file) == nil && file.Enabled
}

// onlyStops reports an update that disables or pauses and does nothing else.
func onlyStops(enabled, paused *bool) bool {
	if enabled == nil && paused == nil {
		return false
	}
	return (enabled == nil || !*enabled) && (paused == nil || *paused)
}

// writable loads a project for a write. A stop is never blocked by the write
// kill switch: it must not leave auto-merge running.
func (s *Service) writable(ctx context.Context, id domain.ProjectID, stop bool) (domain.ProjectRecord, domain.AutoMergeOverride, error) {
	if !stop && !s.writesEnabled() {
		return domain.ProjectRecord{}, domain.AutoMergeOverride{}, ErrWritesDisabled
	}
	return s.load(ctx, id)
}

func (s *Service) load(ctx context.Context, id domain.ProjectID) (domain.ProjectRecord, domain.AutoMergeOverride, error) {
	row, ok, err := s.store.GetProject(ctx, string(id))
	if err != nil {
		return domain.ProjectRecord{}, domain.AutoMergeOverride{}, fmt.Errorf("load project: %w", err)
	}
	if !ok || !row.ArchivedAt.IsZero() {
		return domain.ProjectRecord{}, domain.AutoMergeOverride{}, ErrProjectNotFound
	}
	override, err := s.store.GetAutoMergeOverride(ctx, id)
	if err != nil {
		return domain.ProjectRecord{}, domain.AutoMergeOverride{}, err
	}
	return row, override, nil
}
