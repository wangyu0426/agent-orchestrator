package automerge

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const statusRecordLimit = 100

// The refusals a caller can act on. Anything else is an internal failure.
var (
	ErrProjectNotFound = errors.New("automerge: unknown project")
	ErrInvalidPolicy   = errors.New("automerge: invalid policy")
	ErrSettingsChanged = errors.New("automerge: project settings changed during the update; retry")
)

// SettingsStore is the durable state behind the policy and its status.
type SettingsStore interface {
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	UpdateProjectSettingsIfUnchanged(ctx context.Context, id, expectedDisplayName string, expectedConfig domain.ProjectConfig, displayName string, config domain.ProjectConfig) (bool, error)
	ListOpenAutoMergeEvaluations(context.Context, domain.ProjectID) ([]domain.AutoMergeEvaluation, error)
	ListAutoMergeRecords(context.Context, domain.ProjectID, int) ([]domain.AutoMergeRecord, error)
}

// Service reads auto-merge status and applies the owner's policy.
type Service struct{ store SettingsStore }

// New builds the service.
func New(store SettingsStore) *Service { return &Service{store: store} }

// Status is a project's policy, why each open PR has not merged, and what did.
type Status struct {
	ProjectID domain.ProjectID       `json:"projectId"`
	Policy    domain.AutoMergeConfig `json:"policy"`
	// PullRequests is empty while the policy is off.
	PullRequests []domain.AutoMergeEvaluation `json:"pullRequests"`
	// Records is the audit trail, newest first.
	Records []domain.AutoMergeRecord `json:"records"`
}

// PolicyUpdate changes the policy. An omitted field keeps its stored value.
type PolicyUpdate struct {
	Enabled        *bool    `json:"enabled,omitempty"`
	Paused         *bool    `json:"paused,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty" nullable:"false"`
}

// Status reports the project's auto-merge state.
func (s *Service) Status(ctx context.Context, id domain.ProjectID) (Status, error) {
	row, err := s.project(ctx, id)
	if err != nil {
		return Status{}, err
	}
	out := Status{ProjectID: id, PullRequests: []domain.AutoMergeEvaluation{}, Records: []domain.AutoMergeRecord{}}
	if row.Config.AutoMerge != nil {
		out.Policy = *row.Config.AutoMerge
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
	return out, nil
}

// SetPolicy applies an owner's change. Only the owner route may call it.
func (s *Service) SetPolicy(ctx context.Context, id domain.ProjectID, update PolicyUpdate) (domain.AutoMergeConfig, error) {
	row, err := s.project(ctx, id)
	if err != nil {
		return domain.AutoMergeConfig{}, err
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
	if err := policy.Validate(); err != nil {
		return domain.AutoMergeConfig{}, fmt.Errorf("%w: %w", ErrInvalidPolicy, err)
	}
	if policy.Enabled && row.Kind.WithDefault() == domain.ProjectKindScratch {
		return domain.AutoMergeConfig{}, fmt.Errorf("%w: scratch projects have no pull requests", ErrInvalidPolicy)
	}
	next := row.Config
	next.AutoMerge = &policy
	// Compare-and-swap: a concurrent settings write is never overwritten.
	ok, err := s.store.UpdateProjectSettingsIfUnchanged(ctx, row.ID, row.DisplayName, row.Config, row.DisplayName, next)
	if err != nil {
		return domain.AutoMergeConfig{}, fmt.Errorf("update auto-merge policy: %w", err)
	}
	if !ok {
		return domain.AutoMergeConfig{}, ErrSettingsChanged
	}
	return policy, nil
}

func (s *Service) project(ctx context.Context, id domain.ProjectID) (domain.ProjectRecord, error) {
	row, ok, err := s.store.GetProject(ctx, string(id))
	if err != nil {
		return domain.ProjectRecord{}, fmt.Errorf("load project: %w", err)
	}
	if !ok || !row.ArchivedAt.IsZero() {
		return domain.ProjectRecord{}, ErrProjectNotFound
	}
	return row, nil
}
