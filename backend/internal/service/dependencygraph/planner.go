package dependencygraph

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	previewApprovalLifetime = 5 * time.Minute
	maxGraphIdempotencyKey  = 128
	graphOperationIDBytes   = 16
)

var (
	errSubIssueScanLimit      = errors.New("sub-issue graph scan exceeded its limit")
	errInvalidSubIssueRef     = errors.New("GitHub returned an invalid or foreign sub-issue reference")
	errBlockerGraphScanLimit  = errors.New("blocked-by graph scan exceeded its limit")
	errInvalidBlockerGraphRef = errors.New("GitHub returned an invalid or foreign blocked-by reference")
)

// PlannerStore is the durable boundary used for operation recovery and the
// atomic publication fence. GitHub remains the authoritative graph source.
type PlannerStore interface {
	Store
	CreateTrackerDependencyGraphOperation(context.Context, domain.TrackerDependencyGraphOperation) error
	GetTrackerDependencyGraphOperationByKey(context.Context, string, string) (domain.TrackerDependencyGraphOperation, bool, error)
	UpdateTrackerDependencyGraphOperation(context.Context, domain.TrackerDependencyGraphOperation) error
	PublishTrackerDependencyGraphOperation(context.Context, string, time.Time, domain.ProjectDefaults) error
}

// Planner validates a declarative DAG and safely materializes it through the
// narrow GitHub writer capability. A new process gets a new approval key, so
// previews cannot be replayed after restart.
type Planner struct {
	store         PlannerStore
	tracker       ports.GitHubDependencyGraphWriter
	defaults      domain.ProjectDefaults
	operatorLogin string
	approvalKey   []byte
	clock         func() time.Time
	lockMu        sync.Mutex
	projectLocks  map[domain.ProjectID]*sync.Mutex
}

// NewPlanner constructs a planner with process-local, short-lived approval signing.
func NewPlanner(store PlannerStore, tracker ports.GitHubDependencyGraphWriter, defaults domain.ProjectDefaults, operatorLogin string) (*Planner, error) {
	if store == nil || tracker == nil {
		return nil, fmt.Errorf("dependency graph planner requires store and GitHub write capability")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("initialize dependency graph approval key: %w", err)
	}
	return &Planner{store: store, tracker: tracker, defaults: defaults, operatorLogin: strings.TrimSpace(operatorLogin), approvalKey: key, clock: time.Now, projectLocks: make(map[domain.ProjectID]*sync.Mutex)}, nil
}

// Preview performs bounded reads only. No project configuration, GitHub issue,
// edge, or operation record is written by this method.
func (p *Planner) Preview(ctx context.Context, projectID domain.ProjectID, request domain.TrackerDependencyGraphPlanRequest) (domain.TrackerDependencyGraphPreview, error) {
	validated, err := p.validatePlan(ctx, projectID, request)
	if err != nil {
		return domain.TrackerDependencyGraphPreview{}, err
	}
	idempotencyKey, err := newPreviewIdempotencyKey()
	if err != nil {
		return domain.TrackerDependencyGraphPreview{}, apierr.InternalCause("DEPENDENCY_GRAPH_APPROVAL", "Could not create dependency graph approval", err)
	}
	expires := p.clock().UTC().Add(previewApprovalLifetime)
	claims := approvalClaims{ProjectID: string(projectID), Identity: validated.preview.Identity, PlanHash: validated.preview.PlanHash, IdempotencyKey: idempotencyKey, ExpiresAt: expires.Unix()}
	token, err := p.signClaims(claims)
	if err != nil {
		return domain.TrackerDependencyGraphPreview{}, apierr.InternalCause("DEPENDENCY_GRAPH_APPROVAL", "Could not create dependency graph approval", err)
	}
	validated.preview.ApprovalToken = token
	validated.preview.IdempotencyKey = idempotencyKey
	validated.preview.ExpiresAt = expires
	return validated.preview, nil
}

type validatedPlan struct {
	preview       domain.TrackerDependencyGraphPreview
	plan          domain.TrackerDependencyGraphPlanRequest
	preconditions map[string]domain.TrackerDependencyGraphNodePrecondition
	blockerGraph  map[int][]int
	issueNumbers  map[string]int
	defaultBranch string
}

func (p *Planner) validatePlan(ctx context.Context, projectID domain.ProjectID, request domain.TrackerDependencyGraphPlanRequest) (validatedPlan, error) {
	invalid := func(message string) (validatedPlan, error) {
		return validatedPlan{}, apierr.Invalid("DEPENDENCY_GRAPH_INVALID", message, nil)
	}
	if err := request.ValidateShape(); err != nil {
		return invalid(err.Error())
	}
	if err := validateNewTasksReachableByParentEdges(request.RootKey, request.Nodes); err != nil {
		return invalid(err.Error())
	}
	if err := validateIssueCreationBodies(request, strings.Repeat("0", graphOperationIDBytes*2)); err != nil {
		return invalid(err.Error())
	}
	encodedRequest, _ := json.Marshal(request)
	if len(encodedRequest) > domain.MaxTrackerDependencyPlanBytes {
		return invalid("dependency graph plan exceeds the request size limit")
	}
	project, found, err := p.store.GetProject(ctx, string(projectID))
	if err != nil {
		return validatedPlan{}, apierr.InternalCause("DEPENDENCY_GRAPH_PROJECT_READ", "Could not read project configuration", err)
	}
	if !found {
		return validatedPlan{}, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	if !project.ArchivedAt.IsZero() {
		return validatedPlan{}, apierr.Conflict("PROJECT_ARCHIVED", "Archived projects cannot publish dependency graphs", nil)
	}
	configured := project.Config.TrackerIntake
	if !configured.Enabled || configured.Disabled {
		return invalid("project tracker intake must be explicitly enabled before publishing dependency roots")
	}
	intake, _ := project.Config.EffectiveTrackerIntake(p.defaults)
	intake = intake.WithDefaults()
	if intake.Provider != "" && intake.Provider != domain.TrackerProviderGitHub {
		return invalid("dependency graph publication requires GitHub tracker intake")
	}
	repository, err := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, intake)
	if err != nil {
		return invalid("project has no valid GitHub repository scope")
	}
	if request.TargetRepository != "" && !strings.EqualFold(strings.TrimSpace(request.TargetRepository), repository) {
		return invalid("targetRepository must match the project's configured GitHub repository")
	}
	request.TargetRepository = repository
	if !strings.EqualFold(intake.Assignee, "*") && !strings.EqualFold(intake.Assignee, request.ReleaseAssignee) {
		return invalid("releaseAssignee must match the project's tracker intake assignee or use assignee=*")
	}
	policy := request.CompletionPolicy
	if policy == "" {
		policy = intake.NoPRCompletionPolicy
	}
	if policy != intake.NoPRCompletionPolicy {
		return invalid("completionPolicy must match the project's existing completion policy")
	}
	request.CompletionPolicy = policy
	if len(intake.DependencyRoots) >= domain.MaxTrackerDependencyRoots {
		return invalid(fmt.Sprintf("project already has the maximum of %d dependency roots", domain.MaxTrackerDependencyRoots))
	}
	for _, root := range intake.DependencyRoots {
		for _, node := range request.Nodes {
			if node.Issue == "" {
				continue
			}
			if number, parseErr := parseIssueNumber(node.Issue, repository); parseErr == nil && number == root.Issue {
				return invalid("plan includes an issue already registered as a project dependency root")
			}
		}
	}

	identity := p.operatorLogin
	if identity == "" {
		identity, err = p.tracker.AuthenticatedLogin(ctx)
		if err != nil {
			return validatedPlan{}, apierr.Forbidden("DEPENDENCY_GRAPH_IDENTITY", "GitHub could not verify the planner identity")
		}
	}
	if !validGitHubLogin(identity) {
		return invalid("planner identity is not a valid GitHub login")
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: repository}
	canWrite, err := p.tracker.HasRepositoryWriteAccess(ctx, repo, identity)
	if err != nil {
		return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_PERMISSION_UNAVAILABLE", "Could not verify GitHub repository permissions")
	}
	if !canWrite {
		return validatedPlan{}, apierr.Forbidden("DEPENDENCY_GRAPH_PERMISSION", "Planner identity needs write access to the project repository")
	}
	if err := p.tracker.ValidateAssignee(ctx, repo, request.ReleaseAssignee); err != nil {
		return invalid("releaseAssignee must be a valid GitHub account with repository access")
	}
	defaultBranchSetting := project.Config.WithDefaults().DefaultBranch
	expectedBase := defaultBranchSetting
	if expectedBase == domain.DefaultBranchAuto {
		expectedBase, err = p.tracker.DefaultBranch(ctx, repo)
		if err != nil || strings.TrimSpace(expectedBase) == "" {
			return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_BASE_UNAVAILABLE", "Could not verify the project's current default branch")
		}
	}

	refs := make(map[string]int, len(request.Nodes))
	nodeByKey := make(map[string]domain.TrackerDependencyGraphPlanNode, len(request.Nodes))
	seenIssues := make(map[int]string, len(request.Nodes))
	for _, node := range request.Nodes {
		nodeByKey[node.Key] = node
		if node.Issue == "" {
			continue
		}
		number, parseErr := parseIssueNumber(node.Issue, repository)
		if parseErr != nil {
			return invalid(fmt.Sprintf("node %q issue must identify an issue in %s", node.Key, repository))
		}
		if previous, exists := seenIssues[number]; exists {
			return invalid(fmt.Sprintf("nodes %q and %q refer to the same issue", previous, node.Key))
		}
		seenIssues[number] = node.Key
		refs[node.Key] = number
		node.Issue = repository + "#" + strconv.Itoa(number)
		nodeByKey[node.Key] = node
	}
	if err := validatePlanCycles(request, nodeByKey); err != nil {
		return invalid(err.Error())
	}
	creationOrder, err := planCreationOrder(request.Nodes)
	if err != nil {
		return invalid(err.Error())
	}
	if err := validateKnownPlanIssueOrder(request.Nodes, refs); err != nil {
		return invalid(err.Error())
	}

	preconditions := make(map[string]domain.TrackerDependencyGraphNodePrecondition, len(refs))
	for key, number := range refs {
		issue, getErr := p.tracker.GetDependencyIssue(ctx, repo, number)
		if getErr != nil {
			return validatedPlan{}, apierr.Conflict("DEPENDENCY_GRAPH_ISSUE_UNAVAILABLE", fmt.Sprintf("Could not validate issue %s#%d", repository, number), nil)
		}
		if issue.Number != number || issue.DatabaseID <= 0 || issue.IsPullRequest || !strings.EqualFold(issue.State, "open") || strings.TrimSpace(issue.Title) == "" {
			return invalid(fmt.Sprintf("node %q must reference an open issue, not a pull request", key))
		}
		parent, getErr := p.tracker.GetParentIssue(ctx, repo, number)
		if getErr != nil {
			return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_PARENT_READ", "Could not verify native GitHub parent relationships")
		}
		blocked, getErr := p.tracker.ListNativeBlockedBy(ctx, repo, number)
		if getErr != nil {
			return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_EDGE_READ", "Could not verify native GitHub prerequisite relationships")
		}
		pre := domain.TrackerDependencyGraphNodePrecondition{
			Number: number, DatabaseID: issue.DatabaseID, Title: issue.Title, BodySHA256: digestString(issue.Body),
			State: issue.State, StateReason: issue.StateReason, Assignees: sortedStrings(issue.Assignees),
			BlockedBy: referencesForRepo(blocked, repository),
		}
		if parent != nil {
			if !strings.EqualFold(parent.Repository, repository) {
				return invalid(fmt.Sprintf("node %q has a foreign native parent", key))
			}
			pre.ParentIssue = parent.Number
		}
		if len(referencesForRepo(blocked, repository)) != len(blocked) {
			return invalid(fmt.Sprintf("node %q has a foreign native prerequisite", key))
		}
		preconditions[key] = pre
	}
	for key, number := range refs {
		children, childrenErr := p.tracker.ListSubIssues(ctx, repo, number)
		if childrenErr != nil {
			return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_CHILD_READ", "Could not verify native GitHub sub-issues")
		}
		if len(referencesForRepo(children, repository)) != len(children) {
			return invalid(fmt.Sprintf("node %q has a foreign native sub-issue", key))
		}
		pre := preconditions[key]
		pre.Children = referencesForRepo(children, repository)
		preconditions[key] = pre
	}
	preconditionBytes, err := json.Marshal(preconditions)
	if err != nil || len(preconditionBytes) > domain.MaxTrackerDependencyPlanBytes {
		return invalid("current GitHub graph facts exceed the bounded plan snapshot size")
	}
	plannedIssues := make([]int, 0, len(refs))
	knownBlockers := make(map[int][]int, len(preconditions))
	for _, precondition := range preconditions {
		plannedIssues = append(plannedIssues, precondition.Number)
		knownBlockers[precondition.Number] = append([]int(nil), precondition.BlockedBy...)
	}
	sort.Ints(plannedIssues)
	knownChildren := make(map[int][]int, len(preconditions))
	knownParents := make(map[int]int, len(preconditions))
	for _, precondition := range preconditions {
		knownChildren[precondition.Number] = append([]int(nil), precondition.Children...)
		knownParents[precondition.Number] = precondition.ParentIssue
	}
	currentSubIssues, subIssueErr := p.currentSubIssueGraph(ctx, repo, plannedIssues, knownChildren, knownParents)
	if errors.Is(subIssueErr, errSubIssueScanLimit) || errors.Is(subIssueErr, errInvalidSubIssueRef) {
		return invalid("could not safely verify current GitHub parent paths: " + subIssueErr.Error())
	}
	if subIssueErr != nil {
		return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_CHILD_READ", "Could not verify current GitHub parent and child relationships")
	}
	currentBlockers, blockerErr := p.currentBlockedByGraph(ctx, repo, plannedIssues, knownBlockers)
	if errors.Is(blockerErr, errBlockerGraphScanLimit) || errors.Is(blockerErr, errInvalidBlockerGraphRef) {
		return invalid("could not safely verify current GitHub prerequisite paths: " + blockerErr.Error())
	}
	if blockerErr != nil {
		return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_EDGE_READ", "Could not verify current GitHub prerequisite paths")
	}
	blockerBytes, err := json.Marshal(currentBlockers)
	if err != nil || len(preconditionBytes)+len(blockerBytes) > domain.MaxTrackerDependencyPlanBytes {
		return invalid("current GitHub prerequisite paths exceed the bounded plan snapshot size")
	}
	if err := validateCurrentAndPlannedCycles(nodeByKey, refs, currentSubIssues, currentBlockers); err != nil {
		return invalid(err.Error())
	}
	if err := validateCurrentIssueOrder(currentSubIssues, currentBlockers); err != nil {
		return invalid(err.Error())
	}
	if err := validatePlannedRelationships(request, nodeByKey, refs, preconditions); err != nil {
		return invalid(err.Error())
	}
	if err := validateSupportedExistingNodes(request.RootKey, refs, preconditions); err != nil {
		return invalid(err.Error())
	}
	if err := validateSubIssueFanout(nodeByKey, refs, preconditions); err != nil {
		return invalid(err.Error())
	}
	overlaps, overlapErr := p.configuredRootOverlap(ctx, repo, plannedIssues, intake.DependencyRoots, knownChildren, knownParents)
	if errors.Is(overlapErr, errSubIssueScanLimit) || errors.Is(overlapErr, errInvalidSubIssueRef) {
		return invalid("could not safely verify overlap with configured project dependency roots: " + overlapErr.Error())
	}
	if overlapErr != nil {
		return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_CHILD_READ", "Could not verify configured dependency root sub-issues")
	}
	if overlaps {
		return invalid("planned graph overlaps an issue tree already configured as a project root")
	}

	normalizedNodes := make([]domain.TrackerDependencyGraphPlanNode, 0, len(request.Nodes))
	for _, node := range request.Nodes {
		canonical := nodeByKey[node.Key]
		if canonical.NewIssue != nil {
			newIssue := *canonical.NewIssue
			newIssue.Title = strings.TrimSpace(newIssue.Title)
			canonical.NewIssue = &newIssue
		}
		canonical.PrerequisiteKeys = append([]string(nil), canonical.PrerequisiteKeys...)
		sort.Strings(canonical.PrerequisiteKeys)
		normalizedNodes = append(normalizedNodes, canonical)
	}
	sort.Slice(normalizedNodes, func(i, j int) bool { return normalizedNodes[i].Key < normalizedNodes[j].Key })
	request.Nodes = normalizedNodes

	previewNodes, mutations := makePlanPreview(request, preconditions)
	digestInput := struct {
		ProjectID    domain.ProjectID
		Repository   string
		Identity     string
		Policy       domain.TrackerNoPRCompletionPolicy
		ExpectedBase string
		Plan         domain.TrackerDependencyGraphPlanRequest
		Facts        map[string]domain.TrackerDependencyGraphNodePrecondition
		SubIssues    map[int][]int
		Blockers     map[int][]int
		Roots        []domain.TrackerDependencyRoot
	}{projectID, repository, identity, policy, expectedBase, request, preconditions, currentSubIssues, currentBlockers, sortedDependencyRoots(intake.DependencyRoots)}
	canonical, err := json.Marshal(digestInput)
	if err != nil {
		return validatedPlan{}, apierr.InternalCause("DEPENDENCY_GRAPH_HASH", "Could not hash dependency graph plan", err)
	}
	planHash := digestString(string(canonical))
	snapshotBytes, _ := json.Marshal(struct {
		Facts     map[string]domain.TrackerDependencyGraphNodePrecondition
		SubIssues map[int][]int
		Blockers  map[int][]int
		Roots     []domain.TrackerDependencyRoot
	}{preconditions, currentSubIssues, currentBlockers, sortedDependencyRoots(intake.DependencyRoots)})
	preview := domain.TrackerDependencyGraphPreview{
		ProjectID: projectID, Repository: repository, Identity: identity, CompletionPolicy: policy,
		ExpectedBase: expectedBase, PlanHash: planHash, SnapshotDigest: digestString(string(snapshotBytes)),
		CreationOrder: creationOrder, Nodes: previewNodes, Mutations: mutations,
	}
	if number, ok := refs[request.RootKey]; ok {
		preview.RootIssue = number
	}
	return validatedPlan{preview: preview, plan: request, preconditions: preconditions, blockerGraph: currentBlockers, issueNumbers: refs, defaultBranch: defaultBranchSetting}, nil
}

func validateIssueCreationBodies(request domain.TrackerDependencyGraphPlanRequest, operationID string) error {
	for _, node := range request.Nodes {
		if node.NewIssue == nil {
			continue
		}
		marker := domain.TrackerDependencyGraphIssueCreationMarker(operationID, node.Key)
		body := dependencyGraphIssueBody(node.NewIssue.Body, marker)
		if len(body) > domain.MaxTrackerDependencyIssueBodyBytes {
			return fmt.Errorf("node %q newIssue.body plus its recovery marker exceeds %d bytes", node.Key, domain.MaxTrackerDependencyIssueBodyBytes)
		}
	}
	return nil
}

func parseIssueNumber(ref, repository string) (int, error) {
	value := strings.TrimSpace(ref)
	if value == "" || value != ref {
		return 0, fmt.Errorf("invalid issue reference")
	}
	if strings.HasPrefix(value, "https://") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), "github.com") || parsed.Port() != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return 0, fmt.Errorf("invalid GitHub issue URL")
		}
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) != 4 || !strings.EqualFold(parts[0]+"/"+parts[1], repository) || parts[2] != "issues" {
			return 0, fmt.Errorf("issue URL is outside project repository")
		}
		value = parts[3]
	} else if strings.HasPrefix(value, "#") {
		value = value[1:]
	} else if ownerRepo, issue, ok := strings.Cut(value, "#"); ok {
		if !strings.EqualFold(ownerRepo, repository) {
			return 0, fmt.Errorf("issue is outside project repository")
		}
		value = issue
	}
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		return 0, fmt.Errorf("invalid issue number")
	}
	return number, nil
}

func validatePlanCycles(request domain.TrackerDependencyGraphPlanRequest, nodes map[string]domain.TrackerDependencyGraphPlanNode) error {
	adj := make(map[string][]string, len(nodes))
	connected := make(map[string][]string, len(nodes))
	for key, node := range nodes {
		if node.ParentKey != "" {
			adj[node.ParentKey] = append(adj[node.ParentKey], key)
			connected[node.ParentKey] = append(connected[node.ParentKey], key)
			connected[key] = append(connected[key], node.ParentKey)
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			adj[prerequisite] = append(adj[prerequisite], key)
			connected[prerequisite] = append(connected[prerequisite], key)
			connected[key] = append(connected[key], prerequisite)
		}
	}
	state := make(map[string]uint8, len(nodes))
	var visit func(string) error
	visit = func(key string) error {
		if state[key] == 1 {
			return fmt.Errorf("dependency graph contains a cycle")
		}
		if state[key] == 2 {
			return nil
		}
		state[key] = 1
		for _, next := range adj[key] {
			if err := visit(next); err != nil {
				return err
			}
		}
		state[key] = 2
		return nil
	}
	for key := range nodes {
		if err := visit(key); err != nil {
			return err
		}
	}
	seen := map[string]bool{request.RootKey: true}
	queue := []string{request.RootKey}
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		for _, next := range connected[key] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	if len(seen) != len(nodes) {
		return fmt.Errorf("every plan node must connect to rootKey through a parent or prerequisite edge")
	}
	return nil
}

// validateNewTasksReachableByParentEdges ensures every new worker task is in
// the release root's projected sub-issue tree. Prerequisite edges can order
// tasks, but they do not make a task eligible for root-based release.
func validateNewTasksReachableByParentEdges(rootKey string, nodes []domain.TrackerDependencyGraphPlanNode) error {
	children := make(map[string][]string, len(nodes))
	for _, node := range nodes {
		if node.ParentKey != "" {
			children[node.ParentKey] = append(children[node.ParentKey], node.Key)
		}
	}

	reachable := map[string]bool{rootKey: true}
	queue := []string{rootKey}
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		for _, child := range children[key] {
			if !reachable[child] {
				reachable[child] = true
				queue = append(queue, child)
			}
		}
	}

	for _, node := range nodes {
		if node.NewIssue != nil && node.Key != rootKey && !reachable[node.Key] {
			return fmt.Errorf("new worker node %q is not reachable from rootKey through projected parent edges", node.Key)
		}
	}
	return nil
}

// planCreationOrder returns a deterministic topological order for planned
// parent -> child and prerequisite -> dependent edges. When several nodes are
// ready at once, the stable node key breaks the tie.
func planCreationOrder(nodes []domain.TrackerDependencyGraphPlanNode) ([]string, error) {
	byKey := make(map[string]domain.TrackerDependencyGraphPlanNode, len(nodes))
	indegree := make(map[string]int, len(nodes))
	children := make(map[string][]string, len(nodes))
	for _, node := range nodes {
		byKey[node.Key] = node
		indegree[node.Key] = 0
	}
	addEdge := func(source, destination string) {
		children[source] = append(children[source], destination)
		indegree[destination]++
	}
	for _, node := range nodes {
		if node.ParentKey != "" {
			addEdge(node.ParentKey, node.Key)
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			addEdge(prerequisite, node.Key)
		}
	}
	ready := make([]string, 0, len(nodes))
	for key := range byKey {
		if indegree[key] == 0 {
			ready = append(ready, key)
		}
	}
	sort.Strings(ready)
	order := make([]string, 0, len(nodes))
	for len(ready) > 0 {
		key := ready[0]
		ready = ready[1:]
		order = append(order, key)
		for _, child := range children[key] {
			indegree[child]--
			if indegree[child] == 0 {
				ready = append(ready, child)
				sort.Strings(ready)
			}
		}
	}
	if len(order) != len(nodes) {
		return nil, fmt.Errorf("dependency graph contains a cycle")
	}
	return order, nil
}

// validateKnownPlanIssueOrder rejects impossible issue-number constraints
// before Apply creates or relates any issues. New GitHub issue numbers are
// greater than all existing numbers, so a new source cannot precede an
// existing destination.
func validateKnownPlanIssueOrder(nodes []domain.TrackerDependencyGraphPlanNode, existing map[string]int) error {
	byKey := make(map[string]domain.TrackerDependencyGraphPlanNode, len(nodes))
	for _, node := range nodes {
		byKey[node.Key] = node
	}
	check := func(source, destination string) error {
		sourceNode := byKey[source]
		sourceNumber, sourceExists := existing[source]
		destinationNumber, destinationExists := existing[destination]
		if !sourceExists && sourceNode.NewIssue != nil && destinationExists {
			return fmt.Errorf("edge %q -> %q cannot increase issue numbers because a new issue cannot precede existing issue #%d", source, destination, destinationNumber)
		}
		if sourceExists && destinationExists && sourceNumber >= destinationNumber {
			return fmt.Errorf("edge %q -> %q must increase GitHub issue numbers (%d must be less than %d)", source, destination, sourceNumber, destinationNumber)
		}
		return nil
	}
	for _, node := range nodes {
		if node.ParentKey != "" {
			if err := check(node.ParentKey, node.Key); err != nil {
				return err
			}
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			if err := check(prerequisite, node.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateCurrentIssueOrder checks observed GitHub closures using AO's edge
// direction. GitHub stores blocked_by in the opposite direction, so blockers
// are the source and the blocked issue is the destination here.
func validateCurrentIssueOrder(subIssues, blockers map[int][]int) error {
	for parent, children := range subIssues {
		for _, child := range children {
			if parent >= child {
				return fmt.Errorf("current GitHub parent edge #%d -> #%d does not increase issue numbers", parent, child)
			}
		}
	}
	for issue, issueBlockers := range blockers {
		for _, blocker := range issueBlockers {
			if blocker >= issue {
				return fmt.Errorf("current GitHub prerequisite edge #%d -> #%d does not increase issue numbers", blocker, issue)
			}
		}
	}
	return nil
}

// validateSupportedExistingNodes deliberately limits this first publication
// slice to a new tree or a single isolated existing root. Historical nodes
// and their relationship closures remain under their existing owner.
func validateSupportedExistingNodes(rootKey string, existing map[string]int, facts map[string]domain.TrackerDependencyGraphNodePrecondition) error {
	if len(existing) == 0 {
		return nil
	}
	if len(existing) != 1 || existing[rootKey] <= 0 {
		return fmt.Errorf("managed publication supports only a new tree or one isolated existing root with new descendants; existing prerequisite nodes and mixed historical graphs are unsupported")
	}
	root := facts[rootKey]
	if root.ParentIssue != 0 || len(root.Children) != 0 || len(root.BlockedBy) != 0 {
		return fmt.Errorf("an existing managed root must be isolated from historical parent, child, and prerequisite relationships")
	}
	return nil
}

func (p *Planner) currentBlockedByGraph(ctx context.Context, repo domain.TrackerRepo, starts []int, known map[int][]int) (map[int][]int, error) {
	visited := make(map[int]struct{}, len(starts))
	queue := make([]int, 0, len(starts))
	for _, number := range starts {
		if number <= 0 {
			return nil, errInvalidBlockerGraphRef
		}
		if _, exists := visited[number]; exists {
			continue
		}
		visited[number] = struct{}{}
		queue = append(queue, number)
	}
	if len(visited) > domain.MaxTrackerDependencyPlanNodes {
		return nil, errBlockerGraphScanLimit
	}

	graph := make(map[int][]int, len(visited))
	edgeCount := 0
	for index := 0; index < len(queue); index++ {
		issue := queue[index]
		blockers, cached := known[issue]
		if !cached {
			references, err := p.tracker.ListNativeBlockedBy(ctx, repo, issue)
			if err != nil {
				return nil, err
			}
			blockers = make([]int, 0, len(references))
			for _, reference := range references {
				if reference.Number <= 0 || !strings.EqualFold(reference.Repository, repo.Native) {
					return nil, errInvalidBlockerGraphRef
				}
				blockers = append(blockers, reference.Number)
			}
		}

		unique := make([]int, 0, len(blockers))
		seenBlockers := make(map[int]struct{}, len(blockers))
		for _, blocker := range blockers {
			if blocker <= 0 {
				return nil, errInvalidBlockerGraphRef
			}
			if _, exists := seenBlockers[blocker]; exists {
				continue
			}
			seenBlockers[blocker] = struct{}{}
			unique = append(unique, blocker)
			edgeCount++
			if edgeCount > domain.MaxTrackerDependencyPlanEdges {
				return nil, errBlockerGraphScanLimit
			}
			if _, exists := visited[blocker]; exists {
				continue
			}
			if len(visited) >= domain.MaxTrackerDependencyPlanNodes {
				return nil, errBlockerGraphScanLimit
			}
			visited[blocker] = struct{}{}
			queue = append(queue, blocker)
		}
		sort.Ints(unique)
		graph[issue] = unique
	}
	return graph, nil
}

// currentSubIssueGraph follows descendants and each planned issue's ancestor
// chain. The traversal is bounded so Preview and Apply fail closed instead of
// approving a cycle whose current GitHub path could not be fully inspected.
func (p *Planner) currentSubIssueGraph(ctx context.Context, repo domain.TrackerRepo, starts []int, knownChildren map[int][]int, knownParents map[int]int) (map[int][]int, error) {
	graph := make(map[int][]int)
	visited := make(map[int]struct{})
	descendQueue := make([]int, 0, len(starts))
	seenEdges := make(map[[2]int]struct{})
	edgeCount := 0
	addVertex := func(number int, descend bool) error {
		if number <= 0 {
			return errInvalidSubIssueRef
		}
		if _, exists := visited[number]; exists {
			return nil
		}
		if len(visited) >= domain.MaxTrackerDependencyPlanNodes {
			return errSubIssueScanLimit
		}
		visited[number] = struct{}{}
		graph[number] = nil
		if descend {
			descendQueue = append(descendQueue, number)
		}
		return nil
	}
	addEdge := func(parent, child int, descend bool) error {
		if err := addVertex(parent, false); err != nil {
			return err
		}
		if err := addVertex(child, descend); err != nil {
			return err
		}
		edge := [2]int{parent, child}
		if _, exists := seenEdges[edge]; exists {
			return nil
		}
		if edgeCount >= domain.MaxTrackerDependencyPlanEdges {
			return errSubIssueScanLimit
		}
		seenEdges[edge] = struct{}{}
		edgeCount++
		graph[parent] = append(graph[parent], child)
		return nil
	}
	for _, number := range starts {
		if err := addVertex(number, true); err != nil {
			return nil, err
		}
	}
	for index := 0; index < len(descendQueue); index++ {
		parent := descendQueue[index]
		children, cached := knownChildren[parent]
		if !cached {
			references, err := p.tracker.ListSubIssues(ctx, repo, parent)
			if err != nil {
				return nil, err
			}
			children = make([]int, 0, len(references))
			for _, reference := range references {
				if reference.Number <= 0 || !strings.EqualFold(reference.Repository, repo.Native) {
					return nil, errInvalidSubIssueRef
				}
				children = append(children, reference.Number)
			}
		}
		children = append([]int(nil), children...)
		sort.Ints(children)
		unique := children[:0]
		for _, child := range children {
			if len(unique) > 0 && unique[len(unique)-1] == child {
				continue
			}
			unique = append(unique, child)
			if err := addEdge(parent, child, true); err != nil {
				return nil, err
			}
		}
	}
	parentWalkDone := make(map[int]struct{})
	for _, start := range starts {
		issue := start
		path := make(map[int]struct{})
		for {
			if _, exists := path[issue]; exists {
				return nil, errInvalidSubIssueRef
			}
			if _, complete := parentWalkDone[issue]; complete {
				break
			}
			path[issue] = struct{}{}
			parent, cached := knownParents[issue]
			if !cached {
				reference, err := p.tracker.GetParentIssue(ctx, repo, issue)
				if err != nil {
					return nil, err
				}
				if reference != nil {
					if reference.Number <= 0 || !strings.EqualFold(reference.Repository, repo.Native) {
						return nil, errInvalidSubIssueRef
					}
					parent = reference.Number
				}
			}
			if parent == 0 {
				break
			}
			if err := addEdge(parent, issue, false); err != nil {
				return nil, err
			}
			issue = parent
		}
		for issue := range path {
			parentWalkDone[issue] = struct{}{}
		}
	}
	for parent := range graph {
		sort.Ints(graph[parent])
	}
	return graph, nil
}

func validateCurrentAndPlannedCycles(nodes map[string]domain.TrackerDependencyGraphPlanNode, refs map[string]int, currentSubIssues, currentBlockers map[int][]int) error {
	keys := make([]string, 0, len(nodes))
	for key := range nodes {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	graphNode := make(map[string]int, len(nodes))
	nextSynthetic := -1
	for _, key := range keys {
		if number := refs[key]; number > 0 {
			graphNode[key] = number
			continue
		}
		graphNode[key] = nextSynthetic
		nextSynthetic--
	}
	adj := make(map[int][]int, len(nodes)+len(currentBlockers))
	for _, key := range keys {
		node := nodes[key]
		if node.ParentKey != "" {
			adj[graphNode[node.ParentKey]] = append(adj[graphNode[node.ParentKey]], graphNode[key])
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			adj[graphNode[prerequisite]] = append(adj[graphNode[prerequisite]], graphNode[key])
		}
	}
	for parent, children := range currentSubIssues {
		adj[parent] = append(adj[parent], children...)
	}
	for issue, blockers := range currentBlockers {
		for _, blocker := range blockers {
			adj[blocker] = append(adj[blocker], issue)
		}
	}

	vertices := make(map[int]struct{}, len(nodes)+len(currentBlockers))
	for _, issue := range graphNode {
		vertices[issue] = struct{}{}
	}
	for issue, next := range adj {
		vertices[issue] = struct{}{}
		for _, neighbor := range next {
			vertices[neighbor] = struct{}{}
		}
	}
	ordered := make([]int, 0, len(vertices))
	for issue := range vertices {
		ordered = append(ordered, issue)
	}
	sort.Ints(ordered)
	state := make(map[int]uint8, len(ordered))
	var visit func(int) error
	visit = func(issue int) error {
		if state[issue] == 1 {
			return fmt.Errorf("current GitHub relationships combined with the plan contain a cycle")
		}
		if state[issue] == 2 {
			return nil
		}
		state[issue] = 1
		for _, next := range adj[issue] {
			if err := visit(next); err != nil {
				return err
			}
		}
		state[issue] = 2
		return nil
	}
	for _, issue := range ordered {
		if err := visit(issue); err != nil {
			return err
		}
	}
	return nil
}

func validatePlannedRelationships(request domain.TrackerDependencyGraphPlanRequest, nodes map[string]domain.TrackerDependencyGraphPlanNode, refs map[string]int, facts map[string]domain.TrackerDependencyGraphNodePrecondition) error {
	for key, node := range nodes {
		if node.ParentKey != "" {
			if pre, exists := facts[key]; exists && pre.ParentIssue > 0 && pre.ParentIssue != refs[node.ParentKey] {
				return fmt.Errorf("node %q already has a different native parent; parent replacement is forbidden", key)
			}
			if parentFacts, exists := facts[node.ParentKey]; exists {
				childFacts, childExists := facts[key]
				childListed := containsNumber(parentFacts.Children, refs[key])
				childParentMatches := childExists && childFacts.ParentIssue == refs[node.ParentKey]
				if childListed != childParentMatches {
					return fmt.Errorf("node %q has inconsistent native parent and child relationships", key)
				}
			}
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			if pre, exists := facts[key]; exists && containsNumber(pre.BlockedBy, refs[prerequisite]) {
				continue
			}
		}
	}
	if root := nodes[request.RootKey]; root.ParentKey != "" {
		return fmt.Errorf("root must not have a parent")
	}
	if pre, exists := facts[request.RootKey]; exists && pre.ParentIssue != 0 {
		return fmt.Errorf("root issue already has a native parent; it cannot be moved to a project root")
	}
	return nil
}

func validateSubIssueFanout(nodes map[string]domain.TrackerDependencyGraphPlanNode, refs map[string]int, facts map[string]domain.TrackerDependencyGraphNodePrecondition) error {
	plannedAdditions := make(map[string]int)
	for _, node := range nodes {
		if node.ParentKey == "" {
			continue
		}
		childNumber := refs[node.Key]
		if parentFacts, exists := facts[node.ParentKey]; exists && childNumber > 0 && containsNumber(parentFacts.Children, childNumber) {
			continue
		}
		plannedAdditions[node.ParentKey]++
	}

	parents := make([]string, 0, len(plannedAdditions))
	for parent := range plannedAdditions {
		parents = append(parents, parent)
	}
	sort.Strings(parents)
	for _, parent := range parents {
		currentChildren := len(facts[parent].Children)
		total := currentChildren + plannedAdditions[parent]
		if total > domain.MaxTrackerDependencySubIssuesPerParent {
			return fmt.Errorf("parent node %q would have %d sub-issues; GitHub allows at most %d", parent, total, domain.MaxTrackerDependencySubIssuesPerParent)
		}
	}
	return nil
}

func (p *Planner) configuredRootOverlap(ctx context.Context, repo domain.TrackerRepo, plannedIssues []int, roots []domain.TrackerDependencyRoot, knownChildren map[int][]int, knownParents map[int]int) (bool, error) {
	if len(roots) == 0 || len(plannedIssues) == 0 {
		return false, nil
	}
	configured := make(map[int]struct{}, len(roots))
	for _, root := range roots {
		if root.Issue <= 0 {
			return false, errInvalidSubIssueRef
		}
		configured[root.Issue] = struct{}{}
	}
	visited := make(map[int]struct{}, len(plannedIssues))
	queue := make([]int, 0, len(plannedIssues))
	for _, number := range plannedIssues {
		if number <= 0 {
			return false, errInvalidSubIssueRef
		}
		if _, exists := visited[number]; exists {
			continue
		}
		visited[number] = struct{}{}
		queue = append(queue, number)
		if _, overlaps := configured[number]; overlaps {
			return true, nil
		}
	}
	if len(visited) > domain.MaxTrackerDependencyPlanNodes {
		return false, errSubIssueScanLimit
	}
	for index := 0; index < len(queue); index++ {
		parent := queue[index]
		children, cached := knownChildren[parent]
		if !cached {
			references, err := p.tracker.ListSubIssues(ctx, repo, parent)
			if err != nil {
				return false, err
			}
			children = make([]int, 0, len(references))
			for _, reference := range references {
				if reference.Number <= 0 || !strings.EqualFold(reference.Repository, repo.Native) {
					return false, errInvalidSubIssueRef
				}
				children = append(children, reference.Number)
			}
		}
		for _, child := range children {
			if child <= 0 {
				return false, errInvalidSubIssueRef
			}
			if _, overlaps := configured[child]; overlaps {
				return true, nil
			}
			if _, exists := visited[child]; exists {
				continue
			}
			if len(visited) >= domain.MaxTrackerDependencyPlanNodes {
				return false, errSubIssueScanLimit
			}
			visited[child] = struct{}{}
			queue = append(queue, child)
		}
	}

	parentWalkDone := make(map[int]struct{})
	for _, number := range plannedIssues {
		issue := number
		path := make(map[int]struct{})
		chain := make([]int, 0)
		for {
			if _, overlaps := configured[issue]; overlaps {
				return true, nil
			}
			if _, cycle := path[issue]; cycle {
				return false, errInvalidSubIssueRef
			}
			if _, complete := parentWalkDone[issue]; complete {
				break
			}
			path[issue] = struct{}{}
			chain = append(chain, issue)

			parent, cached := knownParents[issue]
			if !cached {
				reference, err := p.tracker.GetParentIssue(ctx, repo, issue)
				if err != nil {
					return false, err
				}
				if reference != nil {
					if reference.Number <= 0 || !strings.EqualFold(reference.Repository, repo.Native) {
						return false, errInvalidSubIssueRef
					}
					parent = reference.Number
				}
			}
			if parent == 0 {
				break
			}
			if _, overlaps := configured[parent]; overlaps {
				return true, nil
			}
			if _, exists := visited[parent]; !exists {
				if len(visited) >= domain.MaxTrackerDependencyPlanNodes {
					return false, errSubIssueScanLimit
				}
				visited[parent] = struct{}{}
			}
			issue = parent
		}
		for _, issue := range chain {
			parentWalkDone[issue] = struct{}{}
		}
	}
	return false, nil
}

func makePlanPreview(request domain.TrackerDependencyGraphPlanRequest, facts map[string]domain.TrackerDependencyGraphNodePrecondition) ([]domain.TrackerDependencyGraphPlanPreviewNode, []domain.TrackerDependencyGraphPlannedMutation) {
	nodes := append([]domain.TrackerDependencyGraphPlanNode(nil), request.Nodes...)
	byKey := make(map[string]domain.TrackerDependencyGraphPlanNode, len(nodes))
	for _, node := range nodes {
		byKey[node.Key] = node
	}
	preview := make([]domain.TrackerDependencyGraphPlanPreviewNode, 0, len(nodes))
	mutations := make([]domain.TrackerDependencyGraphPlannedMutation, 0, len(nodes)*2)
	for _, node := range nodes {
		item := domain.TrackerDependencyGraphPlanPreviewNode{Key: node.Key, WillCreate: node.NewIssue != nil, PlannedParentKey: node.ParentKey, PlannedBlockedBy: append([]string(nil), node.PrerequisiteKeys...)}
		sort.Strings(item.PlannedBlockedBy)
		if node.NewIssue != nil {
			item.Title = node.NewIssue.Title
			mutations = append(mutations, domain.TrackerDependencyGraphPlannedMutation{Kind: "create_issue", NodeKey: node.Key})
		} else {
			pre := facts[node.Key]
			item.IssueNumber, item.Title, item.State = pre.Number, pre.Title, pre.State
			item.Assignees = append([]string(nil), pre.Assignees...)
			item.ExistingParent = pre.ParentIssue
			item.ExistingBlockedBy = append([]int(nil), pre.BlockedBy...)
		}
		if node.ParentKey != "" {
			mutations = append(mutations, domain.TrackerDependencyGraphPlannedMutation{Kind: "add_parent", NodeKey: node.Key, RelatedNodeKey: node.ParentKey})
		}
		for _, prerequisite := range item.PlannedBlockedBy {
			mutations = append(mutations, domain.TrackerDependencyGraphPlannedMutation{Kind: "add_blocked_by", NodeKey: node.Key, RelatedNodeKey: prerequisite})
		}
		preview = append(preview, item)
	}
	mutations = append(mutations, domain.TrackerDependencyGraphPlannedMutation{Kind: "register_root", NodeKey: request.RootKey})
	_ = byKey
	return preview, mutations
}

func referencesForRepo(refs []ports.GitHubIssueReference, repository string) []int {
	values := make([]int, 0, len(refs))
	for _, ref := range refs {
		if strings.EqualFold(ref.Repository, repository) && ref.Number > 0 {
			values = append(values, ref.Number)
		}
	}
	sort.Ints(values)
	return values
}

func containsNumber(values []int, number int) bool {
	for _, value := range values {
		if value == number {
			return true
		}
	}
	return false
}

func sortedStrings(values []string) []string {
	result := append([]string(nil), values...)
	sort.Slice(result, func(i, j int) bool { return strings.ToLower(result[i]) < strings.ToLower(result[j]) })
	return result
}

func sortedDependencyRoots(values []domain.TrackerDependencyRoot) []domain.TrackerDependencyRoot {
	result := append([]domain.TrackerDependencyRoot(nil), values...)
	sort.Slice(result, func(i, j int) bool {
		if result[i].Issue == result[j].Issue {
			return strings.ToLower(result[i].ReleaseAssignee) < strings.ToLower(result[j].ReleaseAssignee)
		}
		return result[i].Issue < result[j].Issue
	})
	return result
}

func digestString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validGitHubLogin(value string) bool {
	if value == "" || len(value) > 39 || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return false
	}
	return true
}

type approvalClaims struct {
	ProjectID      string `json:"projectId"`
	Identity       string `json:"identity"`
	PlanHash       string `json:"planHash"`
	IdempotencyKey string `json:"idempotencyKey"`
	ExpiresAt      int64  `json:"expiresAt"`
}

func newPreviewIdempotencyKey() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return "dag-" + hex.EncodeToString(bytes[:]), nil
}

func (p *Planner) signClaims(claims approvalClaims) (string, error) {
	data, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, p.approvalKey)
	_, _ = mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (p *Planner) verifyToken(token string, projectID domain.ProjectID, identity, planHash, idempotencyKey string) bool {
	encoded, signature, ok := strings.Cut(token, ".")
	if !ok || len(token) > 2048 {
		return false
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	provided, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, p.approvalKey)
	_, _ = mac.Write(data)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return false
	}
	var claims approvalClaims
	if json.Unmarshal(data, &claims) != nil {
		return false
	}
	return claims.ProjectID == string(projectID) && strings.EqualFold(claims.Identity, identity) && claims.PlanHash == planHash && claims.IdempotencyKey == idempotencyKey && claims.ExpiresAt >= p.clock().UTC().Unix()
}

func normalizePlanIssueReferences(plan domain.TrackerDependencyGraphPlanRequest) domain.TrackerDependencyGraphPlanRequest {
	for i := range plan.Nodes {
		if plan.Nodes[i].NewIssue != nil {
			plan.Nodes[i].NewIssue.Title = strings.TrimSpace(plan.Nodes[i].NewIssue.Title)
		}
		sort.Strings(plan.Nodes[i].PrerequisiteKeys)
	}
	sort.Slice(plan.Nodes, func(i, j int) bool { return plan.Nodes[i].Key < plan.Nodes[j].Key })
	return plan
}

func (p *Planner) projectLock(projectID domain.ProjectID) *sync.Mutex {
	p.lockMu.Lock()
	defer p.lockMu.Unlock()
	lock := p.projectLocks[projectID]
	if lock == nil {
		lock = &sync.Mutex{}
		p.projectLocks[projectID] = lock
	}
	return lock
}

var _ = normalizePlanIssueReferences
