package dependencygraph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{16,128}$`)

// Apply creates or resumes the exact operation authorized by a preview. The
// durable operation record is created before any provider write and fences all
// selected issues until atomic project-root publication completes.
func (p *Planner) Apply(ctx context.Context, projectID domain.ProjectID, request domain.TrackerDependencyGraphApplyRequest) (domain.TrackerDependencyGraphOperationResult, error) {
	if request.ApprovedProjectID != projectID {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Forbidden("DEPENDENCY_GRAPH_APPROVAL_PROJECT", "Approval is bound to a different project")
	}
	if !idempotencyKeyPattern.MatchString(request.IdempotencyKey) || len(request.IdempotencyKey) > maxGraphIdempotencyKey {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Invalid("DEPENDENCY_GRAPH_IDEMPOTENCY_KEY", "idempotencyKey must contain 16-128 safe characters", nil)
	}
	if err := request.Plan.ValidateShape(); err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Invalid("DEPENDENCY_GRAPH_INVALID", err.Error(), nil)
	}
	lock := p.projectLock(projectID)
	lock.Lock()
	defer lock.Unlock()

	identity, err := p.currentIdentity(ctx)
	if err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, err
	}
	if !strings.EqualFold(identity, request.ApprovedIdentity) {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Forbidden("DEPENDENCY_GRAPH_APPROVAL_IDENTITY", "Approval identity does not match the authenticated planner")
	}
	op, exists, err := p.store.GetTrackerDependencyGraphOperationByKey(ctx, string(projectID), request.IdempotencyKey)
	if err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_READ", "Could not read dependency graph operation", err)
	}
	if exists {
		if op.ProjectID != projectID || !strings.EqualFold(op.Identity, identity) || op.PlanHash != request.ApprovedPlanHash {
			return domain.TrackerDependencyGraphOperationResult{}, apierr.Conflict("DEPENDENCY_GRAPH_IDEMPOTENCY_CONFLICT", "Idempotency key is already bound to a different approved operation", nil)
		}
		canonicalPlan, canonicalErr := canonicalPlanForRepository(request.Plan, op.Repository, op.Plan.CompletionPolicy)
		if canonicalErr != nil || !samePlan(canonicalPlan, op.Plan) {
			return domain.TrackerDependencyGraphOperationResult{}, apierr.Conflict("DEPENDENCY_GRAPH_PLAN_CONFLICT", "Retry plan does not match the stored approved operation", nil)
		}
		if err := p.authorizeWrite(ctx, op.Repository, identity); err != nil {
			return domain.TrackerDependencyGraphOperationResult{}, err
		}
		if op.State == "published" {
			return operationResult(op), nil
		}
		return p.resumeOperation(ctx, op)
	}

	validated, err := p.validatePlan(ctx, projectID, request.Plan)
	if err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, err
	}
	if !strings.EqualFold(validated.preview.Identity, identity) || request.ApprovedIdentity == "" || request.ApprovedPlanHash != validated.preview.PlanHash || !p.verifyToken(request.ApprovalToken, projectID, identity, validated.preview.PlanHash, request.IdempotencyKey) {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Conflict("DEPENDENCY_GRAPH_APPROVAL_STALE", "Preview approval is invalid, expired, or stale; preview the plan again", nil)
	}
	opID, err := randomOperationID()
	if err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_ID", "Could not create dependency graph operation", err)
	}
	if err := validateIssueCreationBodies(validated.plan, opID); err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Invalid("DEPENDENCY_GRAPH_INVALID", err.Error(), nil)
	}
	now := p.clock().UTC()
	issueNumbers := make(map[string]int, len(validated.issueNumbers))
	for key, number := range validated.issueNumbers {
		issueNumbers[key] = number
	}
	op = domain.TrackerDependencyGraphOperation{
		ID: opID, ProjectID: projectID, Repository: validated.preview.Repository, Identity: identity,
		PlanHash: validated.preview.PlanHash, IdempotencyKey: request.IdempotencyKey, State: "applying",
		Plan: validated.plan, DefaultBranchSetting: validated.defaultBranch, ExpectedBase: validated.preview.ExpectedBase,
		Preconditions: validated.preconditions, BlockerGraph: validated.blockerGraph, IssueNumbers: issueNumbers, IssueCreateAttempted: map[string]bool{},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := p.store.CreateTrackerDependencyGraphOperation(ctx, op); err != nil {
		if existing, found, lookupErr := p.store.GetTrackerDependencyGraphOperationByKey(ctx, string(projectID), request.IdempotencyKey); lookupErr == nil && found {
			if existing.PlanHash == op.PlanHash && strings.EqualFold(existing.Identity, identity) {
				return p.resumeOperation(ctx, existing)
			}
		}
		return domain.TrackerDependencyGraphOperationResult{}, apierr.Conflict("DEPENDENCY_GRAPH_OPERATION_ACTIVE", "Another dependency graph publication is active for this project", nil)
	}
	return p.resumeOperation(ctx, op)
}

func (p *Planner) resumeOperation(ctx context.Context, operation domain.TrackerDependencyGraphOperation) (domain.TrackerDependencyGraphOperationResult, error) {
	if operation.State == "published" {
		return operationResult(operation), nil
	}
	// Durable operations may have been approved by an older version that did
	// not enforce release-root reachability. Recheck before recovery writes so
	// an orphan prerequisite cannot be materialized or published on retry.
	if err := validateNewTasksReachableByParentEdges(operation.Plan.RootKey, operation.Plan.Nodes); err != nil {
		return p.persistFailure(ctx, operation, "stored plan violates release-root reachability: "+err.Error(), true)
	}
	if operation.State == "needs_repair" {
		// An explicit retry is the repair transition: keep the operation active
		// and fenced while rechecking every stored precondition and intended edge.
		operation.State = "applying"
		operation.RepairRequired = false
		operation.LastError = ""
		if err := p.saveOperation(ctx, &operation); err != nil {
			return domain.TrackerDependencyGraphOperationResult{}, err
		}
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: operation.Repository}
	if err := p.verifyExpectedBase(ctx, repo, operation); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "project or repository base could not be verified; retry apply", false)
	}
	if err := p.verifyCurrentFacts(ctx, repo, operation, false); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "GitHub graph state could not be verified; retry apply", false)
	}
	if err := p.createPlannedIssues(ctx, repo, &operation); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "GitHub issue creation could not be confirmed; retry apply", false)
	}
	if err := p.verifyCurrentFacts(ctx, repo, operation, false); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "GitHub graph state could not be rechecked before relationship writes; retry apply", false)
	}
	if err := validateMappedPlanIssueOrder(operation.Plan, operation.IssueNumbers); err != nil {
		return p.persistFailure(ctx, operation, err.Error(), true)
	}
	if err := p.addPlannedEdges(ctx, repo, &operation); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "GitHub graph publication is incomplete; retry apply", false)
	}
	if err := p.verifyCurrentFacts(ctx, repo, operation, true); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "GitHub graph verification is temporarily unavailable; retry apply", false)
	}
	if err := p.verifyExpectedBase(ctx, repo, operation); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "project or repository base could not be verified before publication; retry apply", false)
	}
	operation.GraphVerified = true
	if err := p.saveOperation(ctx, &operation); err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, err
	}
	if err := p.store.PublishTrackerDependencyGraphOperation(ctx, operation.ID, p.clock().UTC(), p.defaults); err != nil {
		if verifyErr := p.verifyExpectedBase(ctx, repo, operation); verifyErr != nil {
			var repair *repairError
			if errors.As(verifyErr, &repair) {
				return p.persistFailure(ctx, operation, repair.message, true)
			}
		}
		return p.persistFailure(ctx, operation, "verified graph could not be atomically registered; retry apply", false)
	}
	operation.State = "published"
	operation.LastError = ""
	operation.RepairRequired = false
	operation.UpdatedAt = p.clock().UTC()
	return operationResult(operation), nil
}

func (p *Planner) createPlannedIssues(ctx context.Context, repo domain.TrackerRepo, operation *domain.TrackerDependencyGraphOperation) error {
	orderedNodes, err := orderedPlanNodes(operation.Plan.Nodes)
	if err != nil {
		return &repairError{message: "approved dependency graph no longer has a valid creation order; operator repair is required"}
	}
	for _, node := range orderedNodes {
		if node.NewIssue == nil || operation.IssueNumbers[node.Key] > 0 {
			continue
		}
		marker := domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)
		if operation.IssueCreateAttempted[node.Key] {
			matches, err := p.tracker.FindDependencyIssuesByMarker(ctx, repo, marker)
			if err != nil {
				return &repairError{message: "issue creation is ambiguous; operator must locate and repair the marked issue before retry"}
			}
			if len(matches) != 1 {
				return &repairError{message: "issue creation could not be uniquely reconciled; operator must inspect GitHub before retry"}
			}
			if err := validateCreatedIssue(matches[0], node, marker); err != nil {
				return &repairError{message: "marked issue does not match the approved specification; operator repair is required"}
			}
			if err := p.recordCreatedIssue(ctx, operation, node.Key, matches[0].Number); err != nil {
				return err
			}
			continue
		}
		operation.IssueCreateAttempted[node.Key] = true
		if err := p.saveOperation(ctx, operation); err != nil {
			return err
		}
		body := dependencyGraphIssueBody(node.NewIssue.Body, marker)
		created, err := p.tracker.CreateDependencyIssue(ctx, repo, node.NewIssue.Title, body)
		if err != nil {
			matches, searchErr := p.tracker.FindDependencyIssuesByMarker(ctx, repo, marker)
			if searchErr != nil || len(matches) != 1 {
				return &repairError{message: "issue creation response was ambiguous and could not be uniquely reconciled; operator repair is required"}
			}
			created = matches[0]
		}
		if err := validateCreatedIssue(created, node, marker); err != nil {
			return &repairError{message: "GitHub did not confirm the approved new issue as open and unassigned"}
		}
		if err := p.recordCreatedIssue(ctx, operation, node.Key, created.Number); err != nil {
			return err
		}
	}
	return nil
}

func orderedPlanNodes(nodes []domain.TrackerDependencyGraphPlanNode) ([]domain.TrackerDependencyGraphPlanNode, error) {
	order, err := planCreationOrder(nodes)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]domain.TrackerDependencyGraphPlanNode, len(nodes))
	for _, node := range nodes {
		byKey[node.Key] = node
	}
	ordered := make([]domain.TrackerDependencyGraphPlanNode, 0, len(nodes))
	for _, key := range order {
		ordered = append(ordered, byKey[key])
	}
	return ordered, nil
}

func validateMappedPlanIssueOrder(plan domain.TrackerDependencyGraphPlanRequest, issueNumbers map[string]int) error {
	for _, node := range plan.Nodes {
		if issueNumbers[node.Key] <= 0 {
			return &repairError{message: "an approved issue has no mapped GitHub issue number before relationship writes; operator repair is required"}
		}
	}
	seen := make(map[int]string, len(issueNumbers))
	for key, number := range issueNumbers {
		if number <= 0 {
			return &repairError{message: "an approved issue has an invalid mapped GitHub issue number; operator repair is required"}
		}
		if other, exists := seen[number]; exists && other != key {
			return &repairError{message: "multiple approved nodes map to the same GitHub issue; operator repair is required"}
		}
		seen[number] = key
	}
	if err := validateKnownPlanIssueOrder(plan.Nodes, issueNumbers); err != nil {
		return &repairError{message: "mapped GitHub issue numbers violate increasing edge order: " + err.Error()}
	}
	return nil
}

func (p *Planner) recordCreatedIssue(ctx context.Context, operation *domain.TrackerDependencyGraphOperation, key string, number int) error {
	if number <= 0 {
		return &repairError{message: "GitHub returned an invalid created issue number; operator repair is required"}
	}
	for otherKey, otherNumber := range operation.IssueNumbers {
		if otherKey != key && otherNumber == number {
			return &repairError{message: "one GitHub issue matched multiple plan nodes; operator repair is required"}
		}
	}
	operation.IssueNumbers[key] = number
	return p.saveOperation(ctx, operation)
}

func (p *Planner) addPlannedEdges(ctx context.Context, repo domain.TrackerRepo, operation *domain.TrackerDependencyGraphOperation) error {
	orderedNodes, err := orderedPlanNodes(operation.Plan.Nodes)
	if err != nil {
		return &repairError{message: "approved dependency graph no longer has a valid relationship order; operator repair is required"}
	}
	for _, node := range orderedNodes {
		issueNumber := operation.IssueNumbers[node.Key]
		if issueNumber <= 0 {
			return &repairError{message: "an approved plan issue has no resolved GitHub issue number; operator repair is required"}
		}
		if node.ParentKey != "" {
			parentNumber := operation.IssueNumbers[node.ParentKey]
			if parentNumber <= 0 {
				return &repairError{message: "an approved parent has no resolved GitHub issue number; operator repair is required"}
			}
			parent, err := p.tracker.GetParentIssue(ctx, repo, issueNumber)
			if err != nil {
				return err
			}
			switch {
			case parent != nil && strings.EqualFold(parent.Repository, operation.Repository) && parent.Number == parentNumber:
				p.recordVerifiedMutation(operation, "parent:"+node.Key+":"+node.ParentKey)
			case parent != nil:
				return &repairError{message: "a planned issue acquired a conflicting native parent; operator repair is required"}
			default:
				childIssue, getErr := p.tracker.GetDependencyIssue(ctx, repo, issueNumber)
				if getErr != nil || childIssue.DatabaseID <= 0 {
					return fmt.Errorf("read planned child issue: %w", getErr)
				}
				writeErr := p.tracker.AddSubIssue(ctx, repo, parentNumber, childIssue.DatabaseID)
				verified, verifyErr := p.tracker.GetParentIssue(ctx, repo, issueNumber)
				if verifyErr != nil {
					if writeErr != nil {
						return writeErr
					}
					return verifyErr
				}
				if verified == nil || !strings.EqualFold(verified.Repository, operation.Repository) || verified.Number != parentNumber {
					if writeErr != nil {
						return writeErr
					}
					return &repairError{message: "GitHub did not confirm the planned native parent edge; operator repair is required"}
				}
				p.recordVerifiedMutation(operation, "parent:"+node.Key+":"+node.ParentKey)
			}
			if err := p.saveOperation(ctx, operation); err != nil {
				return err
			}
		}
		for _, prerequisiteKey := range node.PrerequisiteKeys {
			blockerNumber := operation.IssueNumbers[prerequisiteKey]
			if blockerNumber <= 0 {
				return &repairError{message: "an approved prerequisite has no resolved GitHub issue number; operator repair is required"}
			}
			blockedBy, err := p.tracker.ListNativeBlockedBy(ctx, repo, issueNumber)
			if err != nil {
				return err
			}
			if hasIssueReference(blockedBy, operation.Repository, blockerNumber) {
				p.recordVerifiedMutation(operation, "blocked_by:"+node.Key+":"+prerequisiteKey)
				if err := p.saveOperation(ctx, operation); err != nil {
					return err
				}
				continue
			}
			blocker, getErr := p.tracker.GetDependencyIssue(ctx, repo, blockerNumber)
			if getErr != nil || blocker.DatabaseID <= 0 {
				return fmt.Errorf("read planned prerequisite issue: %w", getErr)
			}
			writeErr := p.tracker.AddBlockedBy(ctx, repo, issueNumber, blocker.DatabaseID)
			verified, verifyErr := p.tracker.ListNativeBlockedBy(ctx, repo, issueNumber)
			if verifyErr != nil {
				if writeErr != nil {
					return writeErr
				}
				return verifyErr
			}
			if !hasIssueReference(verified, operation.Repository, blockerNumber) {
				if writeErr != nil {
					return writeErr
				}
				return &repairError{message: "GitHub did not confirm the planned native blocked-by edge; operator repair is required"}
			}
			p.recordVerifiedMutation(operation, "blocked_by:"+node.Key+":"+prerequisiteKey)
			if err := p.saveOperation(ctx, operation); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Planner) verifyCurrentFacts(ctx context.Context, repo domain.TrackerRepo, operation domain.TrackerDependencyGraphOperation, requirePlannedEdges bool) error {
	if err := validateSupportedOperation(operation); err != nil {
		return err
	}
	starts := make([]int, 0, len(operation.IssueNumbers))
	knownBlockers := make(map[int][]int, len(operation.IssueNumbers))
	knownParents := make(map[int]int, len(operation.IssueNumbers))
	knownChildren := make(map[int][]int, len(operation.IssueNumbers))
	for _, node := range operation.Plan.Nodes {
		number := operation.IssueNumbers[node.Key]
		if number == 0 {
			continue
		}
		if precondition, exists := operation.Preconditions[node.Key]; exists && precondition.Number == number {
			starts = append(starts, number)
		}
		issue, err := p.tracker.GetDependencyIssue(ctx, repo, number)
		if err != nil {
			return err
		}
		if issue.Number != number || issue.IsPullRequest || !strings.EqualFold(issue.State, "open") {
			return &repairError{message: "a planned issue is no longer an open issue; operator repair is required"}
		}
		if node.NewIssue != nil {
			marker := domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)
			if err := validateCreatedIssue(issue, node, marker); err != nil {
				return &repairError{message: "a created issue changed after approval; operator repair is required"}
			}
		} else {
			pre := operation.Preconditions[node.Key]
			if issue.Title != pre.Title || digestString(issue.Body) != pre.BodySHA256 || !equalStringsFold(sortedStrings(issue.Assignees), pre.Assignees) || !strings.EqualFold(issue.State, pre.State) || issue.StateReason != pre.StateReason {
				return &repairError{message: "an existing issue changed after preview; operator repair is required"}
			}
		}
		parent, err := p.tracker.GetParentIssue(ctx, repo, number)
		if err != nil {
			return err
		}
		actualParent := 0
		if parent != nil {
			if !strings.EqualFold(parent.Repository, operation.Repository) {
				return &repairError{message: "a planned issue has a foreign native parent; operator repair is required"}
			}
			actualParent = parent.Number
		}
		baselineParent := operation.Preconditions[node.Key].ParentIssue
		wantParent := baselineParent
		if node.ParentKey != "" {
			wantParent = operation.IssueNumbers[node.ParentKey]
		}
		if actualParent != baselineParent && actualParent != wantParent || requirePlannedEdges && actualParent != wantParent {
			return &repairError{message: "native parent relationships differ from the approved additive plan; operator repair is required"}
		}
		knownParents[number] = actualParent
		blocked, err := p.tracker.ListNativeBlockedBy(ctx, repo, number)
		if err != nil {
			return err
		}
		actualBlocked := referencesForRepo(blocked, operation.Repository)
		if len(actualBlocked) != len(blocked) {
			return &repairError{message: "a planned issue has a foreign native prerequisite; operator repair is required"}
		}
		knownBlockers[number] = actualBlocked
		baselineBlocked := append([]int(nil), operation.Preconditions[node.Key].BlockedBy...)
		wantBlocked := append([]int(nil), baselineBlocked...)
		plannedBlocked := make([]int, 0, len(node.PrerequisiteKeys))
		for _, prerequisite := range node.PrerequisiteKeys {
			plannedBlocked = appendUniqueNumber(plannedBlocked, operation.IssueNumbers[prerequisite])
			wantBlocked = appendUniqueNumber(wantBlocked, operation.IssueNumbers[prerequisite])
		}
		sort.Ints(wantBlocked)
		if requirePlannedEdges {
			if !equalNumbers(actualBlocked, wantBlocked) {
				return &repairError{message: "native blocked-by relationships differ from the approved additive plan; operator repair is required"}
			}
		} else if !containsAllNumbers(actualBlocked, baselineBlocked) || !containsOnlyNumbers(actualBlocked, appendUniqueNumbers(baselineBlocked, plannedBlocked)) {
			return &repairError{message: "native blocked-by relationships differ from the approved additive plan; operator repair is required"}
		}
		children, err := p.tracker.ListSubIssues(ctx, repo, number)
		if err != nil {
			return err
		}
		actualChildren := referencesForRepo(children, operation.Repository)
		if len(actualChildren) != len(children) {
			return &repairError{message: "a planned issue has a foreign native sub-issue; operator repair is required"}
		}
		knownChildren[number] = append([]int(nil), actualChildren...)
		baselineChildren := append([]int(nil), operation.Preconditions[node.Key].Children...)
		wantChildren := append([]int(nil), baselineChildren...)
		plannedChildren := make([]int, 0)
		for _, child := range operation.Plan.Nodes {
			if child.ParentKey == node.Key && operation.IssueNumbers[child.Key] > 0 {
				childNumber := operation.IssueNumbers[child.Key]
				plannedChildren = appendUniqueNumber(plannedChildren, childNumber)
				wantChildren = appendUniqueNumber(wantChildren, childNumber)
			}
		}
		sort.Ints(wantChildren)
		if requirePlannedEdges {
			if !equalNumbers(actualChildren, wantChildren) {
				return &repairError{message: "native sub-issues differ from the approved additive plan; operator repair is required"}
			}
		} else if !containsAllNumbers(actualChildren, baselineChildren) || !containsOnlyNumbers(actualChildren, appendUniqueNumbers(baselineChildren, plannedChildren)) {
			return &repairError{message: "native sub-issues differ from the approved additive plan; operator repair is required"}
		}
	}
	if operation.BlockerGraph == nil {
		return &repairError{message: "the approved prerequisite paths are unavailable; a new preview and operator repair are required"}
	}
	blockerScanKnown := make(map[int][]int, len(knownBlockers))
	for issue, blockers := range knownBlockers {
		blockerScanKnown[issue] = append([]int(nil), blockers...)
	}
	for _, node := range operation.Plan.Nodes {
		issue := operation.IssueNumbers[node.Key]
		approvedBlockers := operation.BlockerGraph[issue]
		for _, prerequisiteKey := range node.PrerequisiteKeys {
			blocker := operation.IssueNumbers[prerequisiteKey]
			if blocker > 0 && !containsNumber(approvedBlockers, blocker) {
				blockerScanKnown[issue] = withoutNumber(blockerScanKnown[issue], blocker)
			}
		}
	}
	currentBlockers, blockerErr := p.currentBlockedByGraph(ctx, repo, starts, blockerScanKnown)
	if errors.Is(blockerErr, errBlockerGraphScanLimit) || errors.Is(blockerErr, errInvalidBlockerGraphRef) {
		return &repairError{message: "current GitHub prerequisite paths could not be safely verified; operator repair is required"}
	}
	if blockerErr != nil {
		return blockerErr
	}
	approvedClosure, closureErr := approvedBlockerClosure(currentBlockers, operation)
	if closureErr != nil || !equalBlockerGraphs(approvedClosure, operation.BlockerGraph) {
		return &repairError{message: "current GitHub prerequisite paths differ from the approved preview; operator repair is required"}
	}
	subIssueStarts := make([]int, 0, len(operation.IssueNumbers))
	for _, number := range operation.IssueNumbers {
		if number > 0 {
			subIssueStarts = append(subIssueStarts, number)
		}
	}
	sort.Ints(subIssueStarts)
	currentSubIssues, subIssueErr := p.currentSubIssueGraph(ctx, repo, subIssueStarts, knownChildren, knownParents)
	if errors.Is(subIssueErr, errSubIssueScanLimit) || errors.Is(subIssueErr, errInvalidSubIssueRef) {
		return &repairError{message: "current GitHub parent paths could not be safely verified; operator repair is required"}
	}
	if subIssueErr != nil {
		return subIssueErr
	}
	observedBlockers := make(map[int][]int, len(currentBlockers)+len(knownBlockers))
	for issue, blockers := range currentBlockers {
		observedBlockers[issue] = append([]int(nil), blockers...)
	}
	for issue, blockers := range knownBlockers {
		observedBlockers[issue] = append([]int(nil), blockers...)
	}
	nodes := make(map[string]domain.TrackerDependencyGraphPlanNode, len(operation.Plan.Nodes))
	for _, node := range operation.Plan.Nodes {
		nodes[node.Key] = node
	}
	refs := make(map[string]int, len(operation.IssueNumbers))
	for key, number := range operation.IssueNumbers {
		if number > 0 {
			refs[key] = number
		}
	}
	if err := validateCurrentAndPlannedCycles(nodes, refs, currentSubIssues, currentBlockers); err != nil {
		return &repairError{message: "current GitHub parent or prerequisite paths and the approved plan contain a cycle; operator repair is required"}
	}
	if err := validateCurrentIssueOrder(currentSubIssues, observedBlockers); err != nil {
		return &repairError{message: err.Error() + "; operator repair is required"}
	}
	return nil
}

func validateSupportedOperation(operation domain.TrackerDependencyGraphOperation) error {
	existingKeys := make([]string, 0, len(operation.Preconditions))
	for _, node := range operation.Plan.Nodes {
		if node.NewIssue == nil {
			existingKeys = append(existingKeys, node.Key)
		}
	}
	if len(existingKeys) == 0 {
		return nil
	}
	if len(existingKeys) != 1 || existingKeys[0] != operation.Plan.RootKey {
		return &repairError{message: "operation contains mixed historical issues; operator repair is required"}
	}
	root := operation.Preconditions[operation.Plan.RootKey]
	if root.Number <= 0 || root.ParentIssue != 0 || len(root.Children) != 0 || len(root.BlockedBy) != 0 {
		return &repairError{message: "operation root was not isolated from historical relationships at preview; operator repair is required"}
	}
	return nil
}

func approvedBlockerClosure(current map[int][]int, operation domain.TrackerDependencyGraphOperation) (map[int][]int, error) {
	filtered := make(map[int][]int, len(current))
	for issue, blockers := range current {
		filtered[issue] = append([]int(nil), blockers...)
	}
	for _, node := range operation.Plan.Nodes {
		issue := operation.IssueNumbers[node.Key]
		if issue <= 0 {
			continue
		}
		approvedBlockers := operation.BlockerGraph[issue]
		for _, prerequisiteKey := range node.PrerequisiteKeys {
			blocker := operation.IssueNumbers[prerequisiteKey]
			if blocker <= 0 || containsNumber(approvedBlockers, blocker) {
				continue
			}
			filtered[issue] = withoutNumber(filtered[issue], blocker)
		}
	}

	roots := make([]int, 0, len(operation.Preconditions))
	for _, precondition := range operation.Preconditions {
		if precondition.Number > 0 {
			roots = append(roots, precondition.Number)
		}
	}
	sort.Ints(roots)
	closure := make(map[int][]int, len(operation.BlockerGraph))
	queue := append([]int(nil), roots...)
	for _, root := range roots {
		closure[root] = nil
	}
	for index := 0; index < len(queue); index++ {
		issue := queue[index]
		blockers, exists := filtered[issue]
		if !exists {
			return nil, fmt.Errorf("current prerequisite closure omitted issue %d", issue)
		}
		closure[issue] = append([]int(nil), blockers...)
		for _, blocker := range blockers {
			if _, seen := closure[blocker]; seen {
				continue
			}
			closure[blocker] = nil
			queue = append(queue, blocker)
		}
	}
	return closure, nil
}

func withoutNumber(values []int, number int) []int {
	filtered := make([]int, 0, len(values))
	for _, value := range values {
		if value != number {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func equalBlockerGraphs(left, right map[int][]int) bool {
	if len(left) != len(right) {
		return false
	}
	for issue, blockers := range left {
		other, exists := right[issue]
		if !exists || !equalNumbers(blockers, other) {
			return false
		}
	}
	return true
}

func (p *Planner) verifyExpectedBase(ctx context.Context, repo domain.TrackerRepo, operation domain.TrackerDependencyGraphOperation) error {
	if operation.DefaultBranchSetting == domain.DefaultBranchAuto {
		branch, err := p.tracker.DefaultBranch(ctx, repo)
		if err != nil {
			return err
		}
		if branch != operation.ExpectedBase {
			return &repairError{message: "repository default branch changed after preview; operator must preview and approve the graph again"}
		}
	}
	project, found, err := p.store.GetProject(ctx, string(operation.ProjectID))
	if err != nil {
		return err
	}
	if !found || !project.ArchivedAt.IsZero() {
		return &repairError{message: "project is unavailable or archived; operator repair is required"}
	}
	if project.Config.WithDefaults().DefaultBranch != operation.DefaultBranchSetting {
		return &repairError{message: "project default branch setting changed after preview; operator must preview and approve the graph again"}
	}
	configuredIntake := project.Config.TrackerIntake
	if !configuredIntake.Enabled || configuredIntake.Disabled {
		return &repairError{message: "project tracker intake changed after preview; operator repair is required"}
	}
	effective, _ := project.Config.EffectiveTrackerIntake(p.defaults)
	effective = effective.WithDefaults()
	repository, resolveErr := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, effective)
	if resolveErr != nil || !strings.EqualFold(repository, operation.Repository) {
		return &repairError{message: "project GitHub repository changed after preview; operator must preview and approve the graph again"}
	}
	if effective.NoPRCompletionPolicy != operation.Plan.CompletionPolicy || !strings.EqualFold(effective.Assignee, "*") && !strings.EqualFold(effective.Assignee, operation.Plan.ReleaseAssignee) {
		return &repairError{message: "project intake completion or assignee policy changed after preview; operator repair is required"}
	}
	for _, root := range effective.DependencyRoots {
		for _, number := range operation.IssueNumbers {
			if root.Issue == number {
				return &repairError{message: "a planned issue was registered as a project dependency root during apply; operator repair is required"}
			}
		}
	}
	plannedIssues := make([]int, 0, len(operation.IssueNumbers))
	knownParents := make(map[int]int, len(operation.Preconditions))
	for _, precondition := range operation.Preconditions {
		if precondition.Number > 0 {
			knownParents[precondition.Number] = precondition.ParentIssue
		}
	}
	for _, number := range operation.IssueNumbers {
		if number > 0 {
			plannedIssues = append(plannedIssues, number)
		}
	}
	overlaps, overlapErr := p.configuredRootOverlap(ctx, repo, plannedIssues, effective.DependencyRoots, nil, knownParents)
	if errors.Is(overlapErr, errSubIssueScanLimit) || errors.Is(overlapErr, errInvalidSubIssueRef) {
		return &repairError{message: "configured dependency root overlap could not be safely verified; operator repair is required"}
	}
	if overlapErr != nil {
		return overlapErr
	}
	if overlaps {
		return &repairError{message: "a configured dependency root is nested under the planned graph; operator repair is required"}
	}
	if len(effective.DependencyRoots) >= domain.MaxTrackerDependencyRoots {
		rootIssue := operation.IssueNumbers[operation.Plan.RootKey]
		alreadyRegistered := false
		for _, root := range effective.DependencyRoots {
			alreadyRegistered = alreadyRegistered || root.Issue == rootIssue
		}
		if !alreadyRegistered {
			return &repairError{message: "project already has the maximum number of dependency roots; operator repair is required"}
		}
	}
	return nil
}

func (p *Planner) currentIdentity(ctx context.Context) (string, error) {
	identity := p.operatorLogin
	if identity == "" {
		var err error
		identity, err = p.tracker.AuthenticatedLogin(ctx)
		if err != nil {
			return "", apierr.Forbidden("DEPENDENCY_GRAPH_IDENTITY", "GitHub could not verify the planner identity")
		}
	}
	if !validGitHubLogin(identity) {
		return "", apierr.Forbidden("DEPENDENCY_GRAPH_IDENTITY", "Planner identity is unavailable")
	}
	return identity, nil
}

func (p *Planner) authorizeWrite(ctx context.Context, repository, identity string) error {
	canWrite, err := p.tracker.HasRepositoryWriteAccess(ctx, domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: repository}, identity)
	if err != nil {
		return apierr.Unavailable("DEPENDENCY_GRAPH_PERMISSION_UNAVAILABLE", "Could not verify GitHub repository permissions")
	}
	if !canWrite {
		return apierr.Forbidden("DEPENDENCY_GRAPH_PERMISSION", "Planner identity needs write access to the project repository")
	}
	return nil
}

func (p *Planner) saveOperation(ctx context.Context, operation *domain.TrackerDependencyGraphOperation) error {
	operation.UpdatedAt = p.clock().UTC()
	if err := p.store.UpdateTrackerDependencyGraphOperation(ctx, *operation); err != nil {
		return apierr.InternalCause("DEPENDENCY_GRAPH_OPERATION_WRITE", "Could not save dependency graph operation progress", err)
	}
	return nil
}

func (p *Planner) persistFailure(ctx context.Context, operation domain.TrackerDependencyGraphOperation, message string, repair bool) (domain.TrackerDependencyGraphOperationResult, error) {
	operation.LastError = message
	operation.RepairRequired = repair
	if repair {
		operation.State = "needs_repair"
	}
	if err := p.saveOperation(ctx, &operation); err != nil {
		return domain.TrackerDependencyGraphOperationResult{}, err
	}
	return operationResult(operation), nil
}

func operationResult(operation domain.TrackerDependencyGraphOperation) domain.TrackerDependencyGraphOperationResult {
	issues := make(map[string]int, len(operation.IssueNumbers))
	for key, number := range operation.IssueNumbers {
		issues[key] = number
	}
	return domain.TrackerDependencyGraphOperationResult{
		OperationID: operation.ID, ProjectID: operation.ProjectID, Repository: operation.Repository,
		Identity: operation.Identity, PlanHash: operation.PlanHash, IdempotencyKey: operation.IdempotencyKey,
		State: operation.State, IssueNumbers: issues, LastError: operation.LastError,
		RepairRequired: operation.RepairRequired, UpdatedAt: operation.UpdatedAt,
	}
}

func canonicalPlanForRepository(plan domain.TrackerDependencyGraphPlanRequest, repository string, policy domain.TrackerNoPRCompletionPolicy) (domain.TrackerDependencyGraphPlanRequest, error) {
	if err := plan.ValidateShape(); err != nil {
		return plan, err
	}
	if plan.TargetRepository != "" && !strings.EqualFold(plan.TargetRepository, repository) {
		return plan, fmt.Errorf("target repository differs")
	}
	plan.TargetRepository = repository
	if plan.CompletionPolicy == "" {
		plan.CompletionPolicy = policy
	}
	for i := range plan.Nodes {
		if plan.Nodes[i].Issue != "" {
			number, err := parseIssueNumber(plan.Nodes[i].Issue, repository)
			if err != nil {
				return plan, err
			}
			plan.Nodes[i].Issue = repository + "#" + strconv.Itoa(number)
		}
		if plan.Nodes[i].NewIssue != nil {
			newIssue := *plan.Nodes[i].NewIssue
			newIssue.Title = strings.TrimSpace(newIssue.Title)
			plan.Nodes[i].NewIssue = &newIssue
		}
		sort.Strings(plan.Nodes[i].PrerequisiteKeys)
	}
	sort.Slice(plan.Nodes, func(i, j int) bool { return plan.Nodes[i].Key < plan.Nodes[j].Key })
	return plan, nil
}

func samePlan(left, right domain.TrackerDependencyGraphPlanRequest) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

func validateCreatedIssue(issue ports.GitHubDependencyIssue, node domain.TrackerDependencyGraphPlanNode, marker string) error {
	if issue.Number <= 0 || issue.DatabaseID <= 0 || issue.IsPullRequest || !strings.EqualFold(issue.State, "open") || len(issue.Assignees) != 0 || issue.Title != node.NewIssue.Title || !strings.HasSuffix(issue.Body, marker) {
		return fmt.Errorf("created issue does not match the approved new issue specification")
	}
	expected := node.NewIssue.Body
	if expected != "" {
		expected += "\n\n"
	}
	expected += marker
	if issue.Body != expected {
		return fmt.Errorf("created issue body does not match the approved specification")
	}
	return nil
}

func randomOperationID() (string, error) {
	var rawID [graphOperationIDBytes]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(rawID[:]), nil
}

func dependencyGraphIssueBody(body, marker string) string {
	if body != "" {
		body += "\n\n"
	}
	return body + marker
}

func (p *Planner) recordVerifiedMutation(operation *domain.TrackerDependencyGraphOperation, key string) {
	for _, current := range operation.VerifiedMutations {
		if current == key {
			return
		}
	}
	operation.VerifiedMutations = append(operation.VerifiedMutations, key)
	sort.Strings(operation.VerifiedMutations)
}

func hasIssueReference(values []ports.GitHubIssueReference, repository string, number int) bool {
	for _, value := range values {
		if value.Number == number && strings.EqualFold(value.Repository, repository) {
			return true
		}
	}
	return false
}

func appendUniqueNumber(values []int, number int) []int {
	if number <= 0 || containsNumber(values, number) {
		return values
	}
	return append(values, number)
}

func appendUniqueNumbers(values, additions []int) []int {
	for _, number := range additions {
		values = appendUniqueNumber(values, number)
	}
	return values
}

func containsAllNumbers(values, expected []int) bool {
	for _, number := range expected {
		if !containsNumber(values, number) {
			return false
		}
	}
	return true
}

func containsOnlyNumbers(values, allowed []int) bool {
	for _, number := range values {
		if !containsNumber(allowed, number) {
			return false
		}
	}
	return true
}

func equalNumbers(left, right []int) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]int(nil), left...)
	right = append([]int(nil), right...)
	sort.Ints(left)
	sort.Ints(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func equalStringsFold(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !strings.EqualFold(left[i], right[i]) {
			return false
		}
	}
	return true
}

type repairError struct{ message string }

func (e *repairError) Error() string { return e.message }
