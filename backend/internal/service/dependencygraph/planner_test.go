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

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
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

func (s *plannerStoreFake) ApproveTrackerDependencyRootManifest(_ context.Context, _ domain.ProjectID, root int, previous, next string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	roots := s.project.Config.TrackerIntake.DependencyRoots
	for i := range roots {
		if roots[i].Issue != root {
			continue
		}
		if roots[i].ApprovedManifestHash != previous {
			return domain.ErrManifestApprovalStale
		}
		roots[i].ApprovedManifestHash = next
		return nil
	}
	return errors.New("not a configured root")
}

func (s *plannerStoreFake) RegisterTrackerDependencyRootManifest(_ context.Context, _ domain.ProjectID, root int, previous *string, next string, defaults domain.ProjectDefaults) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	configured := s.project.Config.TrackerIntake
	if !configured.Enabled || configured.Disabled {
		return false, "", domain.ErrDependencyRootIntakeDisabled
	}
	effective, _ := s.project.Config.EffectiveTrackerIntake(defaults)
	for i := range configured.DependencyRoots {
		if configured.DependencyRoots[i].Issue != root {
			continue
		}
		cur := configured.DependencyRoots[i].ApprovedManifestHash
		if (cur == "" && previous != nil) || (cur != "" && (previous == nil || *previous != cur)) {
			return false, "", domain.ErrManifestApprovalStale
		}
		if cur == next {
			return false, configured.DependencyRoots[i].ReleaseAssignee, nil
		}
		configured.DependencyRoots[i].ApprovedManifestHash = next
		s.project.Config.TrackerIntake = configured
		return true, configured.DependencyRoots[i].ReleaseAssignee, nil
	}
	if previous != nil {
		return false, "", domain.ErrManifestApprovalStale
	}
	if len(configured.DependencyRoots) >= domain.MaxTrackerDependencyRoots {
		return false, "", domain.ErrDependencyRootLimitReached
	}
	assignee, err := domain.ResolveDependencyRootReleaseAssignee(effective)
	if err != nil {
		return false, "", err
	}
	configured.DependencyRoots = append(configured.DependencyRoots, domain.TrackerDependencyRoot{
		Issue:                root,
		ReleaseAssignee:      assignee,
		ApprovedManifestHash: next,
	})
	s.project.Config.TrackerIntake = configured
	return true, assignee, nil
}

func (s *plannerStoreFake) RemoveTrackerDependencyRoot(_ context.Context, _ domain.ProjectID, root int) (bool, string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	roots := s.project.Config.TrackerIntake.DependencyRoots
	filtered := make([]domain.TrackerDependencyRoot, 0, len(roots))
	removed := false
	prev := ""
	for _, r := range roots {
		if r.Issue == root {
			if !removed {
				prev = r.ApprovedManifestHash
			}
			removed = true
			continue
		}
		filtered = append(filtered, r)
	}
	if !removed {
		return false, "", len(roots), nil
	}
	s.project.Config.TrackerIntake.DependencyRoots = filtered
	return true, prev, len(filtered), nil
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
		intake.DependencyRoots = append(intake.DependencyRoots, domain.TrackerDependencyRoot{Issue: root, ReleaseAssignee: operation.Plan.ReleaseAssignee, ApprovedManifestHash: operation.ManifestHash})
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
	nextIssue             int
	createIssueNumbers    []int
	createCalls           int
	nativeCalls           int
	loginChecks           int
	writeAccess           bool
	assigneeValid         bool
	assigneeValidations   int
	ambiguousCreate       bool
	markerSearchErrorOnce bool
	rootTitleAfterCreate  string
	defaultBranch         string
}

func newGraphWriterFake() *graphWriterFake {
	return &graphWriterFake{
		issues:    map[int]ports.GitHubDependencyIssue{100: {Number: 100, DatabaseID: 1000, Title: "Root", State: "open", Body: ""}},
		nextIssue: 200, writeAccess: true, assigneeValid: true, defaultBranch: "main",
	}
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
	completion := ports.GitHubCompletionEvidence{}
	if strings.EqualFold(issue.State, "closed") && strings.EqualFold(issue.StateReason, "completed") {
		completion.Completed = true
		completion.Reason = "closed as completed"
	}
	return ports.GitHubDependencyObservation{Issue: issue, Completion: completion}, nil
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

func (w *graphWriterFake) rootBodyOf(number int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.issues[number].Body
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

func TestPreviewIsReadOnlyAndApprovalBindsFreshProviderFacts(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if preview.Identity != "alice" || preview.Repository != "acme/demo" || preview.PlanHash == "" || preview.IdempotencyKey == "" || preview.ApprovalToken == "" || len(preview.Mutations) != 4 {
		t.Fatalf("preview missing approval or mutations: %#v", preview)
	}
	if writer.createCalls != 0 || store.creates != 0 || len(store.project.Config.TrackerIntake.DependencyRoots) != 0 {
		t.Fatalf("preview had side effects: writes=%d operation=%d roots=%d", writer.createCalls, store.creates, len(store.project.Config.TrackerIntake.DependencyRoots))
	}
	if !planner.verifyToken(preview.ApprovalToken, "demo", "alice", preview.PlanHash, preview.IdempotencyKey) {
		t.Fatal("preview token did not verify")
	}
	if planner.verifyToken(preview.ApprovalToken, "other", "alice", preview.PlanHash, preview.IdempotencyKey) || planner.verifyToken(preview.ApprovalToken, "demo", "bob", preview.PlanHash, preview.IdempotencyKey) || planner.verifyToken(preview.ApprovalToken, "demo", "alice", preview.PlanHash, "dag-another-key") {
		t.Fatal("preview token was not bound to project and identity")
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
	result, err := applyAndPublish(t, planner, writer, "demo", approvedApply("demo", plan, preview))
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
	result, err := applyAndPublish(t, planner, writer, "demo", approvedApply("demo", plan, preview))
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
	newOperation, err := applyAndPublish(t, planner, writer, "demo", approvedApply("demo", newPlan, newPreview))
	if err != nil || newOperation.State != "published" {
		t.Fatalf("new operation after safe cancellation=%#v err=%v", newOperation, err)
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
	newOperation, err := applyAndPublish(t, planner, writer, "demo", approvedApply("demo", newPlan, newPreview))
	if err != nil || newOperation.State != "published" {
		t.Fatalf("new operation after quarantine=%#v err=%v", newOperation, err)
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

	retried, err := applyAndPublish(t, planner, writer, "demo", request)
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

	result, err := applyAndPublish(t, planner, writer, "demo", approvedApply("demo", plan, preview))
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
	if writer.createCalls != 0 || store.creates != 0 {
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
	if writer.createCalls != 0 || store.creates != 0 {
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
			if writer.createCalls != 0 {
				t.Fatal("invalid preview caused provider writes")
			}
		})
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
				if store.creates != 0 || writer.createCalls != 0 {
					t.Fatal("oversized marked body created an operation or mutated GitHub")
				}
				return
			}
			if err != nil {
				t.Fatalf("Preview at the marker-inclusive body limit: %v", err)
			}
			result, err := applyAndPublish(t, planner, writer, "demo", approvedApply("demo", plan, preview))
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

func TestApplyRejectsRootThatAlreadyHasManifest(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	root := writer.issues[100]
	root.Body = "x\n" + dagmanifest.Manifest{Nodes: map[int][]int{}}.Block()
	writer.issues[100] = root
	if _, err := planner.Preview(context.Background(), "demo", plan); err == nil {
		t.Fatal("Preview accepted a root that already carries a manifest")
	}
	if store.creates != 0 || writer.createCalls != 0 {
		t.Fatal("rejected preview had side effects")
	}
}

func TestApplyRejectsStaleApprovalWhenRootBodyChanges(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	root := writer.issues[100]
	root.Body = "edited after preview"
	writer.issues[100] = root
	_, err = planner.Apply(context.Background(), "demo", approvedApply("demo", plan, preview))
	var apiError *apierr.Error
	if !errors.As(err, &apiError) || apiError.Code != "DEPENDENCY_GRAPH_APPROVAL_STALE" {
		t.Fatalf("Apply error = %v, want stale approval", err)
	}
	if writer.createCalls != 0 || store.creates != 0 {
		t.Fatal("stale approval caused a write")
	}
}

func TestPreviewRejectsNestedPlanAndOwnRootPrerequisite(t *testing.T) {
	tests := []struct {
		name string
		edit func(*domain.TrackerDependencyGraphPlanRequest)
	}{
		{name: "nested parent", edit: func(plan *domain.TrackerDependencyGraphPlanRequest) { plan.Nodes[2].ParentKey = "a" }},
		{name: "root prerequisite", edit: func(plan *domain.TrackerDependencyGraphPlanRequest) {
			plan.Nodes[1].PrerequisiteKeys = []string{"root"}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			planner, store, writer, plan := graphPlannerFixture(t)
			test.edit(&plan)
			if _, err := planner.Preview(context.Background(), "demo", plan); err == nil {
				t.Fatal("Preview accepted an unsupported plan shape")
			}
			if store.creates != 0 || writer.createCalls != 0 {
				t.Fatal("rejected preview had side effects")
			}
		})
	}
}

func TestPreviewRejectsProjectedRootBodyOverLimit(t *testing.T) {
	planner, _, writer, plan := graphPlannerFixture(t)
	root := writer.issues[100]
	root.Body = strings.Repeat("p", domain.MaxTrackerDependencyRootBodyBytes)
	writer.issues[100] = root
	if _, err := planner.Preview(context.Background(), "demo", plan); err == nil {
		t.Fatal("Preview accepted a root body that would exceed the limit")
	}
}

func TestPreviewFailsClosedWhenConfiguredRootManifestIsInvalid(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 150, ReleaseAssignee: "alice"}}
	writer.issues[150] = ports.GitHubDependencyIssue{Number: 150, DatabaseID: 1500, Title: "Other root", State: "open", Body: "no manifest here"}
	if _, err := planner.Preview(context.Background(), "demo", plan); err == nil {
		t.Fatal("Preview measured capacity past a configured root with no valid manifest")
	}
}

// applyAndPublish applies, and when the operation waits for a human to add the
// manifest to an existing root, performs that edit and retries once.
func applyAndPublish(t *testing.T, planner *Planner, writer *graphWriterFake, project string, request domain.TrackerDependencyGraphApplyRequest) (domain.TrackerDependencyGraphOperationResult, error) {
	t.Helper()
	result, err := planner.Apply(context.Background(), domain.ProjectID(project), request)
	if err == nil && result.State == "applying" && result.ManifestBlock != "" {
		humanAddsManifest(writer, result.IssueNumbers["root"], result.ManifestBlock)
		result, err = planner.Apply(context.Background(), domain.ProjectID(project), request)
	}
	return result, err
}

// humanAddsManifest simulates the operator editing the root body.
func humanAddsManifest(writer *graphWriterFake, root int, block string) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	issue := writer.issues[root]
	issue.Body += "\n" + block + "\n"
	writer.issues[root] = issue
}

// newRootPlan makes the plan's root an issue AO creates itself, the only case
// in which AO writes a root body.
func newRootPlan(plan domain.TrackerDependencyGraphPlanRequest) domain.TrackerDependencyGraphPlanRequest {
	plan.Nodes[0] = domain.TrackerDependencyGraphPlanNode{Key: "root", NewIssue: &domain.TrackerDependencyGraphNewIssue{Title: "Root", Body: "Created root prose."}}
	return plan
}

func TestApplyNeverWritesAnExistingRootBodyAndPublishesAfterHumanEdit(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	prose := "Pipeline overview written by a human.\n\n- keep this line\n"
	root := writer.issues[100]
	root.Body = prose
	writer.issues[100] = root
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Manifest.Schema != dagmanifest.SchemaV1 || preview.Manifest.Members != 2 || preview.Manifest.Edges != 1 || preview.Manifest.RootBodySha256 == "" {
		t.Fatalf("manifest preview = %#v", preview.Manifest)
	}
	request := approvedApply("demo", plan, preview)
	first, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || first.State != "applying" || first.RepairRequired || first.ManifestBlock == "" {
		t.Fatalf("first apply = %#v err=%v, want applying with a manifest block", first, err)
	}
	if writer.rootBodyOf(100) != prose || len(store.project.Config.TrackerIntake.DependencyRoots) != 0 || !store.active {
		t.Fatalf("AO changed a human-authored root body or released the fence: body=%q", writer.rootBodyOf(100))
	}
	// A prose-only edit is not publication; the operation keeps waiting.
	humanEdit := prose + "A human edits prose first.\n"
	writer.mu.Lock()
	r := writer.issues[100]
	r.Body = humanEdit
	writer.issues[100] = r
	writer.mu.Unlock()
	waiting, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || waiting.State != "applying" || waiting.RepairRequired {
		t.Fatalf("prose-only edit = %#v err=%v", waiting, err)
	}
	humanAddsManifest(writer, 100, first.ManifestBlock)
	result, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || result.State != "published" || result.ManifestBlock != "" {
		t.Fatalf("apply after human edit = %#v err=%v", result, err)
	}
	a, b := result.IssueNumbers["a"], result.IssueNumbers["b"]
	body := writer.rootBodyOf(100)
	if !strings.HasPrefix(body, humanEdit) {
		t.Fatalf("human prose lost:\n%s", body)
	}
	manifest, err := dagmanifest.Extract(body, 100)
	if err != nil || len(manifest.Nodes) != 2 || len(manifest.Nodes[a]) != 0 || len(manifest.Nodes[b]) != 1 || manifest.Nodes[b][0] != a {
		t.Fatalf("manifest = %#v err=%v", manifest, err)
	}
	if writer.createCalls != 2 || writer.nativeCalls != 0 || len(writer.issues[a].Assignees) != 0 || len(writer.issues[b].Assignees) != 0 {
		t.Fatalf("writes = creates:%d native:%d", writer.createCalls, writer.nativeCalls)
	}
	if got := store.project.Config.TrackerIntake.DependencyRoots; len(got) != 1 || got[0].ApprovedManifestHash != manifest.Hash() {
		t.Fatalf("published root must pin the owner-approved manifest revision %s, got %#v", manifest.Hash(), got)
	}
	if len(store.project.Config.TrackerIntake.DependencyRoots) != 1 || store.project.Config.TrackerIntake.DependencyRoots[0].Issue != 100 || store.project.Config.SessionPrefix != "keep-me" || store.active {
		t.Fatalf("root config publication wrong: %#v active=%t", store.project.Config, store.active)
	}
	restarted, err := NewPlanner(store, writer, domain.ProjectDefaults{}, "")
	if err != nil {
		t.Fatal(err)
	}
	request.ApprovalToken = "expired-after-restart"
	retried, err := restarted.Apply(context.Background(), "demo", request)
	if err != nil || retried.State != "published" || writer.createCalls != 2 {
		t.Fatalf("idempotent retry = %#v err=%v", retried, err)
	}
}

func TestApplyExistingRootWithDifferentManifestAddedNeedsRepair(t *testing.T) {
	planner, _, writer, plan := graphPlannerFixture(t)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)
	first, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || first.State != "applying" {
		t.Fatalf("first apply = %#v err=%v", first, err)
	}
	humanAddsManifest(writer, 100, dagmanifest.Manifest{Nodes: map[int][]int{999: {}}}.Block())
	result, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || result.State != "needs_repair" {
		t.Fatalf("wrong manifest = %#v err=%v, want needs_repair", result, err)
	}
}

func TestPreviewCountsCrossRootClosureAgainstProjectBound(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	setRoot := func(root int, manifest dagmanifest.Manifest) {
		writer.issues[root] = ports.GitHubDependencyIssue{Number: root, DatabaseID: int64(root * 10), Title: "Root", State: "open", Body: manifest.Block()}
	}
	// Root B: a 150-issue chain; its tail is the shared external.
	b := dagmanifest.Manifest{Nodes: map[int][]int{}}
	for i := 0; i < 150; i++ {
		if i == 0 {
			b.Nodes[20001] = []int{}
			continue
		}
		b.Nodes[20001+i] = []int{20000 + i}
	}
	tail := 20150
	setRoot(2000, b)
	for _, root := range []int{1000, 3000} {
		m := dagmanifest.Manifest{Nodes: map[int][]int{}, External: []int{tail}}
		first := root*10 + 1
		for i := 0; i < 300; i++ {
			m.Nodes[first+i] = []int{}
		}
		m.Nodes[first] = []int{tail}
		setRoot(root, m)
	}
	store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{
		{Issue: 1000, ReleaseAssignee: "alice"}, {Issue: 2000, ReleaseAssignee: "alice"}, {Issue: 3000, ReleaseAssignee: "alice"},
	}
	// Declared nodes: 302 + 151 + 302 = 755, plus the plan; the observed
	// closures are 451 + 151 + 451 = 1053 before the plan is added.
	_, err := planner.Preview(context.Background(), "demo", plan)
	if err == nil || !strings.Contains(err.Error(), "issues per project") {
		t.Fatalf("Preview = %v, want a resolver-bounds rejection counting cross-root closure", err)
	}
	if store.creates != 0 || writer.createCalls != 0 {
		t.Fatal("rejected preview had side effects")
	}
}

// Even a root AO created itself is published by a human edit: AO has no body
// write capability at all, so no read-modify-write can lose a concurrent edit.
func TestApplyPublishesACreatedRootOnlyAfterTheOperatorAddsTheManifest(t *testing.T) {
	planner, store, writer, plan := graphPlannerFixture(t)
	plan = newRootPlan(plan)
	preview, err := planner.Preview(context.Background(), "demo", plan)
	if err != nil {
		t.Fatal(err)
	}
	request := approvedApply("demo", plan, preview)
	first, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || first.State != "applying" || first.RepairRequired || first.ManifestBlock == "" || !store.active || len(store.project.Config.TrackerIntake.DependencyRoots) != 0 {
		t.Fatalf("first apply = %#v err=%v active=%t", first, err, store.active)
	}
	rootNumber := first.IssueNumbers["root"]
	created := writer.rootBodyOf(rootNumber)
	// The operator edits the created root, replacing the body wholesale (AO's
	// marker comment included) with their own text and the manifest block.
	humanBody := "Rewritten by a human.\n\n" + first.ManifestBlock + "\n"
	writer.mu.Lock()
	issue := writer.issues[rootNumber]
	issue.Body = humanBody
	writer.issues[rootNumber] = issue
	writer.mu.Unlock()
	result, err := planner.Apply(context.Background(), "demo", request)
	if err != nil || result.State != "published" || result.ManifestBlock != "" {
		t.Fatalf("apply after human edit = %#v err=%v", result, err)
	}
	if writer.rootBodyOf(rootNumber) != humanBody || created == humanBody {
		t.Fatalf("AO changed the root body: %q", writer.rootBodyOf(rootNumber))
	}
	if len(store.project.Config.TrackerIntake.DependencyRoots) != 1 || store.active || writer.createCalls != 3 {
		t.Fatalf("roots=%v active=%t creates=%d", store.project.Config.TrackerIntake.DependencyRoots, store.active, writer.createCalls)
	}
}

// --- owner approval of a root's manifest revision ---------------------------

func approvalPlannerFixture(t *testing.T, served dagmanifest.Manifest, approved string) (*Planner, *plannerStoreFake, *graphWriterFake) {
	t.Helper()
	planner, store, writer, _ := graphPlannerFixture(t)
	store.project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice", ApprovedManifestHash: approved}}
	setRootManifest(t, writer, served)
	return planner, store, writer
}

func setRootManifest(t *testing.T, writer *graphWriterFake, m dagmanifest.Manifest) {
	t.Helper()
	body, err := dagmanifest.Embed("Pipeline root prose.\n", m)
	if err != nil {
		t.Fatal(err)
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()
	issue := writer.issues[100]
	issue.Body = body
	writer.issues[100] = issue
}

func approvalRequest(preview domain.TrackerDependencyManifestApproval) domain.TrackerDependencyManifestApprovalRequest {
	return domain.TrackerDependencyManifestApprovalRequest{
		Root: preview.Root, ManifestHash: preview.ManifestHash, PreviousHash: preview.PreviousHash,
		ApprovedIdentity: preview.Identity, ApprovalToken: preview.ApprovalToken,
	}
}

func configuredApproval(store *plannerStoreFake) string {
	return store.project.Config.TrackerIntake.DependencyRoots[0].ApprovedManifestHash
}

func TestManifestApprovalRecordsInitialRevisionWithoutWritingGitHub(t *testing.T) {
	m := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}}
	planner, store, writer := approvalPlannerFixture(t, m, "")
	bodyBefore := writer.rootBodyOf(100)
	preview, err := planner.PreviewManifestApproval(context.Background(), "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100})
	if err != nil {
		t.Fatal(err)
	}
	if preview.ManifestHash != m.Hash() || preview.PreviousHash != "" || preview.Approved || preview.Nodes != 2 || preview.Edges != 1 || !strings.Contains(preview.ManifestBlock, dagmanifest.BeginMarker) || preview.ApprovalToken == "" {
		t.Fatalf("preview = %#v", preview)
	}
	if configuredApproval(store) != "" {
		t.Fatal("preview must not approve anything")
	}
	approved, err := planner.ApproveManifest(context.Background(), "demo", approvalRequest(preview))
	if err != nil || !approved.Approved {
		t.Fatalf("approve = %#v err=%v", approved, err)
	}
	if configuredApproval(store) != m.Hash() {
		t.Fatalf("configured approval = %q, want %q", configuredApproval(store), m.Hash())
	}
	if writer.rootBodyOf(100) != bodyBefore || writer.createCalls != 0 {
		t.Fatal("approval wrote to GitHub")
	}
}

func TestManifestApprovalRequiresExactRevisionTransitionAndIdentity(t *testing.T) {
	first := dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}
	second := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}}
	ctx := context.Background()
	planner, store, writer := approvalPlannerFixture(t, first, "")

	// An edit after preview must not be approved by the earlier review.
	preview, err := planner.PreviewManifestApproval(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100})
	if err != nil {
		t.Fatal(err)
	}
	setRootManifest(t, writer, second)
	if _, err := planner.ApproveManifest(ctx, "demo", approvalRequest(preview)); err == nil {
		t.Fatal("approved a revision different from the one in the root body")
	}
	if configuredApproval(store) != "" {
		t.Fatal("stale approval was recorded")
	}

	// A forged hash, another identity, and a plan-approval token are rejected.
	current, err := planner.PreviewManifestApproval(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100})
	if err != nil {
		t.Fatal(err)
	}
	forged := approvalRequest(current)
	forged.ManifestHash = first.Hash()
	if _, err := planner.ApproveManifest(ctx, "demo", forged); err == nil {
		t.Fatal("token bound to a different hash was accepted")
	}
	other := approvalRequest(current)
	other.ApprovedIdentity = "mallory"
	if _, err := planner.ApproveManifest(ctx, "demo", other); err == nil {
		t.Fatal("approval by a different identity was accepted")
	}
	planToken, err := planner.signClaims(approvalClaims{ProjectID: "demo", Identity: current.Identity, PlanHash: current.ManifestHash, IdempotencyKey: manifestApprovalKey, ExpiresAt: planner.clock().Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	replay := approvalRequest(current)
	replay.ApprovalToken = planToken
	if _, err := planner.ApproveManifest(ctx, "demo", replay); err == nil {
		t.Fatal("a token not bound to the manifest transition was accepted")
	}
	if configuredApproval(store) != "" {
		t.Fatal("a rejected approval changed the configuration")
	}

	// The legitimate approval works, and then a revision change needs a new
	// approval bound to (previous -> next).
	if _, err := planner.ApproveManifest(ctx, "demo", approvalRequest(current)); err != nil {
		t.Fatal(err)
	}
	third := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}, 103: {}}}
	setRootManifest(t, writer, third)
	next, err := planner.PreviewManifestApproval(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100})
	if err != nil || next.PreviousHash != second.Hash() || next.ManifestHash != third.Hash() {
		t.Fatalf("transition preview = %#v err=%v", next, err)
	}
	// Someone else changes the approved revision first: this approval is stale.
	store.mu.Lock()
	store.project.Config.TrackerIntake.DependencyRoots[0].ApprovedManifestHash = first.Hash()
	store.mu.Unlock()
	if _, err := planner.ApproveManifest(ctx, "demo", approvalRequest(next)); err == nil {
		t.Fatal("approval made from an out-of-date previous revision was accepted")
	}
	store.mu.Lock()
	store.project.Config.TrackerIntake.DependencyRoots[0].ApprovedManifestHash = second.Hash()
	store.mu.Unlock()
	if _, err := planner.ApproveManifest(ctx, "demo", approvalRequest(next)); err != nil {
		t.Fatalf("approved transition rejected: %v", err)
	}
	if configuredApproval(store) != third.Hash() {
		t.Fatalf("configured approval = %q, want the approved transition", configuredApproval(store))
	}
}

func TestManifestApprovalRejectsUnconfiguredRootsAndInvalidManifests(t *testing.T) {
	ctx := context.Background()
	planner, _, writer := approvalPlannerFixture(t, dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}, "")
	if _, err := planner.PreviewManifestApproval(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 555}); err == nil {
		t.Fatal("previewed a root that is not configured")
	}
	writer.mu.Lock()
	issue := writer.issues[100]
	issue.Body = "no manifest here"
	writer.issues[100] = issue
	writer.mu.Unlock()
	if _, err := planner.PreviewManifestApproval(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100}); err == nil {
		t.Fatal("previewed a root without a valid manifest")
	}
	if _, err := planner.ApproveManifest(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100, ManifestHash: "short"}); err == nil {
		t.Fatal("accepted a malformed hash")
	}
}

func TestRegisterRootManifestLifecycleCASDryRunAndIdempotency(t *testing.T) {
	ctx := context.Background()
	first := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}}
	second := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}, 103: {102}}}
	planner, store, writer := approvalPlannerFixture(t, first, "")
	// Start with no configured roots to test first registration end-to-end.
	store.mu.Lock()
	store.project.Config.TrackerIntake.DependencyRoots = nil
	store.project.Config.TrackerIntake.Assignee = "*"
	store.mu.Unlock()
	if _, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash: first.Hash(),
		DryRun:               true,
	}); apiErrKind(err) != apierr.KindInvalid {
		t.Fatalf("wildcard-only assignee err=%v kind=%v, want KindInvalid", err, apiErrKind(err))
	}
	store.mu.Lock()
	store.project.Config.TrackerIntake.Assignee = "alice"
	store.mu.Unlock()
	rescans := 0
	planner.SetRescanTrigger(func() bool {
		rescans++
		return true
	})

	// Dry-run validates and reports would-change without mutating store or triggering rescan.
	dry, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash: first.Hash(),
		DryRun:               true,
	})
	if err != nil {
		t.Fatalf("dryRun register: %v", err)
	}
	if !dry.DryRun || !dry.Changed || dry.PreviousApprovedManifestHash != nil || dry.ApprovedManifestHash != first.Hash() || dry.Nodes != 2 || dry.Edges != 1 || dry.RescanTriggered {
		t.Fatalf("dryRun result = %#v", dry)
	}
	if len(store.project.Config.TrackerIntake.DependencyRoots) != 0 || rescans != 0 {
		t.Fatalf("dryRun mutated state or triggered rescan: roots=%#v rescans=%d", store.project.Config.TrackerIntake.DependencyRoots, rescans)
	}

	// First registration with matching hash succeeds and triggers rescan.
	reg, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash: first.Hash(),
	})
	if err != nil {
		t.Fatalf("first register: %v", err)
	}
	if !reg.Changed || reg.DryRun || reg.PreviousApprovedManifestHash != nil || reg.ApprovedManifestHash != first.Hash() || !reg.RescanTriggered || rescans != 1 {
		t.Fatalf("first register result = %#v rescans=%d", reg, rescans)
	}

	// Hash parity with ApproveManifest / dagmanifest.Hash().
	preview, err := planner.PreviewManifestApproval(ctx, "demo", domain.TrackerDependencyManifestApprovalRequest{Root: 100})
	if err != nil || preview.ManifestHash != reg.ApprovedManifestHash || !preview.Approved {
		t.Fatalf("parity check preview=%#v err=%v", preview, err)
	}

	// Re-registering the same hash with matching previous is a no-op with changed=false.
	prevFirst := first.Hash()
	noop, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash:                 first.Hash(),
		ExpectedPreviousApprovedManifestHash: &prevFirst,
	})
	if err != nil || noop.Changed || noop.RescanTriggered || noop.PreviousApprovedManifestHash == nil || *noop.PreviousApprovedManifestHash != first.Hash() || rescans != 1 {
		t.Fatalf("noop result=%#v err=%v rescans=%d", noop, err, rescans)
	}

	// Missing previous hash on an already-approved root returns 409.
	if _, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash: first.Hash(),
	}); apiErrKind(err) != apierr.KindConflict {
		t.Fatalf("missing previous hash err=%v kind=%v, want KindConflict", err, apiErrKind(err))
	}

	// Body manifest hash mismatch returns 409 and leaves approved hash untouched.
	setRootManifest(t, writer, second)
	if _, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash:                 first.Hash(),
		ExpectedPreviousApprovedManifestHash: &prevFirst,
	}); apiErrKind(err) != apierr.KindConflict {
		t.Fatalf("body hash mismatch err=%v kind=%v, want KindConflict", err, apiErrKind(err))
	}
	if configuredApproval(store) != first.Hash() {
		t.Fatalf("mismatch mutated approved hash to %q", configuredApproval(store))
	}

	// Update with stale previous returns 409 and leaves approved hash untouched.
	stale := strings.Repeat("c", 64)
	if _, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash:                 second.Hash(),
		ExpectedPreviousApprovedManifestHash: &stale,
	}); apiErrKind(err) != apierr.KindConflict {
		t.Fatalf("stale previous err=%v kind=%v, want KindConflict", err, apiErrKind(err))
	}
	if configuredApproval(store) != first.Hash() {
		t.Fatalf("stale previous mutated approved hash to %q", configuredApproval(store))
	}

	// Valid update transitions first -> second and triggers rescan.
	upd, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash:                 second.Hash(),
		ExpectedPreviousApprovedManifestHash: &prevFirst,
	})
	if err != nil {
		t.Fatalf("update register: %v", err)
	}
	if !upd.Changed || upd.PreviousApprovedManifestHash == nil || *upd.PreviousApprovedManifestHash != first.Hash() || upd.ApprovedManifestHash != second.Hash() || upd.Nodes != 3 || upd.Edges != 2 || !upd.RescanTriggered || rescans != 2 {
		t.Fatalf("update result=%#v rescans=%d", upd, rescans)
	}

	// Empty string previous hash is rejected with 400 (never defaulted to nil).
	empty := ""
	if _, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
		ExpectedManifestHash:                 second.Hash(),
		ExpectedPreviousApprovedManifestHash: &empty,
	}); apiErrKind(err) != apierr.KindInvalid {
		t.Fatalf("empty previous hash err=%v kind=%v, want KindInvalid", err, apiErrKind(err))
	}
}

func apiErrKind(err error) apierr.Kind {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		return apiErr.Kind
	}
	return apierr.KindInternal
}

func TestRegisterRootManifestRejectsInvalidBodiesWithoutMutation(t *testing.T) {
	ctx := context.Background()
	valid := dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}
	planner, store, writer := approvalPlannerFixture(t, valid, valid.Hash())
	prev := valid.Hash()
	badBodies := map[string]string{
		"missing":         "no manifest block here",
		"duplicated":      valid.Block() + "\n" + valid.Block(),
		"malformed":       "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes: bad\n```\n<!-- ao-dag:end -->",
		"cyclic":          "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  101: [102]\n  102: [101]\n```\n<!-- ao-dag:end -->",
		"undeclared_edge": "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  101: [999]\n```\n<!-- ao-dag:end -->",
		"root_as_node":    "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  100: []\n```\n<!-- ao-dag:end -->",
	}
	for name, body := range badBodies {
		t.Run(name, func(t *testing.T) {
			writer.mu.Lock()
			issue := writer.issues[100]
			issue.Body = body
			writer.issues[100] = issue
			writer.mu.Unlock()
			_, err := planner.RegisterRootManifest(ctx, "demo", 100, domain.TrackerDependencyRootRegisterRequest{
				ExpectedManifestHash:                 valid.Hash(),
				ExpectedPreviousApprovedManifestHash: &prev,
			})
			if apiErrKind(err) != apierr.KindInvalid {
				t.Fatalf("%s: err=%v kind=%v, want KindInvalid", name, err, apiErrKind(err))
			}
			if configuredApproval(store) != valid.Hash() {
				t.Fatalf("%s: mutated approved hash to %q", name, configuredApproval(store))
			}
		})
	}
}

func TestRemoveRootClearsConfigApprovalAndTriggersRescanWithoutDispatch(t *testing.T) {
	ctx := context.Background()
	valid := dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}}
	planner, store, writer := approvalPlannerFixture(t, valid, valid.Hash())
	// Seed a second root (simulating a broken PR root #177) so we verify only #177 is removed.
	store.mu.Lock()
	store.project.Config.TrackerIntake.DependencyRoots = append(store.project.Config.TrackerIntake.DependencyRoots, domain.TrackerDependencyRoot{
		Issue:           177,
		ReleaseAssignee: "alice",
	})
	store.mu.Unlock()
	rescans := 0
	planner.SetRescanTrigger(func() bool { rescans++; return true })

	// Remove unapproved root #177.
	res, err := planner.RemoveRoot(ctx, "demo", 177)
	if err != nil {
		t.Fatalf("RemoveRoot #177: %v", err)
	}
	if !res.Removed || res.Root != 177 || res.PreviousApprovedManifestHash != nil || res.RemainingRoots != 1 || !res.RescanTriggered || rescans != 1 {
		t.Fatalf("remove #177 result = %#v rescans=%d", res, rescans)
	}
	// Removing #177 again reports not configured and changes nothing.
	again, err := planner.RemoveRoot(ctx, "demo", 177)
	if err != nil || again.Removed || again.RemainingRoots != 1 || again.RescanTriggered || rescans != 1 {
		t.Fatalf("second remove #177 = %#v rescans=%d err=%v, want not configured", again, rescans, err)
	}

	// Remove approved root #100 (which has member issues #101 and #102 — simulating in-flight members).
	// Removing a root clears its approval record and leaves member issues/sessions untouched with zero GitHub writes.
	res100, err := planner.RemoveRoot(ctx, "demo", 100)
	if err != nil {
		t.Fatalf("RemoveRoot #100: %v", err)
	}
	if !res100.Removed || res100.Root != 100 || res100.PreviousApprovedManifestHash == nil || *res100.PreviousApprovedManifestHash != valid.Hash() || res100.RemainingRoots != 0 || !res100.RescanTriggered || rescans != 2 {
		t.Fatalf("remove #100 result = %#v rescans=%d", res100, rescans)
	}
	store.mu.Lock()
	remainingRoots := len(store.project.Config.TrackerIntake.DependencyRoots)
	store.mu.Unlock()
	if remainingRoots != 0 {
		t.Fatalf("roots still present after remove: %d", remainingRoots)
	}
	if writer.createCalls != 0 || writer.nativeCalls != 0 {
		t.Fatalf("RemoveRoot performed unexpected GitHub writes: create=%d native=%d", writer.createCalls, writer.nativeCalls)
	}
}
