package dependencygraph

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type plannerStoreFake struct {
	mu        sync.Mutex
	project   domain.ProjectRecord
	projectOK bool
	operation map[string]domain.TrackerDependencyGraphOperation
	active    bool
	creates   int
	observed  domain.TrackerDependencyGraphObservation
	sessions  []domain.SessionRecord
}

type plannerStoreAfterCreate struct {
	*plannerStoreFake
	afterCreate func()
}

type plannerStoreFailAfterCreateAttempt struct {
	*plannerStoreFake
	failed bool
}

func (s *plannerStoreFailAfterCreateAttempt) UpdateTrackerDependencyGraphOperation(ctx context.Context, operation domain.TrackerDependencyGraphOperation) error {
	if !s.failed && len(attemptedIssueCreateKeys(operation)) > 0 {
		s.failed = true
		if err := s.plannerStoreFake.UpdateTrackerDependencyGraphOperation(ctx, operation); err != nil {
			return err
		}
		return errors.New("simulated daemon loss after create attempt was persisted")
	}
	return s.plannerStoreFake.UpdateTrackerDependencyGraphOperation(ctx, operation)
}

func (s *plannerStoreAfterCreate) CreateTrackerDependencyGraphOperation(ctx context.Context, operation domain.TrackerDependencyGraphOperation) error {
	if err := s.plannerStoreFake.CreateTrackerDependencyGraphOperation(ctx, operation); err != nil {
		return err
	}
	s.afterCreate()
	return nil
}

func (s *plannerStoreFake) GetProject(_ context.Context, _ string) (domain.ProjectRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.project, s.projectOK, nil
}

func (*plannerStoreFake) ListTrackerIntakeQuotaDeferrals(context.Context, string) ([]domain.TrackerIntakeQuotaDeferral, error) {
	return nil, nil
}

func (*plannerStoreFake) UpsertTrackerIntakeQuotaDeferral(context.Context, domain.TrackerIntakeQuotaDeferral) error {
	return nil
}

func (*plannerStoreFake) DeleteTrackerIntakeQuotaDeferral(context.Context, string, domain.IssueID) error {
	return nil
}

func (*plannerStoreFake) DeleteTrackerIntakeQuotaDeferralsForProject(context.Context, string) error {
	return nil
}

func (*plannerStoreFake) AcquireTrackerDependencyGraphIssueGate(context.Context, string, int, string) (func(), bool, error) {
	return func() {}, true, nil
}

func (s *plannerStoreFake) ListProjects(context.Context) ([]domain.ProjectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.projectOK {
		return nil, nil
	}
	return []domain.ProjectRecord{s.project}, nil
}

func (s *plannerStoreFake) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.SessionRecord(nil), s.sessions...), nil
}

func (s *plannerStoreFake) SaveTrackerDependencyGraphSnapshot(_ context.Context, projectID string, snapshot domain.TrackerDependencyGraphSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return errors.New("unexpected project")
	}
	s.observed = domain.TrackerDependencyGraphObservation{Snapshot: &snapshot, LastAttemptAt: snapshot.ObservedAt}
	return nil
}

func (s *plannerStoreFake) RecordTrackerDependencyGraphFailure(_ context.Context, projectID string, attempted time.Time, safeError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.project.ID {
		return errors.New("unexpected project")
	}
	s.observed.LastAttemptAt = attempted
	s.observed.LastScanError = safeError
	return nil
}

func (*plannerStoreFake) GetTrackerDependencyGraphObservation(context.Context, string) (domain.TrackerDependencyGraphObservation, bool, error) {
	return domain.TrackerDependencyGraphObservation{}, false, nil
}

func (s *plannerStoreFake) CreateTrackerDependencyGraphOperation(_ context.Context, operation domain.TrackerDependencyGraphOperation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.operation == nil {
		s.operation = make(map[string]domain.TrackerDependencyGraphOperation)
	}
	if s.active {
		return errors.New("active operation exists")
	}
	s.active = true
	s.operation[operation.IdempotencyKey] = cloneOperation(operation)
	s.creates++
	return nil
}

func (s *plannerStoreFake) GetTrackerDependencyGraphOperationByKey(_ context.Context, projectID, key string) (domain.TrackerDependencyGraphOperation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.operation[key]
	if !ok || string(op.ProjectID) != projectID {
		return domain.TrackerDependencyGraphOperation{}, false, nil
	}
	return cloneOperation(op), true, nil
}

func (s *plannerStoreFake) GetTrackerDependencyGraphOperationByID(_ context.Context, id string) (domain.TrackerDependencyGraphOperation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, operation := range s.operation {
		if operation.ID == id {
			return cloneOperation(operation), true, nil
		}
	}
	return domain.TrackerDependencyGraphOperation{}, false, nil
}

func (s *plannerStoreFake) UpdateTrackerDependencyGraphOperation(_ context.Context, operation domain.TrackerDependencyGraphOperation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.operation == nil || s.operation[operation.IdempotencyKey].ID != operation.ID {
		return errors.New("operation not found")
	}
	s.operation[operation.IdempotencyKey] = cloneOperation(operation)
	if operation.State == "published" || operation.State == "cancelled" || operation.State == "quarantined" {
		s.active = false
	}
	return nil
}

func (s *plannerStoreFake) TerminateTrackerDependencyGraphOperation(_ context.Context, operation domain.TrackerDependencyGraphOperation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.operation[operation.IdempotencyKey]
	if !ok || current.ID != operation.ID || current.State != "applying" && current.State != "needs_repair" {
		return errors.New("operation not found or already terminal")
	}
	s.operation[operation.IdempotencyKey] = cloneOperation(operation)
	s.active = false
	return nil
}

func (s *plannerStoreFake) PublishTrackerDependencyGraphOperation(_ context.Context, operationID string, now time.Time, _ domain.ProjectDefaults) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, operation := range s.operation {
		if operation.ID != operationID {
			continue
		}
		if operation.State == "published" {
			return nil
		}
		root := operation.IssueNumbers[operation.Plan.RootKey]
		intake := s.project.Config.TrackerIntake
		for _, configured := range intake.DependencyRoots {
			if configured.Issue == root {
				return errors.New("root already registered")
			}
		}
		intake.DependencyRoots = append(intake.DependencyRoots, domain.TrackerDependencyRoot{Issue: root, ReleaseAssignee: operation.Plan.ReleaseAssignee})
		s.project.Config.TrackerIntake = intake
		operation.State = "published"
		operation.LastError = ""
		operation.RepairRequired = false
		operation.UpdatedAt = now
		s.operation[key] = cloneOperation(operation)
		s.active = false
		return nil
	}
	return errors.New("operation not found")
}

func cloneOperation(operation domain.TrackerDependencyGraphOperation) domain.TrackerDependencyGraphOperation {
	data, _ := json.Marshal(operation)
	var operationCopy domain.TrackerDependencyGraphOperation
	_ = json.Unmarshal(data, &operationCopy)
	return operationCopy
}

type graphWriterFake struct {
	mu                    sync.Mutex
	issues                map[int]ports.GitHubDependencyIssue
	parents               map[int]int
	blockedBy             map[int][]int
	children              map[int][]int
	nextIssue             int
	createIssueNumbers    []int
	createCalls           int
	parentWrites          int
	blockedWrites         int
	afterParentWrite      func()
	loginChecks           int
	writeAccess           bool
	assigneeValid         bool
	assigneeValidations   int
	ambiguousCreate       bool
	markerSearchErrorOnce bool
	rootTitleAfterCreate  string
	afterBlockedWrite     func()
	defaultBranch         string
}

func newGraphWriterFake() *graphWriterFake {
	return &graphWriterFake{
		issues:  map[int]ports.GitHubDependencyIssue{100: {Number: 100, DatabaseID: 1000, Title: "Root", State: "open", Body: ""}},
		parents: map[int]int{}, blockedBy: map[int][]int{}, children: map[int][]int{}, nextIssue: 200,
		writeAccess: true, assigneeValid: true, defaultBranch: "main",
	}
}

func addConfiguredResolverRootTree(writer *graphWriterFake, root, firstChild, childCount int) {
	writer.issues[root] = ports.GitHubDependencyIssue{Number: root, DatabaseID: int64(root * 10), Title: "Configured root", State: "open"}
	children := make([]int, 0, childCount)
	for offset := 0; offset < childCount; offset++ {
		issue := firstChild + offset
		children = append(children, issue)
		writer.issues[issue] = ports.GitHubDependencyIssue{Number: issue, DatabaseID: int64(issue * 10), Title: "Configured child", State: "open"}
	}
	writer.children[root] = children
}

func (w *graphWriterFake) AuthenticatedLogin(context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loginChecks++
	return "alice", nil
}
func (w *graphWriterFake) HasRepositoryWriteAccess(context.Context, domain.TrackerRepo, string) (bool, error) {
	return w.writeAccess, nil
}
func (w *graphWriterFake) ValidateAssignee(context.Context, domain.TrackerRepo, string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.assigneeValidations++
	if !w.assigneeValid {
		return errors.New("not assignable")
	}
	return nil
}
func (w *graphWriterFake) DefaultBranch(context.Context, domain.TrackerRepo) (string, error) {
	return w.defaultBranch, nil
}
func (w *graphWriterFake) Get(_ context.Context, id domain.TrackerID) (domain.Issue, error) {
	repo, numberText, ok := strings.Cut(id.Native, "#")
	if !ok || !strings.EqualFold(repo, "acme/demo") {
		return domain.Issue{}, errors.New("unknown issue")
	}
	number, err := strconv.Atoi(numberText)
	if err != nil {
		return domain.Issue{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	issue, ok := w.issues[number]
	if !ok {
		return domain.Issue{}, errors.New("issue missing")
	}
	state := domain.IssueOpen
	if strings.EqualFold(issue.State, "closed") {
		state = domain.IssueDone
	}
	return domain.Issue{ID: id, Title: issue.Title, Body: issue.Body, State: state, URL: "https://github.com/acme/demo/issues/" + numberText, Assignees: append([]string(nil), issue.Assignees...)}, nil
}
func (w *graphWriterFake) List(_ context.Context, repo domain.TrackerRepo, filter domain.ListFilter) ([]domain.Issue, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var result []domain.Issue
	for number, issue := range w.issues {
		if filter.State == domain.ListOpen && !strings.EqualFold(issue.State, "open") || !matchesAssigneeFilter(issue.Assignees, filter.Assignee) {
			continue
		}
		textNumber := strconv.Itoa(number)
		result = append(result, domain.Issue{
			ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: repo.Native + "#" + textNumber},
			Title: issue.Title, Body: issue.Body, State: domain.IssueOpen,
			URL: "https://github.com/" + repo.Native + "/issues/" + textNumber, Assignees: append([]string(nil), issue.Assignees...),
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID.Native < result[j].ID.Native })
	return result, nil
}
func (*graphWriterFake) Preflight(context.Context) error { return nil }

func matchesAssigneeFilter(assignees []string, filter string) bool {
	switch strings.TrimSpace(filter) {
	case "":
		return true
	case "*":
		return len(assignees) > 0
	case "none":
		return len(assignees) == 0
	default:
		for _, assignee := range assignees {
			if strings.EqualFold(assignee, filter) {
				return true
			}
		}
		return false
	}
}
func (w *graphWriterFake) ListSubIssues(_ context.Context, _ domain.TrackerRepo, parent int) ([]ports.GitHubIssueReference, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.references(w.children[parent]), nil
}
func (w *graphWriterFake) GetDependencyIssue(_ context.Context, _ domain.TrackerRepo, number int) (ports.GitHubDependencyIssue, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	issue, ok := w.issues[number]
	if !ok {
		return ports.GitHubDependencyIssue{}, errors.New("issue missing")
	}
	issue.Assignees = append([]string(nil), issue.Assignees...)
	return issue, nil
}
func (w *graphWriterFake) ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, number int, _ string) (ports.GitHubDependencyObservation, error) {
	issue, err := w.GetDependencyIssue(ctx, repo, number)
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	blocked, err := w.ListNativeBlockedBy(ctx, repo, number)
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	completion := ports.GitHubCompletionEvidence{}
	if strings.EqualFold(issue.State, "closed") && strings.EqualFold(issue.StateReason, "completed") {
		completion.Completed = true
		completion.Reason = "closed as completed"
	}
	return ports.GitHubDependencyObservation{Issue: issue, BlockedBy: blocked, Completion: completion}, nil
}
func (w *graphWriterFake) AddAssignee(_ context.Context, _ domain.TrackerRepo, number int, login string) (ports.GitHubDependencyIssue, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	issue, ok := w.issues[number]
	if !ok {
		return ports.GitHubDependencyIssue{}, errors.New("issue missing")
	}
	for _, current := range issue.Assignees {
		if strings.EqualFold(current, login) {
			return issue, nil
		}
	}
	issue.Assignees = append(issue.Assignees, login)
	w.issues[number] = issue
	return issue, nil
}
func (w *graphWriterFake) GetParentIssue(_ context.Context, _ domain.TrackerRepo, number int) (*ports.GitHubIssueReference, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	parent := w.parents[number]
	if parent == 0 {
		return nil, nil
	}
	return &ports.GitHubIssueReference{Repository: "acme/demo", Number: parent}, nil
}
func (w *graphWriterFake) ListNativeBlockedBy(_ context.Context, _ domain.TrackerRepo, number int) ([]ports.GitHubIssueReference, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.references(w.blockedBy[number]), nil
}
func (w *graphWriterFake) CreateDependencyIssue(_ context.Context, _ domain.TrackerRepo, title, body string) (ports.GitHubDependencyIssue, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	number := w.nextIssue
	if len(w.createIssueNumbers) > 0 {
		number = w.createIssueNumbers[0]
		w.createIssueNumbers = w.createIssueNumbers[1:]
	} else {
		w.nextIssue++
	}
	w.createCalls++
	issue := ports.GitHubDependencyIssue{Number: number, DatabaseID: int64(number * 10), Title: title, Body: body, State: "open"}
	w.issues[number] = issue
	if w.rootTitleAfterCreate != "" {
		root := w.issues[100]
		root.Title = w.rootTitleAfterCreate
		w.issues[100] = root
	}
	if w.ambiguousCreate {
		return ports.GitHubDependencyIssue{}, errors.New("response lost")
	}
	return issue, nil
}
func (w *graphWriterFake) FindDependencyIssuesByMarker(_ context.Context, _ domain.TrackerRepo, marker string) ([]ports.GitHubDependencyIssue, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.markerSearchErrorOnce {
		w.markerSearchErrorOnce = false
		return nil, errors.New("temporary marker search failure")
	}
	var matches []ports.GitHubDependencyIssue
	for _, issue := range w.issues {
		if strings.Contains(issue.Body, marker) {
			matches = append(matches, issue)
		}
	}
	return matches, nil
}
func (w *graphWriterFake) AddSubIssue(_ context.Context, _ domain.TrackerRepo, parent int, childDatabaseID int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	child := int(childDatabaseID / 10)
	if child == 0 || w.issues[child].Number == 0 {
		return errors.New("bad child database id")
	}
	if current := w.parents[child]; current != 0 && current != parent {
		return errors.New("parent conflict")
	}
	w.parents[child] = parent
	w.children[parent] = appendUniqueNumber(w.children[parent], child)
	w.parentWrites++
	if w.afterParentWrite != nil {
		afterWrite := w.afterParentWrite
		w.afterParentWrite = nil
		afterWrite()
	}
	return nil
}
func (w *graphWriterFake) AddBlockedBy(_ context.Context, _ domain.TrackerRepo, issue int, blockerDatabaseID int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	blocker := int(blockerDatabaseID / 10)
	if blocker == 0 || w.issues[blocker].Number == 0 {
		return errors.New("bad blocker database id")
	}
	w.blockedBy[issue] = appendUniqueNumber(w.blockedBy[issue], blocker)
	w.blockedWrites++
	if w.afterBlockedWrite != nil {
		afterWrite := w.afterBlockedWrite
		w.afterBlockedWrite = nil
		afterWrite()
	}
	return nil
}
func (w *graphWriterFake) references(numbers []int) []ports.GitHubIssueReference {
	refs := make([]ports.GitHubIssueReference, 0, len(numbers))
	for _, number := range numbers {
		refs = append(refs, ports.GitHubIssueReference{Repository: "acme/demo", Number: number})
	}
	return refs
}

func graphPlannerFixture(t *testing.T) (*Planner, *plannerStoreFake, *graphWriterFake, domain.TrackerDependencyGraphPlanRequest) {
	t.Helper()
	store := &plannerStoreFake{
		project: domain.ProjectRecord{ID: "demo", RepoOriginURL: "https://github.com/acme/demo.git", Config: domain.ProjectConfig{
			DefaultBranch: "auto", SessionPrefix: "keep-me", TrackerIntake: domain.TrackerIntakeConfig{
				Enabled: true, Provider: domain.TrackerProviderGitHub, Repo: "acme/demo", Assignee: "*",
				NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
			},
		}},
		projectOK: true,
	}
	writer := newGraphWriterFake()
	planner, err := NewPlanner(store, writer, domain.ProjectDefaults{}, "")
	if err != nil {
		t.Fatal(err)
	}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "root", Issue: "#100"},
			{Key: "a", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task A", Body: "first"}, ParentKey: "root"},
			{Key: "b", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task B", Body: "second"}, ParentKey: "root", PrerequisiteKeys: []string{"a"}},
		},
	}
	return planner, store, writer, plan
}

func TestPreviewRejectsConfiguredRootNestedInExistingSubissueDescendants(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 150, ReleaseAssignee: "alice"}}
	writer.issues[120] = ports.GitHubDependencyIssue{Number: 120, DatabaseID: 1200, Title: "Intermediate", State: "open"}
	writer.issues[150] = ports.GitHubDependencyIssue{Number: 150, DatabaseID: 1500, Title: "Configured root", State: "open"}
	writer.children[100] = []int{120}
	writer.children[120] = []int{150}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want nested configured root rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("overlapping preview caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewRejectsExistingRootWithHistoricalParentPath(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	writer.issues[90] = ports.GitHubDependencyIssue{Number: 90, DatabaseID: 900, Title: "Existing parent", State: "open"}
	writer.parents[100] = 90
	store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 90, ReleaseAssignee: "alice"}}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want historical parent-path rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("overlapping preview caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewRejectsNewRootWhenProjectRootLimitIsReached(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	roots := make([]domain.TrackerDependencyRoot, domain.MaxTrackerDependencyRoots)
	for index := range roots {
		roots[index] = domain.TrackerDependencyRoot{Issue: 1000 + index, ReleaseAssignee: "alice"}
	}
	store.project.Config.TrackerIntake.DependencyRoots = roots

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want root-capacity rejection", err)
	}
	if writer.loginChecks != 0 || writer.assigneeValidations != 0 || writer.createCalls != 0 || store.creates != 0 {
		t.Fatalf("root-capacity rejection reached provider or durable operation: login=%d assignees=%d creates=%d operations=%d", writer.loginChecks, writer.assigneeValidations, writer.createCalls, store.creates)
	}
}

func TestApplyRejectsConfiguredRootAncestorAddedBeforePublication(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview before root is registered: %v", err)
	}
	writer.afterBlockedWrite = func() {
		store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}}
	}

	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || !result.RepairRequired {
		t.Fatalf("Apply after configured ancestor appears = %#v, err=%v; want fenced repair state", result, err)
	}
	if writer.createCalls != 2 || writer.parentWrites != 2 || writer.blockedWrites != 1 {
		t.Fatalf("publication wrote unexpected graph facts: creates=%d parents=%d blocked=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
	if !store.active || len(store.project.Config.TrackerIntake.DependencyRoots) != 1 || store.project.Config.TrackerIntake.DependencyRoots[0].Issue != 100 {
		t.Fatalf("operation was unfenced or overwrote configured roots: active=%t roots=%#v", store.active, store.project.Config.TrackerIntake.DependencyRoots)
	}
	if operation := store.operation[preview.IdempotencyKey]; operation.State != "needs_repair" || operation.GraphVerified {
		t.Fatalf("operation incorrectly verified or published graph: %#v", operation)
	}
}

func TestPreviewIsReadOnlyAndApprovalBindsFreshProviderFacts(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if preview.Identity != "alice" || preview.Repository != "acme/demo" || preview.PlanHash == "" || preview.IdempotencyKey == "" || preview.ApprovalToken == "" || len(preview.Mutations) != 6 {
		t.Fatalf("preview missing approval or mutations: %#v", preview)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 || len(store.project.Config.TrackerIntake.DependencyRoots) != 0 {
		t.Fatalf("preview had side effects: writes=%d/%d/%d operation=%d roots=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates, len(store.project.Config.TrackerIntake.DependencyRoots))
	}
	if !planner.verifyToken(preview.ApprovalToken, "demo", "alice", preview.PlanHash, preview.IdempotencyKey) {
		t.Fatal("preview token did not verify")
	}
	if planner.verifyToken(preview.ApprovalToken, "other", "alice", preview.PlanHash, preview.IdempotencyKey) || planner.verifyToken(preview.ApprovalToken, "demo", "bob", preview.PlanHash, preview.IdempotencyKey) || planner.verifyToken(preview.ApprovalToken, "demo", "alice", preview.PlanHash, "dag-another-key") {
		t.Fatal("preview token was not bound to project and identity")
	}
}

func TestApplyPublishesNativeGraphUnassignedAndRetriesWithoutDuplicates(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)
	result, err := planner.Apply(context.Background(), "demo", request)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if result.State != "published" || result.RepairRequired || len(result.IssueNumbers) != 3 {
		t.Fatalf("apply result = %#v", result)
	}
	a, b := result.IssueNumbers["a"], result.IssueNumbers["b"]
	if writer.createCalls != 2 || writer.parentWrites != 2 || writer.blockedWrites != 1 || writer.parents[a] != 100 || writer.parents[b] != 100 || !containsNumber(writer.blockedBy[b], a) {
		t.Fatalf("native graph = creates:%d parents:%v blocked:%v writes:%d/%d", writer.createCalls, writer.parents, writer.blockedBy, writer.parentWrites, writer.blockedWrites)
	}
	if len(writer.issues[a].Assignees) != 0 || len(writer.issues[b].Assignees) != 0 {
		t.Fatalf("new issues were assigned before resolver release: %#v %#v", writer.issues[a].Assignees, writer.issues[b].Assignees)
	}
	if len(store.project.Config.TrackerIntake.DependencyRoots) != 1 || store.project.Config.TrackerIntake.DependencyRoots[0].Issue != 100 || store.project.Config.SessionPrefix != "keep-me" {
		t.Fatalf("root config publication lost or changed project settings: %#v", store.project.Config)
	}
	if store.creates != 1 {
		t.Fatalf("operation create count = %d", store.creates)
	}
	// Restarting creates a new process-local preview key, but the durable
	// operation is already approved and can be recovered by the same key.
	restarted, err := NewPlanner(store, writer, domain.ProjectDefaults{}, "")
	if err != nil {
		t.Fatal(err)
	}
	request.ApprovalToken = "expired-after-restart"
	retried, err := restarted.Apply(context.Background(), "demo", request)
	if err != nil || retried.State != "published" || writer.createCalls != 2 || writer.parentWrites != 2 || writer.blockedWrites != 1 {
		t.Fatalf("idempotent retry = %#v, err=%v calls=%d/%d/%d", retried, err, writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
}

func TestApplyRejectsLegacyStoredPlanOutsideRootSubtreeBeforeRecoveryWrites(t *testing.T) {
	for _, state := range []string{"applying", "needs_repair"} {
		t.Run(state, func(t *testing.T) {
			planner, store, writer, _ := graphPlannerFixture(t)
			plan := domain.TrackerDependencyGraphPlanRequest{
				RootKey: "r", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				Nodes: []domain.TrackerDependencyGraphPlanNode{
					{Key: "r", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}},
					{Key: "b", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Child B"}, ParentKey: "r", PrerequisiteKeys: []string{"a"}},
					{Key: "a", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Prerequisite A"}},
				},
			}
			storedPlan, err := canonicalPlanForRepository(plan, "acme/demo", plan.CompletionPolicy)
			if err != nil {
				t.Fatalf("canonicalize legacy plan: %v", err)
			}

			const idempotencyKey = "legacy-release-root-key"
			operation := domain.TrackerDependencyGraphOperation{
				ID: "legacy-operation", ProjectID: "demo", Repository: "acme/demo", Identity: "alice",
				PlanHash: "legacy-plan-hash", IdempotencyKey: idempotencyKey, State: state, Plan: storedPlan,
				DefaultBranchSetting: "auto", ExpectedBase: "main", Preconditions: map[string]domain.TrackerDependencyGraphNodePrecondition{},
				BlockerGraph: map[int][]int{}, IssueNumbers: map[string]int{}, IssueCreateAttempted: map[string]bool{},
			}
			store.operation = map[string]domain.TrackerDependencyGraphOperation{idempotencyKey: operation}
			store.active = true

			result, err := planner.Apply(context.Background(), "demo", domain.TrackerDependencyGraphApplyRequest{
				Plan: plan, ApprovedProjectID: "demo", ApprovedIdentity: "alice", ApprovedPlanHash: operation.PlanHash,
				IdempotencyKey: idempotencyKey,
			})
			if err != nil || result.State != "needs_repair" || !result.RepairRequired || !strings.Contains(result.LastError, "projected parent edges") {
				t.Fatalf("Apply legacy %s operation = %#v, err=%v; want fenced reachability repair", state, result, err)
			}
			persisted := store.operation[idempotencyKey]
			if persisted.State != "needs_repair" || !persisted.RepairRequired || !store.active || len(store.project.Config.TrackerIntake.DependencyRoots) != 0 {
				t.Fatalf("legacy operation was not kept fenced: operation=%#v active=%t roots=%#v", persisted, store.active, store.project.Config.TrackerIntake.DependencyRoots)
			}
			if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
				t.Fatalf("legacy recovery wrote before rejecting reachability: issues=%d parents=%d blockers=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
			}
		})
	}
}

func TestApplyCreatesMaxSizeNewTreeInTopologicalOrder(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.nextIssue = 1000

	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}}},
	}
	for index := 0; index < 100; index++ {
		key := "node-" + strconv.Itoa(index)
		plan.Nodes = append(plan.Nodes, domain.TrackerDependencyGraphPlanNode{
			Key: key, NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task " + strconv.Itoa(index)}, ParentKey: "root",
		})
	}
	for index := 100; index < domain.MaxTrackerDependencyPlanNodes-1; index++ {
		key := "node-" + strconv.Itoa(index)
		plan.Nodes = append(plan.Nodes, domain.TrackerDependencyGraphPlanNode{
			Key: key, NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task " + strconv.Itoa(index)}, ParentKey: "node-0",
		})
	}

	if len(plan.Nodes) != domain.MaxTrackerDependencyPlanNodes {
		t.Fatalf("plan node count = %d, want %d", len(plan.Nodes), domain.MaxTrackerDependencyPlanNodes)
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview max-size new tree: %v", err)
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "published" || result.RepairRequired {
		t.Fatalf("Apply max-size new tree = %#v, err=%v", result, err)
	}
	if result.IssueNumbers["root"] != 1000 || len(result.IssueNumbers) != domain.MaxTrackerDependencyPlanNodes || writer.createCalls != domain.MaxTrackerDependencyPlanNodes || writer.parentWrites != domain.MaxTrackerDependencyPlanNodes-1 || writer.blockedWrites != 0 {
		t.Fatalf("published graph calls: root=%d issues=%d creates=%d parents=%d blockers=%d", result.IssueNumbers["root"], len(result.IssueNumbers), writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
	if store.active || store.operation[preview.IdempotencyKey].State != "published" {
		t.Fatalf("successful operation remained fenced: active=%t operation=%#v", store.active, store.operation[preview.IdempotencyKey])
	}
}

func TestPreviewEnforcesResolverDepthLimit(t *testing.T) {
	for _, test := range []struct {
		depth        int
		wantRejected bool
	}{{depth: domain.MaxTrackerDependencyDepth}, {depth: domain.MaxTrackerDependencyDepth + 1, wantRejected: true}} {
		t.Run(strconv.Itoa(test.depth), func(t *testing.T) {
			planner, store, writer, _ := graphPlannerFixture(t)
			plan := domain.TrackerDependencyGraphPlanRequest{
				RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}}},
			}
			parent := "root"
			for depth := 1; depth <= test.depth; depth++ {
				key := "node-" + strconv.Itoa(depth)
				plan.Nodes = append(plan.Nodes, domain.TrackerDependencyGraphPlanNode{
					Key: key, ParentKey: parent,
					NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task " + strconv.Itoa(depth)},
				})
				parent = key
			}

			_, err := planner.Preview(context.Background(), "demo", plan)
			if test.wantRejected {
				var apiError *apierr.Error
				if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
					t.Fatalf("Preview depth %d error = %v, want resolver depth rejection", test.depth, err)
				}
			} else if err != nil {
				t.Fatalf("Preview at resolver depth %d: %v", test.depth, err)
			}
			if store.creates != 0 || store.active || writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
				t.Fatalf("depth %d preview caused side effects: operation=%d active=%t creates=%d parents=%d blocked=%d", test.depth, store.creates, store.active, writer.createCalls, writer.parentWrites, writer.blockedWrites)
			}
		})
	}
}

func TestConfiguredResolverRootPreservesEquivalentTreeCounts(t *testing.T) {
	planner, _, writer, _ := graphPlannerFixture(t)
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}
	addConfiguredResolverRootTree(writer, 3000, 3100, 2)
	writer.children[3100] = []int{3102}
	writer.issues[3102] = ports.GitHubDependencyIssue{Number: 3102, DatabaseID: 31020, Title: "Grandchild", State: "open"}

	usage, observed, err := planner.configuredResolverRoot(context.Background(), repo, 3000, "main")
	if err != nil {
		t.Fatalf("configuredResolverRoot: %v", err)
	}
	if usage.projectIssues != 4 || usage.projectEdges != 3 || len(observed) != 4 {
		t.Fatalf("root usage = issues %d, edges %d, observed %d; want 4/3/4", usage.projectIssues, usage.projectEdges, len(observed))
	}
}

func TestCurrentSubIssueGraphPreservesPlannerCountsAndDefersCycleRejection(t *testing.T) {
	planner, _, writer, _ := graphPlannerFixture(t)
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}
	writer.children[100] = []int{101, 102}
	writer.children[101] = []int{103}
	writer.children[102] = []int{103}
	writer.children[103] = []int{100}

	graph, err := planner.currentSubIssueGraph(context.Background(), repo, []int{100}, nil, nil)
	if err != nil {
		t.Fatalf("currentSubIssueGraph: %v", err)
	}
	if len(graph) != 4 || len(graph[100]) != 2 || len(graph[101]) != 1 || graph[101][0] != 103 || len(graph[102]) != 1 || graph[102][0] != 103 || len(graph[103]) != 1 || graph[103][0] != 100 {
		t.Fatalf("current sub-issue graph = %#v, want 4 nodes and 5 cycle/multi-parent edges", graph)
	}
}

func TestPreviewRejectsProjectedCapacityAcrossConfiguredRootDescendants(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
		{Issue: 3000, ReleaseAssignee: "alice"},
		{Issue: 4000, ReleaseAssignee: "alice"},
	}
	addConfiguredResolverRootTree(writer, 3000, 10000, domain.MaxTrackerDependencyIssuesPerRoot-1)
	addConfiguredResolverRootTree(writer, 4000, 11000, domain.MaxTrackerDependencyIssuesPerRoot-1)

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" || !strings.Contains(err.Error(), "project would observe 1003 issues") {
		t.Fatalf("Preview with full existing roots error = %v, want projected project-capacity rejection", err)
	}
	if store.creates != 0 || store.active || writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
		t.Fatalf("over-capacity preview caused side effects: operation=%d active=%t creates=%d parents=%d blocked=%d", store.creates, store.active, writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
}

func TestApplyRechecksProjectedCapacityBeforePublication(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	writer.afterBlockedWrite = func() {
		addConfiguredResolverRootTree(writer, 3000, 10000, domain.MaxTrackerDependencyIssuesPerRoot-1)
		addConfiguredResolverRootTree(writer, 4000, 11000, domain.MaxTrackerDependencyIssuesPerRoot-1)
		store.mu.Lock()
		store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
			{Issue: 3000, ReleaseAssignee: "alice"},
			{Issue: 4000, ReleaseAssignee: "alice"},
		}
		store.mu.Unlock()
	}

	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || !result.RepairRequired {
		t.Fatalf("Apply after project capacity drift = %#v, err=%v; want fenced needs_repair", result, err)
	}
	operation := store.operation[preview.IdempotencyKey]
	if !store.active || operation.State != "needs_repair" || operation.GraphVerified || len(store.project.Config.TrackerIntake.DependencyRoots) != 2 {
		t.Fatalf("capacity drift was published or unfenced: active=%t operation=%#v roots=%#v", store.active, operation, store.project.Config.TrackerIntake.DependencyRoots)
	}
}

type graphIntakeSpawner struct{ calls []ports.SpawnConfig }

type graphTrackerResolver struct{ tracker ports.Tracker }

func (r graphTrackerResolver) Resolve(domain.TrackerProvider) (ports.Tracker, error) {
	return r.tracker, nil
}

func (s *graphIntakeSpawner) Spawn(_ context.Context, config ports.SpawnConfig) (domain.Session, int, int, error) {
	s.calls = append(s.calls, config)
	return domain.Session{SessionRecord: domain.SessionRecord{
		ID: domain.SessionID("session-" + strconv.Itoa(len(s.calls))), ProjectID: config.ProjectID,
		IssueID: config.IssueID, Kind: config.Kind,
	}}, len(config.Prompt), 0, nil
}

func TestPublishedPlanReleasesAThenBOnlyAfterPrerequisiteCompletion(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	plan.Nodes[0] = domain.TrackerDependencyGraphPlanNode{
		Key: "root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"},
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("planner preview: %v", err)
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "published" {
		t.Fatalf("planner apply = %#v, err=%v", result, err)
	}
	issueA, issueB := result.IssueNumbers["a"], result.IssueNumbers["b"]

	resolver := dependencyresolver.New(
		graphTrackerResolver{tracker: writer},
		store,
		dependencyresolver.Config{},
	)
	spawner := &graphIntakeSpawner{}
	intake := trackerintake.New(
		trackerintake.SingleTrackerResolver{Provider: domain.TrackerProviderGitHub, Adapter: writer},
		store,
		spawner,
		trackerintake.Config{},
	)

	if err := resolver.Poll(context.Background()); err != nil {
		t.Fatalf("first resolver pass: %v", err)
	}
	if got := append([]string(nil), writer.issues[issueA].Assignees...); len(got) != 1 || !strings.EqualFold(got[0], "alice") || len(writer.issues[issueB].Assignees) != 0 {
		t.Fatalf("first pass assignees: A=%v B=%v, want only A released", got, writer.issues[issueB].Assignees)
	}
	if err := intake.Poll(context.Background()); err != nil {
		t.Fatalf("first intake pass: %v", err)
	}
	if len(spawner.calls) != 1 || string(spawner.calls[0].IssueID) != "github:acme/demo#"+strconv.Itoa(issueA) {
		t.Fatalf("first intake launches = %v, want only A", spawner.calls)
	}
	store.sessions = append(store.sessions, domain.SessionRecord{
		ID: domain.SessionID("session-a"), ProjectID: "demo", IssueID: domain.IssueID("github:acme/demo#" + strconv.Itoa(issueA)),
	})

	writer.mu.Lock()
	completedA := writer.issues[issueA]
	completedA.State = "closed"
	completedA.StateReason = "completed"
	writer.issues[issueA] = completedA
	writer.mu.Unlock()
	if err := resolver.Poll(context.Background()); err != nil {
		t.Fatalf("resolver pass after A completion: %v", err)
	}
	if len(writer.issues[issueB].Assignees) != 1 || !strings.EqualFold(writer.issues[issueB].Assignees[0], "alice") {
		t.Fatalf("B assignees after verified A completion = %v, want alice", writer.issues[issueB].Assignees)
	}
	if err := intake.Poll(context.Background()); err != nil {
		t.Fatalf("second intake pass: %v", err)
	}
	if len(spawner.calls) != 2 || string(spawner.calls[1].IssueID) != "github:acme/demo#"+strconv.Itoa(issueB) {
		t.Fatalf("second intake launches = %v, want B only after A completion", spawner.calls)
	}
}

func TestApplyReconcilesAmbiguousIssueCreateByUniqueMarker(t *testing.T) {
	planner, _, writer, plan := graphPlannerFixture(t)
	writer.ambiguousCreate = true
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "published" || writer.createCalls != 2 || len(result.IssueNumbers) != 3 {
		t.Fatalf("ambiguous create result = %#v err=%v createCalls=%d", result, err, writer.createCalls)
	}
}

func TestRecoverCrashBeforeCreateRequiresExplicitNoWriteAttestationAndReleasesSlot(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	planner.store = &plannerStoreFailAfterCreateAttempt{plannerStoreFake: store}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "applying" || writer.createCalls != 0 {
		t.Fatalf("simulated crash-before-create result=%#v err=%v createCalls=%d", result, err, writer.createCalls)
	}
	operation := store.operation[preview.IdempotencyKey]
	if !operation.IssueCreateAttempted["a"] {
		t.Fatalf("crash did not preserve pre-call create attempt: %#v", operation.IssueCreateAttempted)
	}

	request := domain.TrackerDependencyGraphRecoveryRequest{
		Action: domain.TrackerDependencyGraphRecoveryConfirmNoWrites, ConfirmNoWrites: true,
		ExpectedPlanHash: preview.PlanHash, IdempotencyKey: preview.IdempotencyKey,
		Reason: "checked the repository and confirmed no issue or edge was written",
	}
	wrongIdentity := request
	wrongIdentity.ExpectedPlanHash = "a-different-plan-hash"
	if _, err := planner.Recover(context.Background(), "demo", result.OperationID, wrongIdentity); err == nil || !store.active {
		t.Fatalf("recovery accepted mismatched operation identity: err=%v active=%t", err, store.active)
	}
	recovered, err := planner.Recover(context.Background(), "demo", result.OperationID, request)
	if err != nil || recovered.State != "cancelled" || recovered.Recovery == nil || !recovered.Recovery.ConfirmedNoWrites || len(recovered.Recovery.AttemptedIssueCreateKeys) != 1 || store.active {
		t.Fatalf("no-write recovery=%#v err=%v active=%t", recovered, err, store.active)
	}
	if _, err := planner.Recover(context.Background(), "demo", result.OperationID, domain.TrackerDependencyGraphRecoveryRequest{
		Action: domain.TrackerDependencyGraphRecoveryConfirmNoWrites, ExpectedPlanHash: preview.PlanHash,
		IdempotencyKey: preview.IdempotencyKey, Reason: "missing confirmation",
	}); err == nil {
		t.Fatal("no-write recovery succeeded without confirmNoWrites")
	}

	newPlan := domain.TrackerDependencyGraphPlanRequest{RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted, Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#100"}}}
	newPreview, err := planner.Preview(context.Background(), "demo", newPlan)
	if err != nil {
		t.Fatalf("preview after safe cancellation: %v", err)
	}
	newOperation, err := planner.Apply(context.Background(), "demo", approvedApply("demo", newPlan, newPreview))
	if err != nil || newOperation.State != "published" {
		t.Fatalf("new operation after safe cancellation=%#v err=%v", newOperation, err)
	}
}

func TestRecoverRejectsNoWriteAttestationAfterNewIssueWasMapped(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	writer.afterParentWrite = func() {
		store.project.Config.TrackerIntake.Disabled = true
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" {
		t.Fatalf("partial apply = %#v err=%v, want a recoverable partial operation", result, err)
	}
	operation := store.operation[preview.IdempotencyKey]
	if operation.IssueNumbers["a"] <= 0 || operation.IssueNumbers["b"] <= 0 || !store.active {
		t.Fatalf("apply did not persist successful new issue mappings and retain its fence: operation=%#v active=%t", operation, store.active)
	}
	request := domain.TrackerDependencyGraphRecoveryRequest{
		Action: domain.TrackerDependencyGraphRecoveryConfirmNoWrites, ConfirmNoWrites: true,
		ExpectedPlanHash: preview.PlanHash, IdempotencyKey: preview.IdempotencyKey,
		Reason: "operator attempted no-write recovery after checking GitHub",
	}
	_, err = planner.Recover(context.Background(), "demo", result.OperationID, request)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_RECOVERY_WRITES_CONFIRMED" {
		t.Fatalf("no-write recovery error = %v, want durable-write conflict", err)
	}
	operation = store.operation[preview.IdempotencyKey]
	if !store.active || operation.State != "needs_repair" || operation.Recovery != nil {
		t.Fatalf("rejected no-write recovery changed operation or released fence: operation=%#v active=%t", operation, store.active)
	}

	store.project.Config.TrackerIntake.Disabled = false
	request.Action = domain.TrackerDependencyGraphRecoveryQuarantine
	request.ConfirmNoWrites = false
	request.Reason = "quarantine issues after confirmed create writes"
	recovered, err := planner.Recover(context.Background(), "demo", result.OperationID, request)
	if err != nil || recovered.State != "quarantined" || store.active {
		t.Fatalf("quarantine after rejected no-write attestation = %#v err=%v active=%t", recovered, err, store.active)
	}
	for _, key := range []string{"a", "b"} {
		if !containsNumber(recovered.QuarantinedIssueNumbers, recovered.IssueNumbers[key]) {
			t.Fatalf("quarantine issues %v omit confirmed created node %q #%d", recovered.QuarantinedIssueNumbers, key, recovered.IssueNumbers[key])
		}
	}
}

func TestHasDurableSuccessfulWriteEvidenceDistinguishesAttemptsFromWrites(t *testing.T) {
	newIssueNode := domain.TrackerDependencyGraphPlanNode{
		Key: "task", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task"},
	}
	existingIssueNode := domain.TrackerDependencyGraphPlanNode{Key: "root", Issue: "#100"}
	edgeKey := "blocked_by:task:root"
	tests := []struct {
		name      string
		operation domain.TrackerDependencyGraphOperation
		want      bool
	}{
		{
			name: "mapped new issue proves a successful create",
			operation: domain.TrackerDependencyGraphOperation{
				Plan:         domain.TrackerDependencyGraphPlanRequest{Nodes: []domain.TrackerDependencyGraphPlanNode{newIssueNode}},
				IssueNumbers: map[string]int{"task": 200},
			},
			want: true,
		},
		{
			name: "attempted create alone remains ambiguous",
			operation: domain.TrackerDependencyGraphOperation{
				Plan:                 domain.TrackerDependencyGraphPlanRequest{Nodes: []domain.TrackerDependencyGraphPlanNode{newIssueNode}},
				IssueCreateAttempted: map[string]bool{"task": true},
			},
			want: false,
		},
		{
			name: "attempted edge alone remains ambiguous",
			operation: domain.TrackerDependencyGraphOperation{
				EdgeMutationAttempted: []string{edgeKey},
			},
			want: false,
		},
		{
			name: "verified pre-existing edge alone is not this operation's write",
			operation: domain.TrackerDependencyGraphOperation{
				VerifiedMutations: []string{edgeKey},
			},
			want: false,
		},
		{
			name: "attempted and subsequently verified edge proves a successful write",
			operation: domain.TrackerDependencyGraphOperation{
				EdgeMutationAttempted: []string{edgeKey},
				VerifiedMutations:     []string{edgeKey},
			},
			want: true,
		},
		{
			name: "mapped existing issue is not a create by this operation",
			operation: domain.TrackerDependencyGraphOperation{
				Plan:         domain.TrackerDependencyGraphPlanRequest{Nodes: []domain.TrackerDependencyGraphPlanNode{existingIssueNode}},
				IssueNumbers: map[string]int{"root": 100},
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := hasDurableSuccessfulWriteEvidence(test.operation); got != test.want {
				t.Fatalf("hasDurableSuccessfulWriteEvidence() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRecoverLostCreateResponseQuarantinesIssueAndAllowsNewOperation(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	writer.ambiguousCreate = true
	writer.markerSearchErrorOnce = true
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || writer.createCalls != 1 {
		t.Fatalf("lost-create-response result=%#v err=%v createCalls=%d", result, err, writer.createCalls)
	}
	request := domain.TrackerDependencyGraphRecoveryRequest{
		Action:           domain.TrackerDependencyGraphRecoveryQuarantine,
		ExpectedPlanHash: preview.PlanHash, IdempotencyKey: preview.IdempotencyKey,
		Reason: "create response was lost; keep the marked issue out of intake",
	}
	recovered, err := planner.Recover(context.Background(), "demo", result.OperationID, request)
	if err != nil || recovered.State != "quarantined" || recovered.IssueNumbers["a"] != 200 || len(recovered.QuarantinedIssueNumbers) != 1 || recovered.QuarantinedIssueNumbers[0] != 200 || store.active {
		t.Fatalf("quarantine recovery=%#v err=%v active=%t", recovered, err, store.active)
	}
	if len(writer.issues) != 2 || writer.issues[200].Number != 200 {
		t.Fatalf("quarantine deleted or changed provider issues: %#v", writer.issues)
	}
	if got, err := planner.GetOperationByKey(context.Background(), "demo", preview.IdempotencyKey); err != nil || got.Recovery == nil || got.ID != result.OperationID {
		t.Fatalf("operation lookup after lost response=%#v err=%v", got, err)
	}
	createdAfterRecovery := writer.createCalls
	terminalRetry, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || terminalRetry.State != "quarantined" || writer.createCalls != createdAfterRecovery {
		t.Fatalf("apply retried a terminal quarantined operation: result=%#v err=%v createCalls=%d/%d", terminalRetry, err, writer.createCalls, createdAfterRecovery)
	}

	newPlan := domain.TrackerDependencyGraphPlanRequest{RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted, Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#100"}}}
	newPreview, err := planner.Preview(context.Background(), "demo", newPlan)
	if err != nil {
		t.Fatalf("preview after quarantine: %v", err)
	}
	newOperation, err := planner.Apply(context.Background(), "demo", approvedApply("demo", newPlan, newPreview))
	if err != nil || newOperation.State != "published" {
		t.Fatalf("new operation after quarantine=%#v err=%v", newOperation, err)
	}
}

func TestRecoverPartialEdgePublicationQuarantinesOnlyEndpoints(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}},
			{Key: "task", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task"}, ParentKey: "root", PrerequisiteKeys: []string{"root"}},
		},
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	writer.afterBlockedWrite = func() {
		store.project.Config.TrackerIntake.Disabled = true
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || writer.blockedWrites != 1 {
		t.Fatalf("partial-edge apply=%#v err=%v blockedWrites=%d", result, err, writer.blockedWrites)
	}
	before := append([]int(nil), writer.blockedBy[201]...)
	beforeParent := writer.parents[201]
	recovered, err := planner.Recover(context.Background(), "demo", result.OperationID, domain.TrackerDependencyGraphRecoveryRequest{
		Action: domain.TrackerDependencyGraphRecoveryQuarantine, ExpectedPlanHash: preview.PlanHash,
		IdempotencyKey: preview.IdempotencyKey, Reason: "partial blocked-by edge is retained and both endpoints quarantined",
	})
	if err != nil || recovered.State != "quarantined" || len(recovered.Recovery.AttemptedEdgeMutationKeys) != 2 ||
		recovered.Recovery.AttemptedEdgeMutationKeys[0] != "blocked_by:task:root" || recovered.Recovery.AttemptedEdgeMutationKeys[1] != "parent:task:root" {
		t.Fatalf("partial-edge recovery=%#v err=%v", recovered, err)
	}
	if len(recovered.QuarantinedIssueNumbers) != 2 || !containsNumber(recovered.QuarantinedIssueNumbers, 200) || !containsNumber(recovered.QuarantinedIssueNumbers, 201) {
		t.Fatalf("quarantined issues = %v, want edge endpoints 200 and 201 only", recovered.QuarantinedIssueNumbers)
	}
	if len(writer.blockedBy[201]) != len(before) || len(before) != 1 || writer.blockedBy[201][0] != before[0] {
		t.Fatalf("recovery removed or changed provider edge: before=%v after=%v", before, writer.blockedBy[201])
	}
	if beforeParent != 200 || writer.parents[201] != beforeParent {
		t.Fatalf("recovery removed or changed provider parent edge: before=%d after=%d", beforeParent, writer.parents[201])
	}
	if store.active {
		t.Fatal("quarantined operation retained the project active-operation slot")
	}

	store.project.Config.TrackerIntake.Disabled = false
	writer.issues[300] = ports.GitHubDependencyIssue{Number: 300, DatabaseID: 3000, Title: "Independent root", State: "open"}
	newPlan := domain.TrackerDependencyGraphPlanRequest{RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted, Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#300"}}}
	newPreview, err := planner.Preview(context.Background(), "demo", newPlan)
	if err != nil {
		t.Fatalf("preview independent operation after quarantine: %v", err)
	}
	newOperation, err := planner.Apply(context.Background(), "demo", approvedApply("demo", newPlan, newPreview))
	if err != nil || newOperation.State != "published" {
		t.Fatalf("independent operation after quarantine=%#v err=%v", newOperation, err)
	}
}

func TestRecoverLegacyOperationWithoutEdgeAttemptHistoryQuarantinesAllMappedIssues(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.issues[101] = ports.GitHubDependencyIssue{Number: 101, DatabaseID: 1010, Title: "Task", State: "open"}
	writer.blockedBy[101] = []int{100} // provider edge from a partially completed legacy apply
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "root", Issue: "#100"},
			{Key: "task", Issue: "#101", PrerequisiteKeys: []string{"root"}},
		},
	}
	const idempotencyKey = "dag-key-legacy-existing-issues"
	const planHash = "legacy-existing-issues-plan-hash"
	operation := domain.TrackerDependencyGraphOperation{
		ID: "legacy-partial-graph", ProjectID: "demo", Repository: "acme/demo", Identity: "alice",
		PlanHash: planHash, IdempotencyKey: idempotencyKey, State: "needs_repair", Plan: plan,
		IssueNumbers:         map[string]int{"root": 100, "task": 101},
		IssueCreateAttempted: map[string]bool{},
		// Older persisted operations omit edgeMutationAttempted entirely. A nil
		// slice models that missing history after loading the migrated row.
		EdgeMutationAttempted: nil,
	}
	store.active = true
	store.operation = map[string]domain.TrackerDependencyGraphOperation{idempotencyKey: cloneOperation(operation)}

	recovered, err := planner.Recover(context.Background(), "demo", operation.ID, domain.TrackerDependencyGraphRecoveryRequest{
		Action: domain.TrackerDependencyGraphRecoveryQuarantine, ExpectedPlanHash: planHash,
		IdempotencyKey: idempotencyKey, Reason: "legacy edge attempt history is unavailable; quarantine all mapped plan issues",
	})
	if err != nil || recovered.State != "quarantined" || len(recovered.Recovery.AttemptedEdgeMutationKeys) != 0 {
		t.Fatalf("legacy recovery=%#v err=%v", recovered, err)
	}
	if len(recovered.QuarantinedIssueNumbers) != 2 || !containsNumber(recovered.QuarantinedIssueNumbers, 100) || !containsNumber(recovered.QuarantinedIssueNumbers, 101) {
		t.Fatalf("quarantined issues = %v, want every mapped plan issue [100 101]", recovered.QuarantinedIssueNumbers)
	}
	if !containsNumber(recovered.Recovery.AffectedIssueNumbers, 100) || !containsNumber(recovered.Recovery.AffectedIssueNumbers, 101) {
		t.Fatalf("recovery audit affected issues = %v, want every mapped plan issue [100 101]", recovered.Recovery.AffectedIssueNumbers)
	}
	if store.active {
		t.Fatal("quarantined legacy operation retained the project active-operation slot")
	}
	if len(writer.blockedBy[101]) != 1 || writer.blockedBy[101][0] != 100 {
		t.Fatalf("recovery removed or changed legacy provider edge: blockedBy[101]=%v", writer.blockedBy[101])
	}
}

func TestRecoverLegacyOperationKeepsMissingHistoryAcrossRetry(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	plan.Nodes = append(plan.Nodes, domain.TrackerDependencyGraphPlanNode{
		Key: "c", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Task C", Body: "third"}, ParentKey: "root",
	})
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)
	first, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || first.State != "published" {
		t.Fatalf("initial apply = %#v err=%v", first, err)
	}

	operation := store.operation[preview.IdempotencyKey]
	operation.State = "needs_repair"
	operation.RepairRequired = true
	operation.GraphVerified = false
	operation.EdgeMutationAttempted = nil
	operation.EdgeMutationHistoryComplete = false
	store.operation[preview.IdempotencyKey] = cloneOperation(operation)
	store.active = true
	// The strand is before the atomic root-registration phase; the current
	// project config therefore has no published root for this operation.
	store.project.Config.TrackerIntake.DependencyRoots = nil
	delete(writer.parents, operation.IssueNumbers["c"])
	writer.children[100] = withoutNumber(writer.children[100], operation.IssueNumbers["c"])

	writer.afterParentWrite = func() { store.project.Config.TrackerIntake.Disabled = true }
	retried, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || retried.State != "needs_repair" {
		t.Fatalf("legacy retry = %#v err=%v; want another incomplete publication", retried, err)
	}
	operation = store.operation[preview.IdempotencyKey]
	if operation.EdgeMutationHistoryComplete || len(operation.EdgeMutationAttempted) != 1 || operation.EdgeMutationAttempted[0] != "parent:c:root" {
		t.Fatalf("retry rewrote legacy attempt history metadata: result=%#v operation=%#v complete=%t attempts=%v", retried, operation, operation.EdgeMutationHistoryComplete, operation.EdgeMutationAttempted)
	}

	store.project.Config.TrackerIntake.Disabled = false
	recovered, err := planner.Recover(context.Background(), "demo", operation.ID, domain.TrackerDependencyGraphRecoveryRequest{
		Action: domain.TrackerDependencyGraphRecoveryQuarantine, ExpectedPlanHash: preview.PlanHash,
		IdempotencyKey: preview.IdempotencyKey, Reason: "legacy history remains incomplete after retry; quarantine every mapped plan issue",
	})
	if err != nil || recovered.State != "quarantined" {
		t.Fatalf("legacy retry recovery = %#v err=%v", recovered, err)
	}
	for _, key := range []string{"root", "a", "b", "c"} {
		if !containsNumber(recovered.QuarantinedIssueNumbers, recovered.IssueNumbers[key]) {
			t.Fatalf("quarantined issues %v omit plan node %q #%d", recovered.QuarantinedIssueNumbers, key, recovered.IssueNumbers[key])
		}
	}
}

func TestApplyResumesNeedsRepairAfterOperatorRepairsProviderFacts(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	writer.rootTitleAfterCreate = "Root changed during apply"
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)

	first, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || first.State != "needs_repair" || !first.RepairRequired {
		t.Fatalf("initial apply = %#v, err=%v; want fenced repair state", first, err)
	}
	if !store.active {
		t.Fatal("needs_repair operation was not kept active and fenced")
	}

	writer.mu.Lock()
	root := writer.issues[100]
	root.Title = "Root"
	writer.issues[100] = root
	writer.mu.Unlock()
	writer.rootTitleAfterCreate = ""

	retried, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || retried.State != "published" || retried.RepairRequired {
		t.Fatalf("reconciled apply = %#v, err=%v; want published", retried, err)
	}
	if store.active {
		t.Fatal("published operation remained active and fenced")
	}
	if writer.createCalls != 2 || len(writer.issues) != 3 || len(store.project.Config.TrackerIntake.DependencyRoots) != 1 {
		t.Fatalf("reconciliation duplicated or failed publication: creates=%d issues=%d roots=%#v", writer.createCalls, len(writer.issues), store.project.Config.TrackerIntake.DependencyRoots)
	}
}

func TestApplyRejectsBlockerClosureDriftWhenResumingNeedsRepairOperation(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	writer.rootTitleAfterCreate = "Root changed during apply"
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)

	first, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || first.State != "needs_repair" || !first.RepairRequired {
		t.Fatalf("initial apply = %#v, err=%v; want fenced repair state", first, err)
	}
	if !store.active {
		t.Fatal("needs_repair operation was not kept active and fenced")
	}

	writer.mu.Lock()
	root := writer.issues[100]
	root.Title = "Root"
	writer.issues[100] = root
	writer.issues[150] = ports.GitHubDependencyIssue{Number: 150, DatabaseID: 1500, Title: "New blocker", State: "open"}
	writer.blockedBy[100] = []int{150}
	writer.blockedBy[150] = []int{161}
	writer.rootTitleAfterCreate = ""
	beforeCreates, beforeParents, beforeBlocked := writer.createCalls, writer.parentWrites, writer.blockedWrites
	writer.mu.Unlock()

	retried, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || retried.State != "needs_repair" || !retried.RepairRequired {
		t.Fatalf("retry after blocker closure drift = %#v, err=%v; want fenced repair state", retried, err)
	}
	writer.mu.Lock()
	afterCreates, afterParents, afterBlocked := writer.createCalls, writer.parentWrites, writer.blockedWrites
	writer.mu.Unlock()
	if afterCreates != beforeCreates || afterParents != beforeParents || afterBlocked != beforeBlocked {
		t.Fatalf("retry wrote to GitHub before rejecting blocker closure drift: creates=%d/%d parents=%d/%d blocked=%d/%d", afterCreates, beforeCreates, afterParents, beforeParents, afterBlocked, beforeBlocked)
	}
	if !store.active || len(store.project.Config.TrackerIntake.DependencyRoots) != 0 {
		t.Fatalf("drifted operation was unfenced or published: active=%t roots=%#v", store.active, store.project.Config.TrackerIntake.DependencyRoots)
	}
}

func TestApplyRejectsUnplannedBlockerClosureDriftAfterOperationCreation(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}

	planner.store = &plannerStoreAfterCreate{
		plannerStoreFake: store,
		afterCreate: func() {
			writer.mu.Lock()
			writer.issues[150] = ports.GitHubDependencyIssue{Number: 150, DatabaseID: 1500, Title: "New blocker", State: "open"}
			writer.issues[160] = ports.GitHubDependencyIssue{Number: 160, DatabaseID: 1600, Title: "Transitive blocker", State: "open"}
			writer.blockedBy[100] = []int{150}
			writer.blockedBy[150] = []int{161}
			writer.mu.Unlock()
		},
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || !result.RepairRequired {
		t.Fatalf("Apply after transitive blocker drift = %#v, err=%v; want needs_repair", result, err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
		t.Fatalf("Apply wrote GitHub after approved blocker closure drift: creates=%d parents=%d blocked=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
	operation, exists := store.operation[preview.IdempotencyKey]
	if !exists || !equalBlockerGraphs(operation.BlockerGraph, map[int][]int{100: {}}) {
		t.Fatalf("durable operation lost the Preview blocker closure: %#v", operation.BlockerGraph)
	}
}

func TestApplyRejectsHistoricalParentDriftAfterOperationCreation(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview before parent drift: %v", err)
	}

	planner.store = &plannerStoreAfterCreate{
		plannerStoreFake: store,
		afterCreate: func() {
			writer.mu.Lock()
			writer.issues[120] = ports.GitHubDependencyIssue{Number: 120, DatabaseID: 1200, Title: "Unexpected parent", State: "open"}
			writer.parents[100] = 120
			writer.children[120] = []int{100}
			writer.mu.Unlock()
		},
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || !result.RepairRequired {
		t.Fatalf("Apply after historical parent drift = %#v, err=%v; want needs_repair", result, err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
		t.Fatalf("Apply wrote GitHub after historical parent drift: creates=%d parents=%d blocked=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
	operation, exists := store.operation[preview.IdempotencyKey]
	if !exists || operation.State != "needs_repair" {
		t.Fatalf("durable operation state = %q, exists=%v; want fenced needs_repair", operation.State, exists)
	}
}

func TestApplyRevalidatesDaemonDefaultTrackerAssignee(t *testing.T) {
	_, store, writer, plan := graphPlannerFixture(t)
	store.project.Config.TrackerIntake.Assignee = ""
	planner, err := NewPlanner(store, writer, domain.ProjectDefaults{TrackerIntakeAssignee: "alice"}, "")
	if err != nil {
		t.Fatal(err)
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview with inherited assignee: %v", err)
	}

	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "published" || result.RepairRequired {
		t.Fatalf("Apply with inherited assignee = %#v, err=%v; want published", result, err)
	}
	if writer.createCalls != 2 || len(store.project.Config.TrackerIntake.DependencyRoots) != 1 {
		t.Fatalf("effective intake publication = creates:%d roots:%#v", writer.createCalls, store.project.Config.TrackerIntake.DependencyRoots)
	}
}

func TestApplyRejectsStaleApprovalBeforeAnyWrites(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	writer.issues[100] = ports.GitHubDependencyIssue{Number: 100, DatabaseID: 1000, Title: "Root changed", State: "open"}
	_, err = planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_APPROVAL_STALE" {
		t.Fatalf("Apply error = %v, want stale approval", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatal("stale approval caused a write")
	}
}

func TestApplyRejectsIdempotencyKeyNotBoundToPreviewBeforeAnyWrites(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)
	request.IdempotencyKey = "dag-different-key-000000000000000000"
	_, err = planner.Apply(context.Background(), "demo", request)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_APPROVAL_STALE" {
		t.Fatalf("Apply error = %v, want approval-key mismatch", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatal("mismatched idempotency key caused a write")
	}
}

func TestPreviewRejectsForeignReferencesCyclesAndInvalidAssignee(t *testing.T) {
	tests := []struct {
		name string
		edit func(*domain.TrackerDependencyGraphPlanRequest, *graphWriterFake)
	}{
		{name: "foreign issue", edit: func(plan *domain.TrackerDependencyGraphPlanRequest, _ *graphWriterFake) {
			plan.Nodes[0].Issue = "other/repo#100"
		}},
		{name: "cycle", edit: func(plan *domain.TrackerDependencyGraphPlanRequest, _ *graphWriterFake) {
			plan.Nodes[0].PrerequisiteKeys = []string{"b"}
		}},
		{name: "invalid assignee", edit: func(_ *domain.TrackerDependencyGraphPlanRequest, writer *graphWriterFake) {
			writer.assigneeValid = false
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			planner, _, writer, plan := graphPlannerFixture(t)
			test.edit(&plan, writer)
			_, err := planner.Preview(context.Background(), "demo", plan)
			if err == nil {
				t.Fatal("Preview unexpectedly accepted invalid plan")
			}
			if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
				t.Fatal("invalid preview caused provider writes")
			}
		})
	}
}

func TestPreviewRejectsNewPrerequisiteOutsideRootSubtree(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "r", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "r", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}},
			{Key: "b", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Child B"}, ParentKey: "r", PrerequisiteKeys: []string{"a"}},
			{Key: "a", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Prerequisite A"}},
		},
	}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" || !strings.Contains(apiError.Message, "projected parent edges") {
		t.Fatalf("Preview error = %v, want new prerequisite-only task rejected for release reachability", err)
	}
	if writer.loginChecks != 0 || writer.assigneeValidations != 0 || writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("unreachable preview reached provider or durable writes: login=%d assignees=%d issues=%d parents=%d blockers=%d operations=%d", writer.loginChecks, writer.assigneeValidations, writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewValidatesReleaseAssigneeBeforeProviderCall(t *testing.T) {
	tests := []struct {
		name  string
		login string
		valid bool
	}{
		{name: "39 characters", login: strings.Repeat("a", 39), valid: true},
		{name: "over 39 characters", login: strings.Repeat("a", 40)},
		{name: "slash", login: "alice/team"},
		{name: "underscore", login: "alice_team"},
		{name: "leading hyphen", login: "-alice"},
		{name: "trailing hyphen", login: "alice-"},
		{name: "consecutive hyphens", login: "alice--team"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			planner, _, writer, plan := graphPlannerFixture(t)
			plan.ReleaseAssignee = test.login
			_, err := planner.Preview(context.Background(), "demo", plan)
			if test.valid {
				if err != nil {
					t.Fatalf("Preview rejected valid boundary login: %v", err)
				}
				if writer.assigneeValidations != 1 {
					t.Fatalf("provider assignee validations = %d, want 1", writer.assigneeValidations)
				}
				return
			}
			var apiError *apierr.Error
			if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
				t.Fatalf("Preview error = %v, want local dependency graph validation error", err)
			}
			if writer.assigneeValidations != 0 {
				t.Fatalf("invalid login reached provider validation %d times", writer.assigneeValidations)
			}
		})
	}
}

func TestApplyValidatesReleaseAssigneeBeforeProviderCall(t *testing.T) {
	planner, _, writer, plan := graphPlannerFixture(t)
	plan.ReleaseAssignee = strings.Repeat("a", 40)
	request := domain.TrackerDependencyGraphApplyRequest{
		Plan: plan, ApprovedProjectID: "demo", IdempotencyKey: "apply-assignee-login-0001",
	}

	_, err := planner.Apply(context.Background(), "demo", request)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Apply error = %v, want local dependency graph validation error", err)
	}
	if writer.loginChecks != 0 || writer.assigneeValidations != 0 {
		t.Fatalf("invalid login reached provider calls: identity=%d assignee=%d", writer.loginChecks, writer.assigneeValidations)
	}
}

func TestPreviewRejectsCycleThroughUnplannedBlockedByIssues(t *testing.T) {
	planner, _, writer, _ := graphPlannerFixture(t)
	writer.issues[120] = ports.GitHubDependencyIssue{Number: 120, DatabaseID: 1200, Title: "Intermediate blocker", State: "open"}
	writer.blockedBy[100] = []int{120}
	writer.blockedBy[120] = []int{100}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#100"}},
	}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want indirect current-cycle rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
		t.Fatal("preview of cyclic graph caused GitHub writes")
	}
}

func TestPreviewRejectsParentCycleThroughUnplannedSubIssues(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.issues[120] = ports.GitHubDependencyIssue{Number: 120, DatabaseID: 1200, Title: "Intermediate", State: "open"}
	writer.issues[150] = ports.GitHubDependencyIssue{Number: 150, DatabaseID: 1500, Title: "Descendant", State: "open"}
	writer.parents[120] = 100
	writer.parents[150] = 120
	writer.parents[100] = 150
	writer.children[100] = []int{120}
	writer.children[120] = []int{150}
	writer.children[150] = []int{100}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#100"}},
	}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want current parent-cycle rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("cyclic preview caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewReturnsStableTopologicalCreationOrderForBranchingPlan(t *testing.T) {
	planner, _, _, _ := graphPlannerFixture(t)
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "z-root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "m-join", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Join"}, ParentKey: "z-root", PrerequisiteKeys: []string{"a-left", "b-right"}},
			{Key: "b-right", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Right"}, ParentKey: "z-root"},
			{Key: "a-left", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Left"}, ParentKey: "z-root"},
			{Key: "z-root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}},
		},
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	want := []string{"z-root", "a-left", "b-right", "m-join"}
	if strings.Join(preview.CreationOrder, ",") != strings.Join(want, ",") {
		t.Fatalf("creation order = %v, want %v", preview.CreationOrder, want)
	}
}

func TestApplyUsesPreviewOrderAndAcceptsNonconsecutiveIssueNumbers(t *testing.T) {
	planner, _, writer, _ := graphPlannerFixture(t)
	writer.createIssueNumbers = []int{200, 207, 230, 300}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "z-root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "m-join", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Join"}, ParentKey: "z-root", PrerequisiteKeys: []string{"a-left", "b-right"}},
			{Key: "b-right", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Right"}, ParentKey: "z-root"},
			{Key: "a-left", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Left"}, ParentKey: "z-root"},
			{Key: "z-root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}},
		},
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "published" {
		t.Fatalf("Apply = %#v, err=%v", result, err)
	}
	wantNumbers := map[string]int{"z-root": 200, "a-left": 207, "b-right": 230, "m-join": 300}
	for key, want := range wantNumbers {
		if result.IssueNumbers[key] != want {
			t.Errorf("issue number for %q = %d, want %d", key, result.IssueNumbers[key], want)
		}
	}
	if writer.parents[207] != 200 || writer.parents[230] != 200 || writer.parents[300] != 200 || !containsNumber(writer.blockedBy[300], 207) || !containsNumber(writer.blockedBy[300], 230) {
		t.Fatalf("branching edges = parents:%v blockers:%v", writer.parents, writer.blockedBy)
	}
}

func TestApplyFencesBackwardMappedEdgeBeforeRelationshipWrites(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.createIssueNumbers = []int{200, 207, 400, 300}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "z-root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "m-join", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Join"}, ParentKey: "z-root", PrerequisiteKeys: []string{"a-left", "b-right"}},
			{Key: "b-right", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Right"}, ParentKey: "z-root"},
			{Key: "a-left", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Left"}, ParentKey: "z-root"},
			{Key: "z-root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root"}},
		},
	}
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	if err != nil || result.State != "needs_repair" || !result.RepairRequired {
		t.Fatalf("Apply = %#v, err=%v; want fenced repair state", result, err)
	}
	if writer.createCalls != 4 || writer.parentWrites != 0 || writer.blockedWrites != 0 {
		t.Fatalf("relationship writes occurred before mapped-order validation: creates=%d parents=%d blocked=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites)
	}
	if !store.active || store.operation[preview.IdempotencyKey].GraphVerified {
		t.Fatalf("invalid mapped order was published or unfenced: active=%t operation=%#v", store.active, store.operation[preview.IdempotencyKey])
	}
}

func TestPreviewRejectsBackwardKnownIssueEdgeBeforeWrites(t *testing.T) {
	for _, test := range []struct {
		name string
		plan domain.TrackerDependencyGraphPlanRequest
	}{
		{
			name: "parent edge",
			plan: domain.TrackerDependencyGraphPlanRequest{
				RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#200"}, {Key: "child", Issue: "#100", ParentKey: "root"}},
			},
		},
		{
			name: "blocked-by edge uses blocker-to-dependent direction",
			plan: domain.TrackerDependencyGraphPlanRequest{
				RootKey: "dependent", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "dependent", Issue: "#100", PrerequisiteKeys: []string{"blocker"}}, {Key: "blocker", Issue: "#200"}},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			planner, store, writer, _ := graphPlannerFixture(t)
			writer.issues[200] = ports.GitHubDependencyIssue{Number: 200, DatabaseID: 2000, Title: "Later issue", State: "open"}
			_, err := planner.Preview(context.Background(), "demo", test.plan)
			if err == nil || !strings.Contains(err.Error(), "must increase GitHub issue numbers") {
				t.Fatalf("Preview error = %v, want backward known edge rejection", err)
			}
			if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
				t.Fatalf("backward known edge caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
			}
		})
	}
}

func TestPreviewRejectsBackwardEdgeInHiddenExistingAncestorPath(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	writer.issues[90] = ports.GitHubDependencyIssue{Number: 90, DatabaseID: 900, Title: "Direct ancestor", State: "open"}
	writer.issues[120] = ports.GitHubDependencyIssue{Number: 120, DatabaseID: 1200, Title: "Hidden ancestor", State: "open"}
	writer.parents[100] = 90
	writer.parents[90] = 120
	_, err := planner.Preview(context.Background(), "demo", plan)
	if err == nil || !strings.Contains(err.Error(), "#120 -> #90 does not increase issue numbers") {
		t.Fatalf("Preview error = %v, want backward hidden-ancestor edge rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("hidden backward edge caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewRejectsMixedHistoricalRelationshipPlan(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.issues[150] = ports.GitHubDependencyIssue{Number: 150, DatabaseID: 1500, Title: "Existing child", State: "open"}
	writer.parents[150] = 100
	writer.children[100] = []int{150}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{
			{Key: "root", Issue: "#100"},
			{Key: "child", Issue: "#150", ParentKey: "root"},
		},
	}
	_, err := planner.Preview(context.Background(), "demo", plan)
	if err == nil || !strings.Contains(err.Error(), "mixed historical graphs are unsupported") {
		t.Fatalf("Preview error = %v, want mixed historical relationship rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("mixed historical plan caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewFailsClosedWhenCurrentSubIssueGraphExceedsBound(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.children[100] = []int{1000}
	for issue := 1000; issue < 1199; issue++ {
		writer.children[issue] = []int{issue + 1}
	}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#100"}},
	}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want bounded parent-path rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatalf("oversized sub-issue scan caused writes: creates=%d parents=%d blocked=%d operations=%d", writer.createCalls, writer.parentWrites, writer.blockedWrites, store.creates)
	}
}

func TestPreviewFailsClosedWhenCurrentBlockedByGraphExceedsBound(t *testing.T) {
	planner, store, writer, _ := graphPlannerFixture(t)
	writer.blockedBy[100] = []int{1000}
	for number := 1000; number < 1200; number++ {
		writer.blockedBy[number] = []int{number + 1}
	}
	plan := domain.TrackerDependencyGraphPlanRequest{
		RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", Issue: "#100"}},
	}

	_, err := planner.Preview(context.Background(), "demo", plan)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
		t.Fatalf("Preview error = %v, want bounded graph rejection", err)
	}
	if writer.createCalls != 0 || writer.parentWrites != 0 || writer.blockedWrites != 0 || store.creates != 0 {
		t.Fatal("preview of oversized current graph caused writes")
	}
}

func TestPreviewEnforcesGitHubSubIssueFanoutLimit(t *testing.T) {
	tests := []struct {
		name                 string
		plannedChildren      int
		wantPreviewRejection bool
	}{
		{name: "new parent reaches GitHub limit", plannedChildren: domain.MaxTrackerDependencySubIssuesPerParent},
		{name: "new parent exceeds GitHub limit", plannedChildren: domain.MaxTrackerDependencySubIssuesPerParent + 1, wantPreviewRejection: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			planner, store, writer, _ := graphPlannerFixture(t)
			plan := domain.TrackerDependencyGraphPlanRequest{
				RootKey: "root", ReleaseAssignee: "alice", CompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
				Nodes: []domain.TrackerDependencyGraphPlanNode{{Key: "root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root task"}}},
			}
			for i := 0; i < test.plannedChildren; i++ {
				child := domain.TrackerDependencyGraphPlanNode{
					Key:       "child-" + strconv.Itoa(i),
					ParentKey: "root",
				}
				child.NewIssue = &domain.TrackerDependencyGraphNewIssue{Title: "Planned child " + strconv.Itoa(i)}
				plan.Nodes = append(plan.Nodes, child)
			}

			_, err := planner.Preview(context.Background(), "demo", plan)
			if test.wantPreviewRejection {
				var apiError *apierr.Error
				if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
					t.Fatalf("Preview error = %v, want fanout rejection", err)
				}
				if store.creates != 0 || writer.createCalls != 0 || writer.parentWrites != 0 {
					t.Fatal("over-limit preview created an operation or mutated GitHub")
				}
				return
			}
			if err != nil {
				t.Fatalf("Preview at or under the GitHub limit failed: %v", err)
			}
		})
	}
}

func TestPreviewReservesSpaceForIssueCreationMarker(t *testing.T) {
	marker := domain.TrackerDependencyGraphIssueCreationMarker(strings.Repeat("0", graphOperationIDBytes*2), "a")
	maxCallerBody := domain.MaxTrackerDependencyIssueBodyBytes - len(marker) - 2
	tests := []struct {
		name          string
		bodyBytes     int
		wantRejection bool
	}{
		{name: "final marked body reaches limit", bodyBytes: maxCallerBody},
		{name: "one byte beyond final limit", bodyBytes: maxCallerBody + 1, wantRejection: true},
		{name: "raw caller body limit leaves no marker room", bodyBytes: domain.MaxTrackerDependencyIssueBodyBytes, wantRejection: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			planner, store, writer, plan := graphPlannerFixture(t)
			plan.Nodes[1].NewIssue.Body = strings.Repeat("x", test.bodyBytes)
			preview, err := planner.Preview(context.Background(), "demo", plan)
			if test.wantRejection {
				var apiError *apierr.Error
				if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_INVALID" {
					t.Fatalf("Preview error = %v, want marker-inclusive body rejection", err)
				}
				if store.creates != 0 || writer.createCalls != 0 || writer.parentWrites != 0 {
					t.Fatal("oversized marked body created an operation or mutated GitHub")
				}
				return
			}
			if err != nil {
				t.Fatalf("Preview at the marker-inclusive body limit: %v", err)
			}
			result, err := planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
			if err != nil || result.State != "published" {
				t.Fatalf("Apply at the marker-inclusive body limit = %#v, err=%v", result, err)
			}
			if got := len(writer.issues[200].Body); got != domain.MaxTrackerDependencyIssueBodyBytes {
				t.Fatalf("created marked body length = %d, want %d", got, domain.MaxTrackerDependencyIssueBodyBytes)
			}
		})
	}
}

func TestApplyRejectsApprovalBoundToAnotherProject(t *testing.T) {
	planner, _, _, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("other", plan, preview)
	_, err = planner.Apply(context.Background(), "demo", request)
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_APPROVAL_PROJECT" {
		t.Fatalf("Apply error = %v, want project-bound approval rejection", err)
	}
}

func approvedApply(project string, plan domain.TrackerDependencyGraphPlanRequest, preview domain.TrackerDependencyGraphPreview) domain.TrackerDependencyGraphApplyRequest {
	return domain.TrackerDependencyGraphApplyRequest{
		Plan: plan, ApprovedProjectID: domain.ProjectID(project), ApprovedIdentity: preview.Identity,
		ApprovedPlanHash: preview.PlanHash, ApprovalToken: preview.ApprovalToken, IdempotencyKey: preview.IdempotencyKey,
	}
}

var _ PlannerStore = (*plannerStoreFake)(nil)
var _ ports.GitHubDependencyGraphWriter = (*graphWriterFake)(nil)
