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

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	previewApprovalLifetime = 5 * time.Minute
	maxGraphIdempotencyKey  = 128
	graphOperationIDBytes   = 16
)

// PlannerStore is the durable boundary used for operation recovery and the
// atomic publication fence. The root issue body's ao-dag manifest is the
// authoritative graph; native GitHub relationships are never read or written.
type PlannerStore interface {
	Store
	CreateTrackerDependencyGraphOperation(context.Context, domain.TrackerDependencyGraphOperation) error
	GetTrackerDependencyGraphOperationByKey(context.Context, string, string) (domain.TrackerDependencyGraphOperation, bool, error)
	GetTrackerDependencyGraphOperationByID(context.Context, string) (domain.TrackerDependencyGraphOperation, bool, error)
	UpdateTrackerDependencyGraphOperation(context.Context, domain.TrackerDependencyGraphOperation) error
	TerminateTrackerDependencyGraphOperation(context.Context, domain.TrackerDependencyGraphOperation) error
	PublishTrackerDependencyGraphOperation(context.Context, string, time.Time, domain.ProjectDefaults) error
	// ApproveTrackerDependencyRootManifest atomically changes one configured
	// root's approved manifest revision from previous to next, failing with
	// ErrManifestApprovalStale if the stored revision is not previous.
	ApproveTrackerDependencyRootManifest(ctx context.Context, projectID domain.ProjectID, root int, previous, next string) error
	// RegisterTrackerDependencyRootManifest atomically registers a new root or
	// updates an existing root's approved manifest revision using CAS on
	// previous (nil for a first registration or unapproved root).
	RegisterTrackerDependencyRootManifest(ctx context.Context, projectID domain.ProjectID, root int, previous *string, next string, defaults domain.ProjectDefaults) (changed bool, releaseAssignee string, err error)
	// RemoveTrackerDependencyRoot atomically removes a configured dependency root
	// and clears its approved manifest hash without touching member sessions.
	RemoveTrackerDependencyRoot(ctx context.Context, projectID domain.ProjectID, root int) (removed bool, previousApprovedHash string, remainingRoots int, err error)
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
	rescanTrigger func() bool
	lockMu        sync.Mutex
	projectLocks  map[domain.ProjectID]*sync.Mutex
}

// SetRescanTrigger installs an optional non-blocking callback invoked after a
// root registration changes an approved manifest hash.
func (p *Planner) SetRescanTrigger(fn func() bool) {
	p.lockMu.Lock()
	defer p.lockMu.Unlock()
	p.rescanTrigger = fn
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

	if err := validateFlatManifestPlan(request); err != nil {
		return invalid(err.Error())
	}
	if err := validateSupportedExistingNodes(request.RootKey, refs); err != nil {
		return invalid(err.Error())
	}
	preconditions := make(map[string]domain.TrackerDependencyGraphNodePrecondition, len(refs))
	rootBody := ""
	for key, number := range refs {
		issue, getErr := p.tracker.GetDependencyIssue(ctx, repo, number)
		if getErr != nil {
			return validatedPlan{}, apierr.Conflict("DEPENDENCY_GRAPH_ISSUE_UNAVAILABLE", fmt.Sprintf("Could not validate issue %s#%d", repository, number), nil)
		}
		if issue.Number != number || issue.DatabaseID <= 0 || issue.IsPullRequest || !strings.EqualFold(issue.State, "open") || strings.TrimSpace(issue.Title) == "" {
			return invalid(fmt.Sprintf("node %q must reference an open issue, not a pull request", key))
		}
		preconditions[key] = domain.TrackerDependencyGraphNodePrecondition{
			Number: number, DatabaseID: issue.DatabaseID, Title: issue.Title, BodySHA256: digestString(issue.Body),
			State: issue.State, StateReason: issue.StateReason, Assignees: sortedStrings(issue.Assignees),
			BlockedBy: []int{}, Children: []int{},
		}
		if key == request.RootKey {
			rootBody = issue.Body
			if _, extractErr := dagmanifest.Extract(issue.Body, number); !errors.Is(extractErr, dagmanifest.ErrNoManifest) {
				return invalid("the root issue body already contains an ao-dag manifest; this publication creates the initial manifest only, and editing an existing manifest is unsupported")
			}
		}
	}
	preconditionBytes, err := json.Marshal(preconditions)
	if err != nil || len(preconditionBytes) > domain.MaxTrackerDependencyPlanBytes {
		return invalid("current GitHub issue facts exceed the bounded plan snapshot size")
	}
	if rootNode := nodeByKey[request.RootKey]; rootNode.NewIssue != nil {
		rootBody = dependencyGraphIssueBody(rootNode.NewIssue.Body, domain.TrackerDependencyGraphIssueCreationMarker(strings.Repeat("0", graphOperationIDBytes*2), request.RootKey))
	}
	if err := validateProjectedManifestBody(request, refs, rootBody); err != nil {
		return invalid(err.Error())
	}
	plannedIssues := make([]int, 0, len(refs))
	for _, number := range refs {
		plannedIssues = append(plannedIssues, number)
	}
	sort.Ints(plannedIssues)
	if boundsErr := p.validateProjectedResolverBounds(ctx, repo, intake.DependencyRoots, request, refs, plannedIssues); boundsErr != nil {
		if errors.Is(boundsErr, errResolverBounds) {
			return invalid(boundsErr.Error())
		}
		return validatedPlan{}, apierr.Unavailable("DEPENDENCY_GRAPH_RESOLVER_GRAPH_UNAVAILABLE", "Could not verify configured dependency root manifests")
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
		Roots        []domain.TrackerDependencyRoot
	}{projectID, repository, identity, policy, expectedBase, request, preconditions, sortedDependencyRoots(intake.DependencyRoots)}
	canonical, err := json.Marshal(digestInput)
	if err != nil {
		return validatedPlan{}, apierr.InternalCause("DEPENDENCY_GRAPH_HASH", "Could not hash dependency graph plan", err)
	}
	planHash := digestString(string(canonical))
	snapshotBytes, _ := json.Marshal(struct {
		Facts map[string]domain.TrackerDependencyGraphNodePrecondition
		Roots []domain.TrackerDependencyRoot
	}{preconditions, sortedDependencyRoots(intake.DependencyRoots)})
	preview := domain.TrackerDependencyGraphPreview{
		ProjectID: projectID, Repository: repository, Identity: identity, CompletionPolicy: policy,
		ExpectedBase: expectedBase, PlanHash: planHash, SnapshotDigest: digestString(string(snapshotBytes)),
		CreationOrder: creationOrder, Nodes: previewNodes, Mutations: mutations,
	}
	if number, ok := refs[request.RootKey]; ok {
		preview.RootIssue = number
	}
	preview.Manifest = domain.TrackerDependencyGraphManifestPreview{Schema: dagmanifest.SchemaV1, RootBodySha256: digestString(rootBody), Members: len(request.Nodes) - 1, Edges: planPrerequisiteEdges(request)}
	return validatedPlan{preview: preview, plan: request, preconditions: preconditions, blockerGraph: map[int][]int{}, issueNumbers: refs, defaultBranch: defaultBranchSetting}, nil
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

func makePlanPreview(request domain.TrackerDependencyGraphPlanRequest, facts map[string]domain.TrackerDependencyGraphNodePrecondition) ([]domain.TrackerDependencyGraphPlanPreviewNode, []domain.TrackerDependencyGraphPlannedMutation) {
	nodes := append([]domain.TrackerDependencyGraphPlanNode(nil), request.Nodes...)
	preview := make([]domain.TrackerDependencyGraphPlanPreviewNode, 0, len(nodes))
	mutations := make([]domain.TrackerDependencyGraphPlannedMutation, 0, len(nodes)+2)
	for _, node := range nodes {
		item := domain.TrackerDependencyGraphPlanPreviewNode{Key: node.Key, WillCreate: node.NewIssue != nil, PlannedParentKey: node.ParentKey, PlannedBlockedBy: append([]string(nil), node.PrerequisiteKeys...), ExistingBlockedBy: []int{}}
		sort.Strings(item.PlannedBlockedBy)
		if node.NewIssue != nil {
			item.Title = node.NewIssue.Title
			mutations = append(mutations, domain.TrackerDependencyGraphPlannedMutation{Kind: "create_issue", NodeKey: node.Key})
		} else {
			pre := facts[node.Key]
			item.IssueNumber, item.Title, item.State = pre.Number, pre.Title, pre.State
			item.Assignees = append([]string(nil), pre.Assignees...)
		}
		preview = append(preview, item)
	}
	// One coherent root-body update publishes every membership and prerequisite
	// edge; there are no per-edge provider writes.
	mutations = append(mutations,
		domain.TrackerDependencyGraphPlannedMutation{Kind: "publish_manifest", NodeKey: request.RootKey},
		domain.TrackerDependencyGraphPlannedMutation{Kind: "register_root", NodeKey: request.RootKey},
	)
	return preview, mutations
}

// validateFlatManifestPlan enforces the ao-dag/v1 shape: membership is flat, so
// every non-root node's parent is the root. A nested tree is rejected rather
// than silently flattened, and the root cannot be a prerequisite.
func validateFlatManifestPlan(request domain.TrackerDependencyGraphPlanRequest) error {
	for _, node := range request.Nodes {
		if node.Key == request.RootKey {
			continue
		}
		if node.ParentKey != request.RootKey {
			return fmt.Errorf("node %q must have the root as its parent: ao-dag/v1 membership is flat and nested sub-issue trees are unsupported", node.Key)
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			if prerequisite == request.RootKey {
				return fmt.Errorf("node %q cannot depend on the root issue", node.Key)
			}
		}
	}
	for _, node := range request.Nodes {
		if node.Key == request.RootKey && len(node.PrerequisiteKeys) != 0 {
			return fmt.Errorf("the root node cannot have prerequisites")
		}
	}
	return nil
}

// validateSupportedExistingNodes limits this publication to a new tree or one
// existing root with new descendants; historical member issues stay under
// their existing owner.
func validateSupportedExistingNodes(rootKey string, existing map[string]int) error {
	if len(existing) == 0 {
		return nil
	}
	if len(existing) != 1 || existing[rootKey] <= 0 {
		return fmt.Errorf("managed publication supports only a new tree or one existing root with new descendants; existing member or prerequisite issues are unsupported")
	}
	return nil
}

func planPrerequisiteEdges(request domain.TrackerDependencyGraphPlanRequest) int {
	edges := 0
	for _, node := range request.Nodes {
		edges += len(node.PrerequisiteKeys)
	}
	return edges
}

// buildPlanManifest renders the plan's membership and edges with the given
// issue numbers. Every non-root node is a member; the root is the manifest
// owner.
func buildPlanManifest(request domain.TrackerDependencyGraphPlanRequest, numbers map[string]int) (dagmanifest.Manifest, error) {
	manifest := dagmanifest.Manifest{Nodes: make(map[int][]int, len(request.Nodes))}
	for _, node := range request.Nodes {
		if node.Key == request.RootKey {
			continue
		}
		number := numbers[node.Key]
		if number <= 0 {
			return dagmanifest.Manifest{}, fmt.Errorf("node %q has no issue number", node.Key)
		}
		deps := make([]int, 0, len(node.PrerequisiteKeys))
		for _, prerequisite := range node.PrerequisiteKeys {
			if numbers[prerequisite] <= 0 {
				return dagmanifest.Manifest{}, fmt.Errorf("prerequisite %q has no issue number", prerequisite)
			}
			deps = append(deps, numbers[prerequisite])
		}
		sort.Ints(deps)
		manifest.Nodes[number] = deps
	}
	if err := manifest.Validate(numbers[request.RootKey]); err != nil {
		return dagmanifest.Manifest{}, err
	}
	return manifest, nil
}

// validateProjectedManifestBody proves the root body with the manifest block
// appended fits GitHub's body limit, using worst-case-width placeholder numbers
// for issues that do not exist yet.
func validateProjectedManifestBody(request domain.TrackerDependencyGraphPlanRequest, refs map[string]int, rootBody string) error {
	numbers := make(map[string]int, len(request.Nodes))
	next := 1_000_000_000
	for _, node := range request.Nodes {
		if number := refs[node.Key]; number > 0 {
			numbers[node.Key] = number
			continue
		}
		numbers[node.Key] = next
		next++
	}
	manifest, err := buildPlanManifest(request, numbers)
	if err != nil {
		return err
	}
	body, err := dagmanifest.Embed(rootBody, manifest)
	if err != nil {
		return err
	}
	if len(body) > domain.MaxTrackerDependencyRootBodyBytes {
		return fmt.Errorf("the root issue body with the manifest would be %d bytes; GitHub allows at most %d", len(body), domain.MaxTrackerDependencyRootBodyBytes)
	}
	return nil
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
