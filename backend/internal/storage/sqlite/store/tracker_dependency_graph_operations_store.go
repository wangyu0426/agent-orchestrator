package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const maxTrackerDependencyGraphOperationBytes = 1 << 20

type dependencyGraphGateRegistry struct {
	mu    sync.Mutex
	gates map[string]*sync.RWMutex
}

// CreateTrackerDependencyGraphOperation stores the approved plan before its
// first provider write. The table's partial unique index fences concurrent
// publications for one project; only the latest 20 published records remain.
func (s *Store) CreateTrackerDependencyGraphOperation(ctx context.Context, operation domain.TrackerDependencyGraphOperation) error {
	if operation.ID == "" || operation.ProjectID == "" || operation.IdempotencyKey == "" || operation.PlanHash == "" || operation.Identity == "" || operation.State != "applying" {
		return errors.New("tracker dependency graph operation is incomplete")
	}
	encoded, err := encodeDependencyGraphOperation(operation)
	if err != nil {
		return err
	}
	gate := s.dependencyGraphGate(string(operation.ProjectID))
	gate.Lock()
	defer gate.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "create tracker dependency graph operation", func(q *gen.Queries) error {
		if err := q.TrimPublishedTrackerDependencyGraphOperations(ctx, gen.TrimPublishedTrackerDependencyGraphOperationsParams{ProjectID: string(operation.ProjectID), ProjectID_2: string(operation.ProjectID)}); err != nil {
			return err
		}
		return q.InsertTrackerDependencyGraphOperation(ctx, gen.InsertTrackerDependencyGraphOperationParams{
			OperationID:    operation.ID,
			ProjectID:      string(operation.ProjectID),
			Repository:     operation.Repository,
			Identity:       operation.Identity,
			PlanHash:       operation.PlanHash,
			IdempotencyKey: operation.IdempotencyKey,
			State:          operation.State,
			OperationJson:  encoded,
			CreatedAt:      operation.CreatedAt,
			UpdatedAt:      operation.UpdatedAt,
		})
	})
}

// AcquireTrackerDependencyGraphIssueGate serializes the start of graph
// publication with resolver assignments and intake spawns. The caller holds
// the returned lease through its external action. Operation creation takes the
// exclusive project gate, so either that action finishes before the apply is
// recorded, or it sees the durable apply fence and is skipped.
func (s *Store) AcquireTrackerDependencyGraphIssueGate(ctx context.Context, projectID string, issue int, issueBody string) (func(), bool, error) {
	if issue <= 0 {
		return nil, false, errors.New("dependency graph issue gate requires a positive issue number")
	}
	gate := s.dependencyGraphGate(projectID)
	gate.RLock()
	release := gate.RUnlock
	if err := ctx.Err(); err != nil {
		release()
		return nil, false, err
	}
	fenced, err := s.IsTrackerDependencyGraphIssueFenced(ctx, projectID, issue, issueBody)
	if err != nil {
		release()
		return nil, false, err
	}
	if fenced {
		release()
		return nil, false, nil
	}
	return release, true, nil
}

func (s *Store) dependencyGraphGate(projectID string) *sync.RWMutex {
	registry := s.dependencyGraphGates
	registry.mu.Lock()
	defer registry.mu.Unlock()
	gate := registry.gates[projectID]
	if gate == nil {
		gate = &sync.RWMutex{}
		registry.gates[projectID] = gate
	}
	return gate
}

// GetTrackerDependencyGraphOperationByKey returns the durable operation for
// one project-scoped idempotency key.
func (s *Store) GetTrackerDependencyGraphOperationByKey(ctx context.Context, projectID, idempotencyKey string) (domain.TrackerDependencyGraphOperation, bool, error) {
	row, err := s.qr.GetTrackerDependencyGraphOperationByKey(ctx, gen.GetTrackerDependencyGraphOperationByKeyParams{ProjectID: projectID, IdempotencyKey: idempotencyKey})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrackerDependencyGraphOperation{}, false, nil
	}
	if err != nil {
		return domain.TrackerDependencyGraphOperation{}, false, fmt.Errorf("read tracker dependency graph operation: %w", err)
	}
	operation, err := decodeDependencyGraphOperation(row.OperationJson)
	return operation, err == nil, err
}

// GetTrackerDependencyGraphOperationByID returns one exact durable operation.
func (s *Store) GetTrackerDependencyGraphOperationByID(ctx context.Context, operationID string) (domain.TrackerDependencyGraphOperation, bool, error) {
	row, err := s.qr.GetTrackerDependencyGraphOperationByID(ctx, operationID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrackerDependencyGraphOperation{}, false, nil
	}
	if err != nil {
		return domain.TrackerDependencyGraphOperation{}, false, fmt.Errorf("read tracker dependency graph operation: %w", err)
	}
	operation, err := decodeDependencyGraphOperation(row.OperationJson)
	return operation, err == nil, err
}

// UpdateTrackerDependencyGraphOperation persists bounded provider progress or
// a safe failure description. It cannot transition a published operation back
// into an active state.
func (s *Store) UpdateTrackerDependencyGraphOperation(ctx context.Context, operation domain.TrackerDependencyGraphOperation) error {
	if operation.ID == "" || operation.State != "applying" && operation.State != "needs_repair" {
		return errors.New("tracker dependency graph operation update is invalid")
	}
	encoded, err := encodeDependencyGraphOperation(operation)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.UpdateTrackerDependencyGraphOperation(ctx, gen.UpdateTrackerDependencyGraphOperationParams{
		State: operation.State, OperationJson: encoded, UpdatedAt: operation.UpdatedAt, OperationID: operation.ID,
	})
	if err != nil {
		return fmt.Errorf("update tracker dependency graph operation: %w", err)
	}
	if rows != 1 {
		return errors.New("tracker dependency graph operation disappeared")
	}
	return nil
}

// TerminateTrackerDependencyGraphOperation atomically records an explicit
// operator recovery and changes the operation to a terminal state. The project
// gate makes no-write cancellation serialize with intake/resolver actions;
// quarantined operations remain in their issue-fence query after this write.
func (s *Store) TerminateTrackerDependencyGraphOperation(ctx context.Context, operation domain.TrackerDependencyGraphOperation) error {
	if operation.ID == "" || operation.ProjectID == "" || operation.Recovery == nil || operation.State != "cancelled" && operation.State != "quarantined" {
		return errors.New("tracker dependency graph recovery is incomplete")
	}
	if strings.TrimSpace(operation.Recovery.Operator) == "" || strings.TrimSpace(operation.Recovery.Reason) == "" || operation.Recovery.At.IsZero() {
		return errors.New("tracker dependency graph recovery audit is incomplete")
	}
	switch operation.State {
	case "cancelled":
		if operation.Recovery.Action != domain.TrackerDependencyGraphRecoveryConfirmNoWrites || !operation.Recovery.ConfirmedNoWrites || len(operation.QuarantinedIssueNumbers) != 0 {
			return errors.New("cancelled dependency graph operation must have a no-write attestation without quarantined issues")
		}
	case "quarantined":
		if operation.Recovery.Action != domain.TrackerDependencyGraphRecoveryQuarantine || operation.Recovery.ConfirmedNoWrites || !sameIssueNumbers(operation.QuarantinedIssueNumbers, operation.Recovery.AffectedIssueNumbers) {
			return errors.New("quarantined dependency graph operation must persist its matching issue quarantine audit")
		}
	}
	encoded, err := encodeDependencyGraphOperation(operation)
	if err != nil {
		return err
	}
	gate := s.dependencyGraphGate(string(operation.ProjectID))
	gate.Lock()
	defer gate.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "terminate tracker dependency graph operation", func(q *gen.Queries) error {
		rows, err := q.TerminateTrackerDependencyGraphOperation(ctx, gen.TerminateTrackerDependencyGraphOperationParams{
			State: operation.State, OperationJson: encoded, UpdatedAt: operation.UpdatedAt, OperationID: operation.ID,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return errors.New("tracker dependency graph operation is no longer active")
		}
		return nil
	})
}

func sameIssueNumbers(left, right []int) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// IsTrackerDependencyGraphIssueFenced is an optional intake gate. It returns
// true for issues mapped to an active apply, issues with a durable quarantine,
// and issues carrying an attempted-create marker that may still be unresolved.
func (s *Store) IsTrackerDependencyGraphIssueFenced(ctx context.Context, projectID string, issue int, issueBody string) (bool, error) {
	operations, err := s.fencedDependencyGraphOperations(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, operation := range operations {
		if operation.State == "quarantined" {
			for _, number := range operation.QuarantinedIssueNumbers {
				if number == issue {
					return true, nil
				}
			}
			if issueHasAttemptedCreateMarker(operation, issueBody) {
				return true, nil
			}
			continue
		}
		for _, number := range operation.QuarantinedIssueNumbers {
			if number == issue {
				return true, nil
			}
		}
		for _, number := range operation.IssueNumbers {
			if number == issue {
				return true, nil
			}
		}
		if issueHasAttemptedCreateMarker(operation, issueBody) {
			return true, nil
		}
	}
	return false, nil
}

// IsTrackerDependencyGraphRootFenced protects an active operation's root and
// any quarantined root issue or unresolved attempted-create marker.
func (s *Store) IsTrackerDependencyGraphRootFenced(ctx context.Context, projectID string, rootIssue int, issueBody string) (bool, error) {
	operations, err := s.fencedDependencyGraphOperations(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, operation := range operations {
		if operation.State == "quarantined" {
			for _, number := range operation.QuarantinedIssueNumbers {
				if number == rootIssue {
					return true, nil
				}
			}
			if issueHasAttemptedCreateMarker(operation, issueBody) {
				return true, nil
			}
			continue
		}
		if operation.IssueNumbers[operation.Plan.RootKey] == rootIssue {
			return true, nil
		}
		if issueHasAttemptedCreateMarker(operation, issueBody) {
			return true, nil
		}
	}
	return false, nil
}

func issueHasAttemptedCreateMarker(operation domain.TrackerDependencyGraphOperation, issueBody string) bool {
	for _, node := range operation.Plan.Nodes {
		if node.NewIssue != nil && operation.IssueCreateAttempted[node.Key] && strings.Contains(issueBody, domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)) {
			return true
		}
	}
	return false
}

func (s *Store) fencedDependencyGraphOperations(ctx context.Context, projectID string) ([]domain.TrackerDependencyGraphOperation, error) {
	rows, err := s.qr.ListFencedTrackerDependencyGraphOperations(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list fenced tracker dependency graph operations: %w", err)
	}
	out := make([]domain.TrackerDependencyGraphOperation, 0, len(rows))
	for _, encoded := range rows {
		operation, err := decodeDependencyGraphOperation(encoded)
		if err != nil {
			return nil, err
		}
		out = append(out, operation)
	}
	return out, nil
}

// PublishTrackerDependencyGraphOperation atomically adds the project root and
// changes the operation to published. It takes the exclusive project gate so
// intake and resolver actions holding a read lease finish before config changes;
// new actions then read the fully published graph before acting.
func (s *Store) PublishTrackerDependencyGraphOperation(ctx context.Context, operationID string, now time.Time, defaults domain.ProjectDefaults) error {
	storedOperation, err := s.qr.GetTrackerDependencyGraphOperationByID(ctx, operationID)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("tracker dependency graph operation disappeared")
	}
	if err != nil {
		return fmt.Errorf("read tracker dependency graph operation before publication: %w", err)
	}
	gate := s.dependencyGraphGate(storedOperation.ProjectID)
	gate.Lock()
	defer gate.Unlock()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "publish tracker dependency graph operation", func(q *gen.Queries) error {
		row, err := q.GetTrackerDependencyGraphOperationByID(ctx, operationID)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("tracker dependency graph operation disappeared")
		}
		if err != nil {
			return err
		}
		operation, err := decodeDependencyGraphOperation(row.OperationJson)
		if err != nil {
			return err
		}
		if operation.State == "published" {
			return nil
		}
		if operation.State != "applying" || !operation.GraphVerified {
			return errors.New("dependency graph operation has not verified every planned GitHub mutation")
		}
		if len(operation.IssueNumbers) != len(operation.Plan.Nodes) {
			return errors.New("verified dependency graph operation is missing plan issue mappings")
		}
		seenIssues := make(map[int]bool, len(operation.IssueNumbers))
		for _, node := range operation.Plan.Nodes {
			number := operation.IssueNumbers[node.Key]
			if number <= 0 || seenIssues[number] {
				return errors.New("verified dependency graph operation has invalid issue mappings")
			}
			seenIssues[number] = true
		}
		rootIssue := operation.IssueNumbers[operation.Plan.RootKey]
		if rootIssue <= 0 {
			return errors.New("verified operation has no resolved root issue")
		}
		stored, err := q.GetProject(ctx, operation.ProjectID)
		if errors.Is(err, sql.ErrNoRows) || stored.ArchivedAt.Valid {
			return errors.New("project is unavailable for dependency graph publication")
		}
		if err != nil {
			return err
		}
		project := projectRowFromGen(stored)
		effectiveIntake, err := validateDependencyGraphPublicationConfig(project, operation, defaults)
		if err != nil {
			return err
		}
		intake := project.Config.TrackerIntake
		found := false
		approvalChanged := false
		for rootIndex, root := range intake.DependencyRoots {
			if root.Issue != rootIssue {
				continue
			}
			if !strings.EqualFold(root.ReleaseAssignee, operation.Plan.ReleaseAssignee) {
				return errors.New("project root is registered with a different release assignee")
			}
			found = true
			// The owner-approved plan approves exactly this manifest revision. A
			// root that already pins a different approved revision is not
			// silently re-approved by a plan; changing it needs its own approval.
			if root.ApprovedManifestHash != "" && root.ApprovedManifestHash != operation.ManifestHash {
				return errors.New("project root already pins a different approved manifest revision; a plan cannot change it")
			}
			if root.ApprovedManifestHash == "" {
				intake.DependencyRoots[rootIndex].ApprovedManifestHash = operation.ManifestHash
				approvalChanged = true
			}
			break
		}
		if !found || approvalChanged {
			validationConfig := project.Config
			if !found {
				if len(intake.DependencyRoots) >= domain.MaxTrackerDependencyRoots {
					return fmt.Errorf("project already has the maximum of %d dependency roots", domain.MaxTrackerDependencyRoots)
				}
				if strings.TrimSpace(intake.Assignee) == "" {
					intake.Assignee = effectiveIntake.Assignee
				}
				newRoot := domain.TrackerDependencyRoot{Issue: rootIssue, ReleaseAssignee: operation.Plan.ReleaseAssignee, ApprovedManifestHash: operation.ManifestHash}
				intake.DependencyRoots = append(intake.DependencyRoots, newRoot)
				effectiveIntake.DependencyRoots = append(append([]domain.TrackerDependencyRoot(nil), effectiveIntake.DependencyRoots...), newRoot)
			}
			validationConfig.TrackerIntake = effectiveIntake
			if err := validationConfig.Validate(); err != nil {
				return fmt.Errorf("updated project dependency roots are invalid: %w", err)
			}
			project.Config.TrackerIntake = intake
			encodedConfig, err := marshalProjectConfig(project.Config)
			if err != nil {
				return err
			}
			rows, err := q.UpdateProjectSettings(ctx, gen.UpdateProjectSettingsParams{ID: domain.ProjectID(project.ID), DisplayName: project.DisplayName, Config: encodedConfig})
			if err != nil {
				return err
			}
			if rows != 1 {
				return errors.New("project disappeared during dependency graph publication")
			}
		}
		operation.State = "published"
		operation.LastError = ""
		operation.RepairRequired = false
		operation.UpdatedAt = now.UTC()
		encodedOperation, err := encodeDependencyGraphOperation(operation)
		if err != nil {
			return err
		}
		rows, err := q.UpdateTrackerDependencyGraphOperation(ctx, gen.UpdateTrackerDependencyGraphOperationParams{
			State: operation.State, OperationJson: encodedOperation, UpdatedAt: operation.UpdatedAt, OperationID: operation.ID,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return errors.New("operation disappeared during publication")
		}
		return nil
	})
}

func validateDependencyGraphPublicationConfig(project domain.ProjectRecord, operation domain.TrackerDependencyGraphOperation, defaults domain.ProjectDefaults) (domain.TrackerIntakeConfig, error) {
	if project.Config.WithDefaults().DefaultBranch != operation.DefaultBranchSetting {
		return domain.TrackerIntakeConfig{}, errors.New("project default branch setting changed before publication")
	}
	configured := project.Config.TrackerIntake
	if !configured.Enabled || configured.Disabled {
		return domain.TrackerIntakeConfig{}, errors.New("project tracker intake changed before publication")
	}
	intake, _ := project.Config.EffectiveTrackerIntake(defaults)
	intake = intake.WithDefaults()
	if strings.TrimSpace(intake.Assignee) == "" || !strings.EqualFold(intake.Assignee, "*") && !strings.EqualFold(intake.Assignee, operation.Plan.ReleaseAssignee) {
		return domain.TrackerIntakeConfig{}, errors.New("project intake assignee changed before publication")
	}
	repository, err := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, intake)
	if err != nil || !strings.EqualFold(repository, operation.Repository) {
		return domain.TrackerIntakeConfig{}, errors.New("project repository changed before publication")
	}
	if intake.NoPRCompletionPolicy != operation.Plan.CompletionPolicy {
		return domain.TrackerIntakeConfig{}, errors.New("project completion policy changed before publication")
	}
	return intake, nil
}

func encodeDependencyGraphOperation(operation domain.TrackerDependencyGraphOperation) (string, error) {
	encoded, err := json.Marshal(operation)
	if err != nil {
		return "", fmt.Errorf("encode tracker dependency graph operation: %w", err)
	}
	if len(encoded) > maxTrackerDependencyGraphOperationBytes {
		return "", fmt.Errorf("tracker dependency graph operation exceeds %d bytes", maxTrackerDependencyGraphOperationBytes)
	}
	return string(encoded), nil
}

func decodeDependencyGraphOperation(encoded string) (domain.TrackerDependencyGraphOperation, error) {
	var operation domain.TrackerDependencyGraphOperation
	if len(encoded) > maxTrackerDependencyGraphOperationBytes {
		return operation, errors.New("stored tracker dependency graph operation exceeds its bound")
	}
	if err := json.Unmarshal([]byte(encoded), &operation); err != nil {
		return operation, fmt.Errorf("decode tracker dependency graph operation: %w", err)
	}
	if operation.ID == "" || operation.ProjectID == "" || operation.PlanHash == "" || operation.Identity == "" || operation.State == "" {
		return domain.TrackerDependencyGraphOperation{}, errors.New("stored tracker dependency graph operation is incomplete")
	}
	return operation, nil
}

// ApproveTrackerDependencyRootManifest atomically moves one configured root's
// approved manifest revision from previous to next. The compare-and-set under
// the project gate means a stale approval, or a concurrent one, cannot
// overwrite a newer decision; it fails with ErrManifestApprovalStale.
func (s *Store) ApproveTrackerDependencyRootManifest(ctx context.Context, projectID domain.ProjectID, root int, previous, next string) error {
	if !domain.ValidManifestHash(next) || previous != "" && !domain.ValidManifestHash(previous) {
		return errors.New("manifest hashes must be 64 lowercase hex characters")
	}
	gate := s.dependencyGraphGate(string(projectID))
	gate.Lock()
	defer gate.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "approve tracker dependency root manifest", func(q *gen.Queries) error {
		stored, err := q.GetProject(ctx, projectID)
		if errors.Is(err, sql.ErrNoRows) || stored.ArchivedAt.Valid {
			return errors.New("project is unavailable for manifest approval")
		}
		if err != nil {
			return err
		}
		project := projectRowFromGen(stored)
		roots := project.Config.TrackerIntake.DependencyRoots
		for i := range roots {
			if roots[i].Issue != root {
				continue
			}
			if roots[i].ApprovedManifestHash != previous {
				return domain.ErrManifestApprovalStale
			}
			roots[i].ApprovedManifestHash = next
			encoded, err := marshalProjectConfig(project.Config)
			if err != nil {
				return err
			}
			rows, err := q.UpdateProjectSettings(ctx, gen.UpdateProjectSettingsParams{ID: projectID, DisplayName: project.DisplayName, Config: encoded})
			if err != nil {
				return err
			}
			if rows != 1 {
				return errors.New("project disappeared during manifest approval")
			}
			return nil
		}
		return fmt.Errorf("issue #%d is not a configured dependency root", root)
	})
}

// RemoveTrackerDependencyRoot atomically removes a configured dependency root
// and its approvedManifestHash record from the project's config. Any in-flight
// member sessions are untouched. If the root is not configured, removed is
// false and no row is written.
func (s *Store) RemoveTrackerDependencyRoot(
	ctx context.Context,
	projectID domain.ProjectID,
	root int,
) (removed bool, previousApprovedHash string, remainingRoots int, err error) {
	gate := s.dependencyGraphGate(string(projectID))
	gate.Lock()
	defer gate.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err = s.inTx(ctx, "remove tracker dependency root", func(q *gen.Queries) error {
		stored, err := q.GetProject(ctx, projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("project %q not found", projectID)
		}
		if stored.ArchivedAt.Valid {
			return errors.New("project is archived")
		}
		if err != nil {
			return err
		}
		project := projectRowFromGen(stored)
		roots := project.Config.TrackerIntake.DependencyRoots
		filtered := make([]domain.TrackerDependencyRoot, 0, len(roots))
		for _, r := range roots {
			if r.Issue == root {
				if !removed {
					previousApprovedHash = r.ApprovedManifestHash
				}
				removed = true
				continue
			}
			filtered = append(filtered, r)
		}
		remainingRoots = len(filtered)
		if !removed {
			return nil
		}
		if len(filtered) == 0 {
			project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{}
		} else {
			project.Config.TrackerIntake.DependencyRoots = filtered
		}
		encoded, err := marshalProjectConfig(project.Config)
		if err != nil {
			return err
		}
		rows, err := q.UpdateProjectSettings(ctx, gen.UpdateProjectSettingsParams{
			ID:          projectID,
			DisplayName: project.DisplayName,
			Config:      encoded,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return errors.New("project disappeared during dependency root removal")
		}
		return nil
	})
	return removed, previousApprovedHash, remainingRoots, err
}

// RegisterTrackerDependencyRootManifest atomically registers a new dependency
// root or updates an existing root's approved manifest revision from previous
// to next inside a single transaction. When the root is already approved with
// next and previous matches, no config row is written and changed is false.
// On failure, no partial root configuration is persisted.
func (s *Store) RegisterTrackerDependencyRootManifest(
	ctx context.Context,
	projectID domain.ProjectID,
	root int,
	previous *string,
	next string,
	defaults domain.ProjectDefaults,
) (changed bool, releaseAssignee string, err error) {
	if !domain.ValidManifestHash(next) || (previous != nil && !domain.ValidManifestHash(*previous)) {
		return false, "", errors.New("manifest hashes must be 64 lowercase hex characters")
	}
	gate := s.dependencyGraphGate(string(projectID))
	gate.Lock()
	defer gate.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err = s.inTx(ctx, "register tracker dependency root manifest", func(q *gen.Queries) error {
		stored, err := q.GetProject(ctx, projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("project %q not found", projectID)
		}
		if stored.ArchivedAt.Valid {
			return errors.New("project is archived")
		}
		if err != nil {
			return err
		}
		project := projectRowFromGen(stored)
		configured := project.Config.TrackerIntake
		if !configured.Enabled || configured.Disabled {
			return domain.ErrDependencyRootIntakeDisabled
		}
		effectiveIntake, _ := project.Config.EffectiveTrackerIntake(defaults)
		effectiveIntake = effectiveIntake.WithDefaults()
		if effectiveIntake.Provider != "" && effectiveIntake.Provider != domain.TrackerProviderGitHub {
			return domain.ErrDependencyRootProviderUnsupported
		}

		roots := configured.DependencyRoots
		matchIdx := -1
		for i := range roots {
			if roots[i].Issue == root {
				if matchIdx >= 0 {
					return domain.ErrDependencyRootDuplicate
				}
				matchIdx = i
			}
		}

		if matchIdx >= 0 {
			currentPrev := roots[matchIdx].ApprovedManifestHash
			if (currentPrev == "" && previous != nil) || (currentPrev != "" && (previous == nil || *previous != currentPrev)) {
				return domain.ErrManifestApprovalStale
			}
			releaseAssignee = roots[matchIdx].ReleaseAssignee
			if currentPrev == next {
				changed = false
				return nil
			}
			roots[matchIdx].ApprovedManifestHash = next
			project.Config.TrackerIntake.DependencyRoots = roots
			effectiveCopy := append([]domain.TrackerDependencyRoot(nil), effectiveIntake.DependencyRoots...)
			for i := range effectiveCopy {
				if effectiveCopy[i].Issue == root {
					effectiveCopy[i].ApprovedManifestHash = next
				}
			}
			effectiveIntake.DependencyRoots = effectiveCopy
		} else {
			if previous != nil {
				return domain.ErrManifestApprovalStale
			}
			if len(configured.DependencyRoots) >= domain.MaxTrackerDependencyRoots {
				return domain.ErrDependencyRootLimitReached
			}
			assignee, err := domain.ResolveDependencyRootReleaseAssignee(effectiveIntake)
			if err != nil {
				return err
			}
			releaseAssignee = assignee
			if strings.TrimSpace(configured.Assignee) == "" {
				configured.Assignee = effectiveIntake.Assignee
			}
			newRoot := domain.TrackerDependencyRoot{
				Issue:                root,
				ReleaseAssignee:      assignee,
				ApprovedManifestHash: next,
			}
			configured.DependencyRoots = append(configured.DependencyRoots, newRoot)
			effectiveIntake.DependencyRoots = append(append([]domain.TrackerDependencyRoot(nil), effectiveIntake.DependencyRoots...), newRoot)
			project.Config.TrackerIntake = configured
		}

		validationConfig := project.Config
		validationConfig.TrackerIntake = effectiveIntake
		if err := validationConfig.Validate(); err != nil {
			return fmt.Errorf("updated project dependency roots are invalid: %w", err)
		}
		encoded, err := marshalProjectConfig(project.Config)
		if err != nil {
			return err
		}
		rows, err := q.UpdateProjectSettings(ctx, gen.UpdateProjectSettingsParams{
			ID:          projectID,
			DisplayName: project.DisplayName,
			Config:      encoded,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return errors.New("project disappeared during manifest registration")
		}
		changed = true
		return nil
	})
	return changed, releaseAssignee, err
}
