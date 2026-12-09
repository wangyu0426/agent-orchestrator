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

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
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
		if op.State == "published" || op.State == "cancelled" || op.State == "quarantined" {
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
		EdgeMutationAttempted: []string{}, EdgeMutationHistoryComplete: true, VerifiedMutations: []string{},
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
		return p.persistFailure(ctx, operation, "GitHub issue state could not be verified; retry apply", false)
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
		return p.persistFailure(ctx, operation, "GitHub issue state could not be rechecked before the manifest write; retry apply", false)
	}
	if err := validateMappedPlanIssueOrder(operation.Plan, operation.IssueNumbers); err != nil {
		return p.persistFailure(ctx, operation, err.Error(), true)
	}
	if err := p.publishManifest(ctx, repo, &operation); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		if errors.Is(err, errManifestAwaitingHuman) {
			return p.persistFailure(ctx, operation, fmt.Sprintf("AO does not overwrite an existing root issue body: add the manifestBlock from this response to root #%d's body, then retry apply with the same idempotency key", operation.IssueNumbers[operation.Plan.RootKey]), false)
		}
		return p.persistFailure(ctx, operation, "root manifest publication could not be confirmed; retry apply", false)
	}
	if err := p.verifyCurrentFacts(ctx, repo, operation, true); err != nil {
		var repair *repairError
		if errors.As(err, &repair) {
			return p.persistFailure(ctx, operation, repair.message, true)
		}
		return p.persistFailure(ctx, operation, "manifest verification is temporarily unavailable; retry apply", false)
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
	for _, number := range operation.IssueNumbers {
		if number > 0 {
			plannedIssues = append(plannedIssues, number)
		}
	}
	if boundsErr := p.validateProjectedResolverBounds(ctx, repo, effective.DependencyRoots, operation.Plan, operation.IssueNumbers, plannedIssues); boundsErr != nil {
		if errors.Is(boundsErr, errResolverBounds) {
			return &repairError{message: boundsErr.Error() + "; operator repair is required"}
		}
		return boundsErr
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

func (p *Planner) recordEdgeMutationAttempt(ctx context.Context, operation *domain.TrackerDependencyGraphOperation, key string) error {
	for _, current := range operation.EdgeMutationAttempted {
		if current == key {
			return nil
		}
	}
	operation.EdgeMutationAttempted = append(operation.EdgeMutationAttempted, key)
	sort.Strings(operation.EdgeMutationAttempted)
	return p.saveOperation(ctx, operation)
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
	result := domain.TrackerDependencyGraphOperationResult{
		OperationID: operation.ID, ProjectID: operation.ProjectID, Repository: operation.Repository,
		Identity: operation.Identity, PlanHash: operation.PlanHash, IdempotencyKey: operation.IdempotencyKey,
		State: operation.State, IssueNumbers: issues, LastError: operation.LastError,
		RepairRequired: operation.RepairRequired, UpdatedAt: operation.UpdatedAt,
	}
	if operation.State == "applying" && rootIsExisting(operation) && allIssuesMapped(operation) {
		if manifest, err := buildPlanManifest(operation.Plan, operation.IssueNumbers); err == nil {
			result.ManifestBlock = manifest.Block()
		}
	}
	return result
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

// rootState classifies a root issue body relative to one operation.
type rootState int

const (
	rootUnpublished rootState = iota
	rootPublished
	rootChanged
)

// operationRootDigest is the SHA-256 of the root body the approval applies to:
// the preview-time body of an existing root, or the exact created body of a new
// root.
func operationRootDigest(operation domain.TrackerDependencyGraphOperation) string {
	for _, node := range operation.Plan.Nodes {
		if node.Key != operation.Plan.RootKey {
			continue
		}
		if node.NewIssue != nil {
			return digestString(dependencyGraphIssueBody(node.NewIssue.Body, domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)))
		}
	}
	return operation.Preconditions[operation.Plan.RootKey].BodySHA256
}

// rootIsExisting reports whether the approved root is a pre-existing issue
// (human-authored body) rather than one this operation created.
func rootIsExisting(operation domain.TrackerDependencyGraphOperation) bool {
	for _, node := range operation.Plan.Nodes {
		if node.Key == operation.Plan.RootKey {
			return node.NewIssue == nil
		}
	}
	return false
}

// classifyRootBody decides whether a root body is still the approved original,
// already carries exactly the approved manifest with its prose preserved, or has
// changed in any other way (a concurrent edit or an unexpected manifest).
func classifyRootBody(operation domain.TrackerDependencyGraphOperation, rootNumber int, body string, expected dagmanifest.Manifest) rootState {
	if rootIsExisting(operation) {
		// A human-authored root is edited only by a human, who may change prose
		// as well. The root is published once its body carries exactly the
		// approved manifest; any other manifest is a conflict, and a body that
		// does not (yet) carry a valid one is still awaiting that edit.
		manifest, err := dagmanifest.Extract(body, rootNumber)
		switch {
		case err != nil:
			return rootUnpublished
		case manifest.Hash() == expected.Hash():
			return rootPublished
		default:
			return rootChanged
		}
	}
	original := operationRootDigest(operation)
	if digestString(body) == original {
		return rootUnpublished
	}
	manifest, err := dagmanifest.Extract(body, rootNumber)
	if err != nil || manifest.Hash() != expected.Hash() {
		return rootChanged
	}
	rest, err := dagmanifest.Remove(body)
	if err != nil {
		return rootChanged
	}
	// Embed appends after the original with at most a two-newline separator.
	for _, separator := range []string{"", "\n", "\n\n"} {
		if strings.HasSuffix(rest, separator) && digestString(strings.TrimSuffix(rest, separator)) == original {
			return rootPublished
		}
	}
	return rootChanged
}

// expectedManifest returns the manifest the operation must publish.
func (p *Planner) expectedManifest(operation domain.TrackerDependencyGraphOperation) (dagmanifest.Manifest, error) {
	manifest, err := buildPlanManifest(operation.Plan, operation.IssueNumbers)
	if err != nil {
		return dagmanifest.Manifest{}, &repairError{message: "the approved manifest cannot be built from the mapped issues: " + err.Error() + "; operator repair is required"}
	}
	return manifest, nil
}

// errManifestAwaitingHuman means the approved manifest must be added to an
// existing, human-authored root body by a human. It is retryable, not a repair.
var errManifestAwaitingHuman = errors.New("root manifest awaits a human edit")

// publishManifest publishes the approved manifest. For an existing root it only
// verifies: the operator adds the manifest block (returned in the operation
// result) to the root body, because GitHub offers no conditional issue edit and
// an AO read-modify-write could silently discard a concurrent edit. For a root
// this operation created itself (body is only AO's marker text) AO writes it
// once, bracketed by read-and-compare: the body must still be the created body
// immediately before the write and the confirmed result must be the approved
// manifest with the created body intact. A write whose outcome is unknown is
// re-read; a body that matches neither state needs operator repair.
func (p *Planner) publishManifest(ctx context.Context, repo domain.TrackerRepo, operation *domain.TrackerDependencyGraphOperation) error {
	rootNumber := operation.IssueNumbers[operation.Plan.RootKey]
	if rootNumber <= 0 {
		return &repairError{message: "the approved root has no resolved GitHub issue number; operator repair is required"}
	}
	expected, err := p.expectedManifest(*operation)
	if err != nil {
		return err
	}
	const mutation = "manifest:root"
	root, err := p.tracker.GetDependencyIssue(ctx, repo, rootNumber)
	if err != nil {
		return err
	}
	switch classifyRootBody(*operation, rootNumber, root.Body, expected) {
	case rootPublished:
		p.recordVerifiedMutation(operation, mutation)
		return p.saveOperation(ctx, operation)
	case rootChanged:
		return &repairError{message: "the root issue body changed after approval; operator repair or a new preview is required"}
	}
	if rootIsExisting(*operation) {
		// GitHub has no conditional issue edit, so any AO write would be a
		// read-modify-write that could silently discard a concurrent human edit.
		// AO therefore never rewrites an existing root body: the operator adds
		// the manifest block shown in the response and retries apply.
		return errManifestAwaitingHuman
	}
	body, err := dagmanifest.Embed(root.Body, expected)
	if err != nil {
		return &repairError{message: "the manifest could not be embedded in the root body: " + err.Error()}
	}
	if len(body) > domain.MaxTrackerDependencyRootBodyBytes {
		return &repairError{message: "the root body with the manifest exceeds GitHub's body limit; operator repair is required"}
	}
	if err := p.recordEdgeMutationAttempt(ctx, operation, mutation); err != nil {
		return err
	}
	_, writeErr := p.tracker.UpdateIssueBody(ctx, repo, rootNumber, body)
	after, readErr := p.tracker.GetDependencyIssue(ctx, repo, rootNumber)
	if readErr != nil {
		if writeErr != nil {
			return writeErr
		}
		return readErr
	}
	switch classifyRootBody(*operation, rootNumber, after.Body, expected) {
	case rootPublished:
		p.recordVerifiedMutation(operation, mutation)
		return p.saveOperation(ctx, operation)
	case rootUnpublished:
		if writeErr != nil {
			return writeErr
		}
		return &repairError{message: "GitHub did not confirm the manifest write; operator repair is required"}
	default:
		return &repairError{message: "the root issue body differs from both the approved original and the approved manifest after the write; operator repair is required"}
	}
}

// verifyCurrentFacts rechecks every mapped issue and the root body against the
// approval. requirePublished additionally requires the approved manifest in the
// root body.
func (p *Planner) verifyCurrentFacts(ctx context.Context, repo domain.TrackerRepo, operation domain.TrackerDependencyGraphOperation, requirePublished bool) error {
	for _, node := range operation.Plan.Nodes {
		number := operation.IssueNumbers[node.Key]
		if number == 0 {
			continue
		}
		issue, err := p.tracker.GetDependencyIssue(ctx, repo, number)
		if err != nil {
			return err
		}
		if issue.Number != number || issue.IsPullRequest || !strings.EqualFold(issue.State, "open") {
			return &repairError{message: "a planned issue is no longer an open issue; operator repair is required"}
		}
		if node.Key == operation.Plan.RootKey {
			if node.NewIssue != nil {
				if issue.Title != node.NewIssue.Title || len(issue.Assignees) != 0 || !strings.Contains(issue.Body, domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)) {
					return &repairError{message: "a created issue changed after approval; operator repair is required"}
				}
			} else if pre := operation.Preconditions[node.Key]; issue.Title != pre.Title || !equalStringsFold(sortedStrings(issue.Assignees), pre.Assignees) || !strings.EqualFold(issue.State, pre.State) || issue.StateReason != pre.StateReason {
				return &repairError{message: "an existing issue changed after preview; operator repair is required"}
			}
			if operation.IssueNumbers[node.Key] > 0 && allIssuesMapped(operation) {
				expected, err := p.expectedManifest(operation)
				if err != nil {
					return err
				}
				state := classifyRootBody(operation, number, issue.Body, expected)
				if state == rootChanged || requirePublished && state != rootPublished {
					return &repairError{message: "the root issue body does not match the approved original or the approved manifest; operator repair is required"}
				}
			}
			continue
		}
		if node.NewIssue != nil {
			marker := domain.TrackerDependencyGraphIssueCreationMarker(operation.ID, node.Key)
			if err := validateCreatedIssue(issue, node, marker); err != nil {
				return &repairError{message: "a created issue changed after approval; operator repair is required"}
			}
			continue
		}
		return &repairError{message: "operation contains mixed historical issues; operator repair is required"}
	}
	return nil
}

func allIssuesMapped(operation domain.TrackerDependencyGraphOperation) bool {
	for _, node := range operation.Plan.Nodes {
		if operation.IssueNumbers[node.Key] <= 0 {
			return false
		}
	}
	return true
}
