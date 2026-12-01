package dependencygraph

import (
	"context"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// GetOperation returns the durable recovery record for one exact operation ID.
func (p *Planner) GetOperation(ctx context.Context, projectID domain.ProjectID, operationID string) (domain.TrackerDependencyGraphOperation, error) {
	operation, found, err := p.store.GetTrackerDependencyGraphOperationByID(ctx, operationID)
	if err != nil {
		return domain.TrackerDependencyGraphOperation{}, apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_READ", "Could not read dependency graph operation", err)
	}
	if !found || operation.ProjectID != projectID {
		return domain.TrackerDependencyGraphOperation{}, apierr.NotFound("DEPENDENCY_GRAPH_OPERATION_NOT_FOUND", "Unknown dependency graph operation")
	}
	if err := p.authorizeOperationRead(ctx, operation); err != nil {
		return domain.TrackerDependencyGraphOperation{}, err
	}
	return operation, nil
}

// GetOperationByKey recovers the operation identity when an apply response was
// lost after its durable record was created.
func (p *Planner) GetOperationByKey(ctx context.Context, projectID domain.ProjectID, idempotencyKey string) (domain.TrackerDependencyGraphOperation, error) {
	if !idempotencyKeyPattern.MatchString(idempotencyKey) {
		return domain.TrackerDependencyGraphOperation{}, apierr.Invalid("DEPENDENCY_GRAPH_IDEMPOTENCY_KEY", "idempotencyKey must contain 16-128 safe characters", nil)
	}
	operation, found, err := p.store.GetTrackerDependencyGraphOperationByKey(ctx, string(projectID), idempotencyKey)
	if err != nil {
		return domain.TrackerDependencyGraphOperation{}, apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_READ", "Could not read dependency graph operation", err)
	}
	if !found {
		return domain.TrackerDependencyGraphOperation{}, apierr.NotFound("DEPENDENCY_GRAPH_OPERATION_NOT_FOUND", "No dependency graph operation exists for that idempotency key")
	}
	if err := p.authorizeOperationRead(ctx, operation); err != nil {
		return domain.TrackerDependencyGraphOperation{}, err
	}
	return operation, nil
}

// Recover terminates one stranded apply only after an operator either attests
// that no GitHub writes occurred or asks AO to quarantine every affected issue.
// It never deletes or edits GitHub issues or edges.
func (p *Planner) Recover(ctx context.Context, projectID domain.ProjectID, operationID string, request domain.TrackerDependencyGraphRecoveryRequest) (domain.TrackerDependencyGraphOperation, error) {
	if strings.TrimSpace(request.ExpectedPlanHash) == "" || len(request.ExpectedPlanHash) > 128 || strings.TrimSpace(request.IdempotencyKey) == "" || !idempotencyKeyPattern.MatchString(request.IdempotencyKey) {
		return domain.TrackerDependencyGraphOperation{}, apierr.Invalid("DEPENDENCY_GRAPH_RECOVERY_IDENTITY", "expectedPlanHash and the exact idempotencyKey are required", nil)
	}
	reason := strings.TrimSpace(request.Reason)
	if reason == "" || len(reason) > 1000 {
		return domain.TrackerDependencyGraphOperation{}, apierr.Invalid("DEPENDENCY_GRAPH_RECOVERY_REASON", "reason must contain 1-1000 characters", nil)
	}
	if request.Action != domain.TrackerDependencyGraphRecoveryConfirmNoWrites && request.Action != domain.TrackerDependencyGraphRecoveryQuarantine {
		return domain.TrackerDependencyGraphOperation{}, apierr.Invalid("DEPENDENCY_GRAPH_RECOVERY_ACTION", "action must be confirm_no_writes or quarantine", nil)
	}
	if request.Action == domain.TrackerDependencyGraphRecoveryConfirmNoWrites && !request.ConfirmNoWrites {
		return domain.TrackerDependencyGraphOperation{}, apierr.Invalid("DEPENDENCY_GRAPH_RECOVERY_CONFIRMATION", "confirmNoWrites must be true for the no-write recovery action", nil)
	}
	if request.Action == domain.TrackerDependencyGraphRecoveryQuarantine && request.ConfirmNoWrites {
		return domain.TrackerDependencyGraphOperation{}, apierr.Invalid("DEPENDENCY_GRAPH_RECOVERY_CONFIRMATION", "confirmNoWrites cannot be combined with quarantine", nil)
	}

	lock := p.projectLock(projectID)
	lock.Lock()
	defer lock.Unlock()

	operation, found, err := p.store.GetTrackerDependencyGraphOperationByID(ctx, operationID)
	if err != nil {
		return domain.TrackerDependencyGraphOperation{}, apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_READ", "Could not read dependency graph operation", err)
	}
	if !found || operation.ProjectID != projectID {
		return domain.TrackerDependencyGraphOperation{}, apierr.NotFound("DEPENDENCY_GRAPH_OPERATION_NOT_FOUND", "Unknown dependency graph operation")
	}
	if operation.PlanHash != request.ExpectedPlanHash || operation.IdempotencyKey != request.IdempotencyKey {
		return domain.TrackerDependencyGraphOperation{}, apierr.Conflict("DEPENDENCY_GRAPH_RECOVERY_IDENTITY", "Recovery identity does not match the stored operation", nil)
	}
	identity, err := p.currentIdentity(ctx)
	if err != nil {
		return domain.TrackerDependencyGraphOperation{}, err
	}
	if err := p.authorizeWrite(ctx, operation.Repository, identity); err != nil {
		return domain.TrackerDependencyGraphOperation{}, err
	}
	if operation.State == "cancelled" || operation.State == "quarantined" {
		if operation.Recovery != nil && operation.Recovery.Action == request.Action && operation.Recovery.Operator == identity && operation.Recovery.Reason == reason {
			return operation, nil
		}
		return domain.TrackerDependencyGraphOperation{}, apierr.Conflict("DEPENDENCY_GRAPH_OPERATION_TERMINAL", "Dependency graph operation already has a different terminal recovery decision", nil)
	}
	if operation.State == "published" {
		return domain.TrackerDependencyGraphOperation{}, apierr.Conflict("DEPENDENCY_GRAPH_OPERATION_PUBLISHED", "Published dependency graph operations cannot be recovered or cancelled", nil)
	}
	if operation.State != "applying" && operation.State != "needs_repair" {
		return domain.TrackerDependencyGraphOperation{}, apierr.Conflict("DEPENDENCY_GRAPH_OPERATION_STATE", "Dependency graph operation is not recoverable", nil)
	}
	if request.Action == domain.TrackerDependencyGraphRecoveryConfirmNoWrites && hasDurableSuccessfulWriteEvidence(operation) {
		return domain.TrackerDependencyGraphOperation{}, apierr.Conflict(
			"DEPENDENCY_GRAPH_RECOVERY_WRITES_CONFIRMED",
			"Durable operation evidence confirms a provider write; quarantine affected issues instead of confirming no writes",
			nil,
		)
	}

	identityCreates := attemptedIssueCreateKeys(operation)
	affectedIssues := []int{}
	unresolvedCreates := []string{}
	if request.Action == domain.TrackerDependencyGraphRecoveryQuarantine {
		affected := make(map[int]bool)
		for _, key := range identityCreates {
			if number := operation.IssueNumbers[key]; number > 0 {
				affected[number] = true
			}
		}
		addAttemptedEdgeIssues(operation, affected)
		repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: operation.Repository}
		for _, node := range operation.Plan.Nodes {
			if node.NewIssue == nil || !operation.IssueCreateAttempted[node.Key] {
				continue
			}
			matches, searchErr := p.tracker.FindDependencyIssuesByMarker(ctx, repo, domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key))
			if searchErr != nil || len(matches) == 0 {
				unresolvedCreates = append(unresolvedCreates, node.Key)
				continue
			}
			matchedNumber := false
			for _, match := range matches {
				if match.Number > 0 {
					affected[match.Number] = true
					matchedNumber = true
				}
			}
			if !matchedNumber {
				unresolvedCreates = append(unresolvedCreates, node.Key)
				continue
			}
			if len(matches) == 1 && validateCreatedIssue(matches[0], node, domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)) == nil {
				operation.IssueNumbers[node.Key] = matches[0].Number
			}
		}
		for number := range affected {
			affectedIssues = append(affectedIssues, number)
		}
		sort.Ints(affectedIssues)
		operation.QuarantinedIssueNumbers = append([]int(nil), affectedIssues...)
		sort.Strings(unresolvedCreates)
	}

	now := p.clock().UTC()
	operation.State = "cancelled"
	if request.Action == domain.TrackerDependencyGraphRecoveryQuarantine {
		operation.State = "quarantined"
		operation.LastError = "operator quarantined this incomplete publication; listed issues and attempted-create markers remain fenced"
	} else {
		operation.LastError = "operator confirmed that no provider writes occurred; operation cancelled"
	}
	operation.RepairRequired = false
	operation.UpdatedAt = now
	operation.Recovery = &domain.TrackerDependencyGraphRecoveryAudit{
		Action: request.Action, Operator: identity, Reason: reason,
		ConfirmedNoWrites:         request.Action == domain.TrackerDependencyGraphRecoveryConfirmNoWrites,
		AttemptedIssueCreateKeys:  identityCreates,
		AttemptedEdgeMutationKeys: append([]string{}, operation.EdgeMutationAttempted...),
		AffectedIssueNumbers:      append([]int{}, affectedIssues...),
		UnresolvedCreateKeys:      unresolvedCreates, At: now,
	}
	if err := p.store.TerminateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		return domain.TrackerDependencyGraphOperation{}, apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_TERMINATION", "Could not safely terminate dependency graph operation", err)
	}
	return operation, nil
}

func (p *Planner) authorizeOperationRead(ctx context.Context, operation domain.TrackerDependencyGraphOperation) error {
	identity, err := p.currentIdentity(ctx)
	if err != nil {
		return err
	}
	return p.authorizeWrite(ctx, operation.Repository, identity)
}

func attemptedIssueCreateKeys(operation domain.TrackerDependencyGraphOperation) []string {
	keys := make([]string, 0, len(operation.IssueCreateAttempted))
	for key, attempted := range operation.IssueCreateAttempted {
		if attempted {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func hasDurableSuccessfulWriteEvidence(operation domain.TrackerDependencyGraphOperation) bool {
	for _, node := range operation.Plan.Nodes {
		if node.NewIssue != nil && operation.IssueNumbers[node.Key] > 0 {
			// IssueNumbers is persisted only after a create response or unique
			// marker reconciliation confirms the newly created issue.
			return true
		}
	}

	// VerifiedMutations also records correct edges found before this operation
	// wrote them. Only the intersection with the durable attempt journal proves
	// that this operation attempted and subsequently verified an edge.
	attempted := make(map[string]struct{}, len(operation.EdgeMutationAttempted))
	for _, key := range operation.EdgeMutationAttempted {
		attempted[key] = struct{}{}
	}
	for _, key := range operation.VerifiedMutations {
		if _, wasAttempted := attempted[key]; wasAttempted {
			return true
		}
	}
	return false
}

func addAttemptedEdgeIssues(operation domain.TrackerDependencyGraphOperation, affected map[int]bool) {
	allIssueNumbers := func() {
		for _, number := range operation.IssueNumbers {
			if number > 0 {
				affected[number] = true
			}
		}
	}
	if !operation.EdgeMutationHistoryComplete || operation.EdgeMutationAttempted == nil {
		// Operations created before edge attempts were persisted have no way to
		// distinguish an untouched graph from a partially published one. Keep
		// failing closed even after a retry records new attempts, by preserving
		// the completeness bit independently from the attempt list.
		allIssueNumbers()
		return
	}
	for _, attempt := range operation.EdgeMutationAttempted {
		parts := strings.Split(attempt, ":")
		if len(parts) != 3 || parts[0] != "parent" && parts[0] != "blocked_by" {
			// Unknown historical attempt formats fail closed by quarantining the
			// full plan issue set rather than risk releasing a changed endpoint.
			allIssueNumbers()
			return
		}
		for _, key := range parts[1:] {
			if number := operation.IssueNumbers[key]; number > 0 {
				affected[number] = true
			}
		}
	}
}
