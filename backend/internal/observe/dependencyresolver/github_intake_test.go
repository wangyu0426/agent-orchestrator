package dependencyresolver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	githubtracker "github.com/aoagents/agent-orchestrator/backend/internal/adapters/tracker/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestPollReleasesPoRDownstreamAfterUpstreamPRMergeDespiteInformationalMention(t *testing.T) {
	fixture := &porChainGitHubFixture{assignees: map[int][]string{}}
	tracker, server := newPoRFixtureTracker(t, fixture)
	defer server.Close()
	project := approvePoRProject(poRDependencyProject(), tracker)

	// Use the real adapter under the resolver by constructing its provider
	// resolver directly; this fixture covers the timeline and release path end
	// to end rather than substituting completion evidence in a fake tracker.
	var logs bytes.Buffer
	observer := New(resolverFake{tracker: tracker}, &resolverFakeStore{projects: []domain.ProjectRecord{project}}, Config{
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	check := func(issue int) Result {
		t.Helper()
		result, err := checkPoRAdmission(tracker, issue, nil, domain.TrackerNoPRCompletionNever)
		if err != nil {
			t.Fatalf("CheckAdmissionWithPolicy #%d: %v", issue, err)
		}
		return result
	}

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("pre-merge Poll: %v", err)
	}
	for issue, want := range map[int]State{217: StateRunning, 218: StateBlocked, 219: StateBlocked} {
		if got := check(issue); got.State != want {
			t.Fatalf("pre-merge admission #%d = %+v, want %s", issue, got, want)
		}
	}
	if fixture.assignmentCalls != 0 {
		t.Fatalf("pre-merge assignment calls = %d, want none", fixture.assignmentCalls)
	}

	fixture.merged = true
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("post-merge Poll: %v", err)
	}
	for issue, want := range map[int]State{217: StateDone, 218: StateReady, 219: StateBlocked} {
		if got := check(issue); got.State != want {
			t.Fatalf("post-merge admission #%d = %+v, want %s", issue, got, want)
		}
	}
	if fixture.assignmentCalls != 1 || !equalInts(fixture.assignedIssues, []int{218}) {
		t.Fatalf("post-merge assignment calls=%d issues=%v, want #218 released once; logs: %s", fixture.assignmentCalls, fixture.assignedIssues, logs.String())
	}

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatalf("repeated post-merge Poll: %v", err)
	}
	if fixture.assignmentCalls != 1 || !equalInts(fixture.assignedIssues, []int{218}) {
		t.Fatalf("repeated poll assignment calls=%d issues=%v, want idempotent #218 release", fixture.assignmentCalls, fixture.assignedIssues)
	}
	if fixture.nativeCalls != 0 {
		t.Fatalf("native sub-issue/blocked-by/parent requests = %d, want none: the root manifest is the only graph source", fixture.nativeCalls)
	}
}

func TestInformationalPRDoesNotHideIndependentActiveIssueOrNoPRPolicy(t *testing.T) {
	t.Run("active session remains running", func(t *testing.T) {
		fixture := &porChainGitHubFixture{merged: true, assignees: map[int][]string{}}
		tracker, server := newPoRFixtureTracker(t, fixture)
		defer server.Close()
		project := approvePoRProject(poRDependencyProject(), tracker)
		store := &resolverFakeStore{
			projects: []domain.ProjectRecord{project},
			sessions: []domain.SessionRecord{{ID: "active-218", IssueID: "github:yuworker/path-of-reasoning#218"}},
		}
		observer := New(resolverFake{tracker: tracker}, store, Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err := observer.Poll(context.Background()); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		if fixture.assignmentCalls != 0 {
			t.Fatalf("assignment calls = %d, want active issue #218 left alone", fixture.assignmentCalls)
		}
		result, err := checkPoRAdmission(tracker, 218, ActiveIssueKeys(store.sessions), domain.TrackerNoPRCompletionNever)
		if err != nil {
			t.Fatalf("CheckAdmissionWithPolicy: %v", err)
		}
		if result.State != StateRunning {
			t.Fatalf("admission = %+v, want independently active issue RUNNING", result)
		}
	})

	t.Run("informational PR does not bypass no-PR never policy", func(t *testing.T) {
		fixture := &porChainGitHubFixture{merged: true, closed218: true, assignees: map[int][]string{}}
		tracker, server := newPoRFixtureTracker(t, fixture)
		defer server.Close()
		result, err := checkPoRAdmission(tracker, 218, nil, domain.TrackerNoPRCompletionNever)
		if err != nil {
			t.Fatalf("CheckAdmissionWithPolicy: %v", err)
		}
		if result.State != StateError || !strings.Contains(result.Reason, "no-PR completion is disabled") {
			t.Fatalf("admission = %+v, want closed informational-reference issue rejected under never policy", result)
		}
	})
}

// servedRootHash is the hash of the manifest a real adapter currently serves
// for a root: the fixture owner approves exactly that revision.
func servedRootHash(tracker ports.GitHubDependencyTracker, repo domain.TrackerRepo, root int) string {
	issue, err := tracker.GetDependencyIssue(context.Background(), repo, root)
	if err != nil {
		return ""
	}
	manifest, err := dagmanifest.Extract(issue.Body, root)
	if err != nil {
		return ""
	}
	return manifest.Hash()
}

func approvePoRProject(project domain.ProjectRecord, tracker ports.GitHubDependencyTracker) domain.ProjectRecord {
	roots := append([]domain.TrackerDependencyRoot(nil), project.Config.TrackerIntake.DependencyRoots...)
	for i := range roots {
		roots[i].ApprovedManifestHash = servedRootHash(tracker, testRepoFor("yuworker/path-of-reasoning"), roots[i].Issue)
	}
	project.Config.TrackerIntake.DependencyRoots = roots
	return project
}

func checkPoRAdmission(tracker *githubtracker.Tracker, issue int, active map[string]bool, policy domain.TrackerNoPRCompletionPolicy) (Result, error) {
	repo := testRepoFor("yuworker/path-of-reasoning")
	manifests, err := ReadManifests(context.Background(), tracker, repo, []domain.TrackerDependencyRoot{{Issue: 213, ApprovedManifestHash: servedRootHash(tracker, repo, 213)}})
	if err != nil {
		return Result{}, err
	}
	return CheckAdmissionWithPolicy(context.Background(), tracker, repo, manifests, issue, "main", active, policy)
}

func newPoRFixtureTracker(t *testing.T, fixture *porChainGitHubFixture) (*githubtracker.Tracker, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	tracker, err := githubtracker.New(githubtracker.Options{
		Token:      githubtracker.StaticTokenSource("test-token"),
		HTTPClient: server.Client(),
		BaseURL:    server.URL,
	})
	if err != nil {
		server.Close()
		t.Fatalf("create GitHub tracker: %v", err)
	}
	return tracker, server
}

func poRDependencyProject() domain.ProjectRecord {
	project := dependencyProject()
	project.RepoOriginURL = "https://github.com/yuworker/path-of-reasoning.git"
	project.Config.TrackerIntake.Assignee = "wangyu0426"
	project.Config.TrackerIntake.DependencyRoots = []domain.TrackerDependencyRoot{{Issue: 213, ReleaseAssignee: "wangyu0426"}}
	project.Config.TrackerIntake.NoPRCompletionPolicy = domain.TrackerNoPRCompletionNever
	return project
}

func testRepoFor(repository string) domain.TrackerRepo {
	return domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: repository}
}

type porChainGitHubFixture struct {
	merged          bool
	closed218       bool
	assignees       map[int][]string
	assignmentCalls int
	assignedIssues  []int
	nativeCalls     int
}

// poRManifestBody is root #213's body: prose plus the ao-dag manifest that
// reproduces the former native topology (#218 after #217, #219 after #218).
const poRManifestBody = "# PoR milestone\n\nProse mentioning #218 and Depends on #219 is not metadata.\n\n" +
	"<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  217: []\n  218: [217]\n  219: [218]\n```\n<!-- ao-dag:end -->\n"

func (f *porChainGitHubFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 || parts[0] != "repos" || parts[1] != "yuworker" || parts[2] != "path-of-reasoning" {
		http.NotFound(w, r)
		return
	}
	if parts[3] == "assignees" && len(parts) == 5 && r.Method == http.MethodGet {
		writePoRFixtureJSON(w, map[string]any{})
		return
	}
	if parts[3] == "pulls" && len(parts) == 5 && r.Method == http.MethodGet {
		if parts[4] != "220" {
			http.NotFound(w, r)
			return
		}
		state := "open"
		mergeSHA := ""
		if f.merged {
			state = "closed"
			mergeSHA = strings.Repeat("e", 40)
		}
		writePoRFixtureJSON(w, map[string]any{
			"number": 220, "state": state, "body": "Closes #217\n\nHandoff: #218", "merged": f.merged,
			"merge_commit_sha": mergeSHA,
			"base":             map[string]any{"ref": "main", "repo": map[string]any{"full_name": "yuworker/path-of-reasoning"}},
		})
		return
	}
	if parts[3] != "issues" || len(parts) < 5 {
		http.NotFound(w, r)
		return
	}
	issue, err := strconv.Atoi(parts[4])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 6 && parts[5] == "assignees" && r.Method == http.MethodPost {
		var body struct {
			Assignees []string `json:"assignees"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid assignee request", http.StatusBadRequest)
			return
		}
		f.assignmentCalls++
		f.assignedIssues = append(f.assignedIssues, issue)
		for _, login := range body.Assignees {
			if !containsString(f.assignees[issue], login) {
				f.assignees[issue] = append(f.assignees[issue], login)
			}
		}
		writePoRFixtureJSON(w, f.issuePayload(issue))
		return
	}
	if len(parts) == 5 && r.Method == http.MethodGet {
		writePoRFixtureJSON(w, f.issuePayload(issue))
		return
	}
	if len(parts) >= 6 && (parts[5] == "parent" || parts[5] == "sub_issues" || parts[5] == "dependencies") {
		f.nativeCalls++
		http.NotFound(w, r)
		return
	}
	if len(parts) == 6 && parts[5] == "timeline" && r.Method == http.MethodGet {
		if issue == 217 || issue == 218 {
			writePoRFixtureJSON(w, []map[string]any{{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{
				"number": 220, "repository_url": "https://api.github.com/repos/yuworker/path-of-reasoning", "pull_request": map[string]any{},
			}}}})
		} else {
			writePoRFixtureJSON(w, []any{})
		}
		return
	}
	http.NotFound(w, r)
}

func (f *porChainGitHubFixture) issuePayload(issue int) map[string]any {
	state := "open"
	stateReason := ""
	if issue == 217 && f.merged || issue == 218 && f.closed218 {
		state = "closed"
		stateReason = "completed"
	}
	assignees := make([]map[string]string, 0, len(f.assignees[issue]))
	for _, login := range f.assignees[issue] {
		assignees = append(assignees, map[string]string{"login": login})
	}
	body := ""
	if issue == 213 {
		body = poRManifestBody
	}
	return map[string]any{
		"number": issue, "repository_url": "https://api.github.com/repos/yuworker/path-of-reasoning",
		"state": state, "state_reason": stateReason, "assignees": assignees, "body": body,
	}
}

func writePoRFixtureJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		http.Error(w, "encode fixture response", http.StatusInternalServerError)
	}
}
