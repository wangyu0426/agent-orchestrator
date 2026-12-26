package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/cli"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/dependencygraph"
	projectsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/project"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const (
	graphTestToken = "test-operator-token-not-a-real-secret"
	graphPath      = "/api/v1/projects/demo/dependency-graph"
	ownerGraphPath = "/api/v1/owner/projects/demo/dependency-graph"
)

// fakeGraphGitHub is GitHub as the planner sees it. calls counts every request,
// so a refused write can prove it never got this far.
type fakeGraphGitHub struct {
	mu      sync.Mutex
	issues  map[int]ports.GitHubDependencyIssue
	calls   int
	creates int
}

func (g *fakeGraphGitHub) GetDependencyIssue(_ context.Context, _ domain.TrackerRepo, number int) (ports.GitHubDependencyIssue, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	issue, ok := g.issues[number]
	if !ok {
		return ports.GitHubDependencyIssue{}, errors.New("issue missing")
	}
	return issue, nil
}

func (g *fakeGraphGitHub) ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, number int, _ string) (ports.GitHubDependencyObservation, error) {
	issue, err := g.GetDependencyIssue(ctx, repo, number)
	return ports.GitHubDependencyObservation{Issue: issue}, err
}

func (*fakeGraphGitHub) DefaultBranch(context.Context, domain.TrackerRepo) (string, error) {
	return "main", nil
}

func (*fakeGraphGitHub) ValidateAssignee(context.Context, domain.TrackerRepo, string) error {
	return nil
}

func (*fakeGraphGitHub) AddAssignee(context.Context, domain.TrackerRepo, int, string) (ports.GitHubDependencyIssue, error) {
	return ports.GitHubDependencyIssue{}, errors.New("unexpected assignment")
}

func (g *fakeGraphGitHub) AuthenticatedLogin(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	return "alice", nil
}

func (*fakeGraphGitHub) HasRepositoryWriteAccess(context.Context, domain.TrackerRepo, string) (bool, error) {
	return true, nil
}

func (g *fakeGraphGitHub) CreateDependencyIssue(_ context.Context, _ domain.TrackerRepo, title, body string) (ports.GitHubDependencyIssue, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.creates++
	number := 500 + g.creates
	issue := ports.GitHubDependencyIssue{Number: number, DatabaseID: int64(number * 10), Title: title, Body: body, State: "open"}
	g.issues[number] = issue
	return issue, nil
}

func (g *fakeGraphGitHub) FindDependencyIssuesByMarker(_ context.Context, _ domain.TrackerRepo, marker string) ([]ports.GitHubDependencyIssue, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	var found []ports.GitHubDependencyIssue
	for _, issue := range g.issues {
		if strings.Contains(issue.Body, marker) {
			found = append(found, issue)
		}
	}
	return found, nil
}

func (g *fakeGraphGitHub) setBody(number int, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.issues[number] = ports.GitHubDependencyIssue{Number: number, DatabaseID: int64(number * 10), Title: "Root", State: "open", Body: body}
}

func (g *fakeGraphGitHub) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

type graphDaemon struct {
	store   *sqlite.Store
	github  *fakeGraphGitHub
	router  http.Handler
	log     *lockedBuffer
	cred    string // the gateway's merge.json
	initial dagmanifest.Manifest
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newGraphDaemon wires the real router, planner, project service and SQLite
// store to a fake GitHub. Issue 100 carries a valid manifest.
func newGraphDaemon(t *testing.T) *graphDaemon {
	t.Helper()
	store, err := sqlitetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertProject(context.Background(), domain.ProjectRecord{
		ID: "demo", Path: t.TempDir(), RepoOriginURL: "https://github.com/acme/demo.git", DisplayName: "Demo", RegisteredAt: time.Now().UTC(),
		Config: domain.ProjectConfig{DefaultBranch: "main", TrackerIntake: domain.TrackerIntakeConfig{
			Enabled: true, Provider: domain.TrackerProviderGitHub, Repo: "acme/demo", Assignee: "alice",
			NoPRCompletionPolicy: domain.TrackerNoPRCompletionClosedCompleted,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	d := &graphDaemon{store: store, github: &fakeGraphGitHub{issues: map[int]ports.GitHubDependencyIssue{}}, log: &lockedBuffer{}}
	d.initial = dagmanifest.Manifest{Nodes: map[int][]int{101: {}, 102: {101}}}
	for _, number := range []int{101, 102, 200, 300} {
		d.github.setBody(number, "")
	}
	d.github.setBody(100, d.initial.Block())
	planner, err := dependencygraph.NewPlanner(store, d.github, domain.ProjectDefaults{}, "")
	if err != nil {
		t.Fatal(err)
	}
	d.cred = filepath.Join(t.TempDir(), "merge.json")
	t.Setenv(config.OperatorCredentialFileEnv, d.cred)
	d.configureToken(t, graphTestToken)
	d.router = httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(d.log, &slog.HandlerOptions{Level: slog.LevelDebug})), nil, httpd.APIDeps{
		Projects:             projectsvc.New(store),
		DependencyGraphPlans: planner, DependencyGraphOwner: planner, OwnerCredential: config.OperatorTokenDigest,
	}, httpd.ControlDeps{})
	return d
}

func (d *graphDaemon) configureToken(t *testing.T, token string) {
	t.Helper()
	digest := sha256.Sum256([]byte(token))
	if err := os.WriteFile(d.cred, []byte(`{"enabled":false,"tokenSha256":"`+hex.EncodeToString(digest[:])+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (d *graphDaemon) do(method, path, body string, edit func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if edit != nil {
		req = edit(req)
	}
	w := httptest.NewRecorder()
	d.router.ServeHTTP(w, req)
	return w
}

func (d *graphDaemon) roots(t *testing.T) map[int]string {
	t.Helper()
	project, found, err := d.store.GetProject(context.Background(), "demo")
	if err != nil || !found {
		t.Fatalf("read project: found=%v err=%v", found, err)
	}
	roots := map[int]string{}
	for _, root := range project.Config.TrackerIntake.DependencyRoots {
		roots[root.Issue] = root.ApprovedManifestHash
	}
	return roots
}

func bearer(token string) func(*http.Request) *http.Request {
	return func(r *http.Request) *http.Request {
		r.Header.Set("Authorization", "Bearer "+token)
		return r
	}
}

// Every write is sent with a body that would succeed if the caller were
// authorized, so a refusal can only come from the owner check.
func TestDependencyGraphWritesRefuseEveryoneButTheOwner(t *testing.T) {
	d := newGraphDaemon(t)
	registerBody := `{"expectedManifestHash":"` + d.initial.Hash() + `"}`
	if w := d.do(http.MethodPost, ownerGraphPath+"/roots/100/register", registerBody, bearer(graphTestToken)); w.Code != http.StatusOK {
		t.Fatalf("owner register = %d %s", w.Code, w.Body)
	}

	// A plan operation left open, for recover.
	plan := func(root int) string {
		return `{"rootKey":"root","releaseAssignee":"alice","completionPolicy":"closed_completed","nodes":[{"key":"root","issue":"#` + strconv.Itoa(root) + `"},{"key":"a","newIssue":{"title":"Task A"},"parentKey":"root"}]}`
	}
	applyBody := func(root int) (body string, preview domain.TrackerDependencyGraphPreview) {
		w := d.do(http.MethodPost, graphPath+"/preview", plan(root), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("agent plan preview = %d %s", w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
			t.Fatal(err)
		}
		return `{"plan":` + plan(root) + `,"approvedProjectId":"demo","approvedIdentity":"alice","approvedPlanHash":"` + preview.PlanHash +
			`","approvalToken":"` + preview.ApprovalToken + `","idempotencyKey":"` + preview.IdempotencyKey + `"}`, preview
	}
	opened, openPreview := applyBody(200)
	w := d.do(http.MethodPost, ownerGraphPath+"/apply", opened, bearer(graphTestToken))
	var operation domain.TrackerDependencyGraphOperationResult
	if err := json.Unmarshal(w.Body.Bytes(), &operation); err != nil || w.Code != http.StatusAccepted {
		t.Fatalf("owner apply = %d %s", w.Code, w.Body)
	}

	// The approval token is available to any caller through the agent preview;
	// holding it must not be enough.
	next := dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}
	d.github.setBody(100, next.Block())
	w = d.do(http.MethodPost, graphPath+"/manifest-approval/preview", `{"root":100}`, nil)
	var approval domain.TrackerDependencyManifestApproval
	if err := json.Unmarshal(w.Body.Bytes(), &approval); err != nil || w.Code != http.StatusOK || approval.ApprovalToken == "" {
		t.Fatalf("agent approval preview = %d %s", w.Code, w.Body)
	}

	writes := []struct{ name, method, path, body string }{
		{"register", http.MethodPost, "/roots/100/register", `{"expectedManifestHash":"` + next.Hash() + `","expectedPreviousApprovedManifestHash":"` + d.initial.Hash() + `"}`},
		{"approve", http.MethodPost, "/manifest-approval", `{"root":100,"manifestHash":"` + next.Hash() + `","previousHash":"` + d.initial.Hash() + `","approvedIdentity":"alice","approvalToken":"` + approval.ApprovalToken + `"}`},
		{"apply", http.MethodPost, "/apply", opened},
		{"recover", http.MethodPost, "/operations/" + operation.OperationID + "/recover", `{"action":"quarantine","expectedPlanHash":"` + openPreview.PlanHash + `","idempotencyKey":"` + openPreview.IdempotencyKey + `","reason":"checked"}`},
		{"remove", http.MethodDelete, "/roots/100", ""},
	}
	session := func(id string, then func(*http.Request) *http.Request) func(*http.Request) *http.Request {
		return func(r *http.Request) *http.Request {
			r.Header.Set(caller.Header, id)
			if then != nil {
				r = then(r)
			}
			return r
		}
	}
	callers := map[string]func(*http.Request) *http.Request{
		"no credential":              nil,
		"wrong credential":           bearer("wrong-secret-value"),
		"wrong scheme":               func(r *http.Request) *http.Request { r.Header.Set("Authorization", "Basic "+graphTestToken); return r },
		"worker":                     session("demo-1", nil),
		"worker with a wrong token":  session("demo-1", bearer("wrong-secret-value")),
		"forged orchestrator header": session("orchestrator", nil),
		"paired phone": func(r *http.Request) *http.Request {
			return bearer(graphTestToken)(r.WithContext(requestscope.WithLAN(r.Context())))
		},
	}
	before, calls, creates := d.roots(t), d.github.callCount(), d.github.creates
	unchanged := func(label string) {
		t.Helper()
		if got := d.roots(t); len(got) != len(before) || got[100] != before[100] {
			t.Errorf("%s: roots = %v, want %v", label, got, before)
		}
		if d.github.callCount() != calls || d.github.creates != creates {
			t.Errorf("%s reached GitHub", label)
		}
		op, found, err := d.store.GetTrackerDependencyGraphOperationByID(context.Background(), operation.OperationID)
		if err != nil || !found || op.State != operation.State {
			t.Errorf("%s: operation = %q found=%v err=%v, want %q", label, op.State, found, err, operation.State)
		}
	}
	for _, write := range writes {
		for name, edit := range callers {
			w := d.do(write.method, ownerGraphPath+write.path, write.body, edit)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s by %s on the owner route = %d %s, want 403", write.name, name, w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), graphTestToken) || strings.Contains(w.Body.String(), "wrong-secret-value") {
				t.Errorf("%s by %s: refusal contains a credential", write.name, name)
			}
			unchanged(write.name + " by " + name + " on the owner route")
		}
		// The shared route refuses everyone, the token holder included.
		for _, edit := range []func(*http.Request) *http.Request{nil, session("demo-1", nil), bearer(graphTestToken)} {
			w := d.do(write.method, graphPath+write.path, write.body, edit)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "OWNER_ROUTE_REQUIRED") {
				t.Errorf("%s on the shared route = %d %s, want 403 OWNER_ROUTE_REQUIRED", write.name, w.Code, w.Body)
			}
			unchanged(write.name + " on the shared route")
		}
	}
	if err := os.Remove(d.cred); err != nil {
		t.Fatal(err)
	}
	for _, write := range writes {
		w := d.do(write.method, ownerGraphPath+write.path, write.body, bearer(graphTestToken))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "OWNER_CREDENTIAL_UNCONFIGURED") {
			t.Errorf("%s without a configured credential = %d %s", write.name, w.Code, w.Body)
		}
		unchanged(write.name + " without a configured credential")
	}

	// The same bodies succeed for the owner, and a session header changes nothing.
	d.configureToken(t, graphTestToken)
	for i, write := range writes {
		if write.name == "approve" {
			// register already moved the root to this revision.
			continue
		}
		edit := bearer(graphTestToken)
		if i%2 == 0 {
			edit = session("demo-1", edit)
		}
		if w := d.do(write.method, ownerGraphPath+write.path, write.body, edit); w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Errorf("%s by the owner = %d %s", write.name, w.Code, w.Body)
		}
	}
	for _, secret := range []string{graphTestToken, "wrong-secret-value", approval.ApprovalToken} {
		if strings.Contains(d.log.String(), secret) {
			t.Errorf("daemon log contains a credential")
		}
	}
}

func TestGenericConfigWriteKeepsRegisteredRoots(t *testing.T) {
	d := newGraphDaemon(t)
	if w := d.do(http.MethodPost, ownerGraphPath+"/roots/100/register", `{"expectedManifestHash":"`+d.initial.Hash()+`"}`, bearer(graphTestToken)); w.Code != http.StatusOK {
		t.Fatalf("register = %d %s", w.Code, w.Body)
	}
	const intake = `"trackerIntake":{"enabled":true,"provider":"github","repo":"acme/demo","assignee":"alice","noPRCompletionPolicy":"closed_completed"`
	forged := `,"dependencyRoots":[{"issue":100,"releaseAssignee":"alice","approvedManifestHash":"` + strings.Repeat("f", 64) + `"}]`
	for name, roots := range map[string]string{"omitted": "", "empty": `,"dependencyRoots":[]`, "null": `,"dependencyRoots":null`, "forged hash": forged} {
		for path, prefix := range map[string]string{"/api/v1/projects/demo/config": "", "/api/v1/projects/demo": `"displayName":"Demo",`} {
			body := `{` + prefix + `"config":{"defaultBranch":"main","agentRules":"` + name + `",` + intake + roots + `}}}`
			if w := d.do(http.MethodPut, path, body, nil); w.Code != http.StatusOK {
				t.Fatalf("%s: PUT %s = %d %s", name, path, w.Code, w.Body)
			}
			if got := d.roots(t); len(got) != 1 || got[100] != d.initial.Hash() {
				t.Errorf("%s: PUT %s left roots %v", name, path, got)
			}
		}
	}
	// `ao project set-config --clear` sends an empty config. The preserved root
	// still needs its intake assignee, so the write is refused, not the root lost.
	if w := d.do(http.MethodPut, "/api/v1/projects/demo/config", `{"config":{}}`, nil); w.Code != http.StatusBadRequest {
		t.Errorf("clear = %d %s", w.Code, w.Body)
	}
	if got := d.roots(t); len(got) != 1 || got[100] != d.initial.Hash() {
		t.Errorf("clearing the config left roots %v", got)
	}
}

// startOperatorGateway runs the real Python gateway against daemonURL with every
// DAG and intake switch on, and returns its origin and state directory.
func startOperatorGateway(t *testing.T, daemonURL, credential string) (origin, state string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	source, err := filepath.Abs("../../../operator-gateway")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(daemonURL)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"register.json": `{"enabled":true}`,
		"schedule.json": `{"enabled":true}`,
		"issue.json":    `{"enabled":true}`,
		"dag.json":      `{"approveManifest":true,"apply":true,"recover":true,"removeRoot":true}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const script = `import sys
sys.path.insert(0, sys.argv[1])
from gateway import GatewayServer
server = GatewayServer(("127.0.0.1", 0), upstream_port=int(sys.argv[2]))
print(server.server_address[1], flush=True)
server.serve_forever()
`
	state = filepath.Join(dir, "state")
	cmd := exec.Command(python, "-B", "-c", script, source, u.Port())
	cmd.Env = append(os.Environ(),
		"AO_GATEWAY_MERGE_CONFIG="+credential,
		"AO_GATEWAY_REGISTER_CONFIG="+filepath.Join(dir, "register.json"),
		"AO_GATEWAY_DAG_CONFIG="+filepath.Join(dir, "dag.json"),
		"AO_GATEWAY_SCHEDULE_CONFIG="+filepath.Join(dir, "schedule.json"),
		"AO_GATEWAY_ISSUE_CONFIG="+filepath.Join(dir, "issue.json"),
		"AO_GATEWAY_STATE_DIR="+state,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	port, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("operator gateway did not start: %v", err)
	}
	return "http://127.0.0.1:" + strings.TrimSpace(port), state
}

// The owner's whole path: ao CLI, the real gateway process, the real router and
// planner, and SQLite. Only GitHub is fake.
func TestOwnerDependencyGraphWritesWorkEndToEndThroughTheGateway(t *testing.T) {
	d := newGraphDaemon(t)
	daemon := httptest.NewServer(d.router)
	t.Cleanup(daemon.Close)
	gateway, state := startOperatorGateway(t, daemon.URL, d.cred)

	port, err := strconv.Atoi(daemon.URL[strings.LastIndex(daemon.URL, ":")+1:])
	if err != nil {
		t.Fatal(err)
	}
	runPath := filepath.Join(t.TempDir(), "running.json")
	if err := runfile.Write(runPath, runfile.Info{PID: os.Getpid(), Port: port, StartedAt: time.Unix(100, 0).UTC()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AO_RUN_FILE", runPath)
	t.Setenv("AO_DATA_DIR", t.TempDir())
	t.Setenv("AO_OPERATOR_GATEWAY_URL", gateway)
	t.Setenv(config.OperatorTokenEnv, graphTestToken)
	ao := func(out any, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		command := cli.NewRootCommand(cli.Deps{Out: &stdout, Err: &stderr, ProcessAlive: func(int) bool { return true }, Sleep: func(time.Duration) {}})
		command.SetArgs(append([]string{"project", "dependency-graph"}, args...))
		if err := command.Execute(); err != nil {
			t.Fatalf("ao %v: %v\nstderr=%s", args, err, stderr.String())
		}
		if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
			t.Fatalf("ao %v output: %v\n%s", args, err, stdout.String())
		}
	}

	// Register has no CLI command; its gateway route is unchanged for clients.
	req, err := http.NewRequest(http.MethodPost, gateway+graphPath+"/roots/100/register", strings.NewReader(`{"expectedManifestHash":"`+d.initial.Hash()+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(bearer(graphTestToken)(req))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || d.roots(t)[100] != d.initial.Hash() {
		t.Fatalf("register = %d %s, roots %v", resp.StatusCode, body, d.roots(t))
	}

	next := dagmanifest.Manifest{Nodes: map[int][]int{101: {}}}
	d.github.setBody(100, next.Block())
	var preview domain.TrackerDependencyManifestApproval
	ao(&preview, "approve-manifest", "demo", "--root", "100", "--json")
	var approved struct{ Approved bool }
	ao(&approved, "approve-manifest", "demo", "--root", "100", "--json", "--manifest-hash", preview.ManifestHash,
		"--previous-hash", preview.PreviousHash, "--approved-identity", preview.Identity, "--approval-token", preview.ApprovalToken)
	if !approved.Approved || d.roots(t)[100] != next.Hash() {
		t.Fatalf("approve = %#v, roots %v", approved, d.roots(t))
	}

	apply := func(root int) (domain.TrackerDependencyGraphPreview, func() domain.TrackerDependencyGraphOperationResult) {
		t.Helper()
		planFile := filepath.Join(t.TempDir(), "plan.json")
		plan := `{"rootKey":"root","releaseAssignee":"alice","completionPolicy":"closed_completed","nodes":[{"key":"root","issue":"#` + strconv.Itoa(root) + `"},{"key":"a","newIssue":{"title":"Task A"},"parentKey":"root"}]}`
		if err := os.WriteFile(planFile, []byte(plan), 0o600); err != nil {
			t.Fatal(err)
		}
		var preview domain.TrackerDependencyGraphPreview
		ao(&preview, "preview", "demo", "--plan-file", planFile)
		return preview, func() (result domain.TrackerDependencyGraphOperationResult) {
			ao(&result, "apply", "demo", "--plan-file", planFile, "--approved-identity", preview.Identity, "--approved-plan-hash", preview.PlanHash,
				"--approval-token", preview.ApprovalToken, "--idempotency-key", preview.IdempotencyKey)
			return result
		}
	}
	_, run := apply(200)
	first := run()
	if first.State != "applying" || first.ManifestBlock == "" || d.github.creates != 1 {
		t.Fatalf("first apply = %#v, creates %d", first, d.github.creates)
	}
	d.github.setBody(200, first.ManifestBlock)
	if second := run(); second.State != "published" || d.roots(t)[200] == "" || d.github.creates != 1 {
		t.Fatalf("resumed apply = %#v, roots %v, creates %d", second, d.roots(t), d.github.creates)
	}

	stranded, run := apply(300)
	open := run()
	var recovered domain.TrackerDependencyGraphOperation
	ao(&recovered, "recover", "demo", "--operation-id", open.OperationID, "--plan-hash", stranded.PlanHash,
		"--idempotency-key", stranded.IdempotencyKey, "--reason", "stranded on purpose", "--quarantine")
	if recovered.State != "quarantined" {
		t.Fatalf("recover = %#v", recovered)
	}

	var removed domain.TrackerDependencyRootRemoveResult
	ao(&removed, "remove-root", "demo", "--root", "100", "--json")
	if _, still := d.roots(t)[100]; !removed.Removed || still {
		t.Fatalf("remove = %#v, roots %v", removed, d.roots(t))
	}

	logs := d.log.String()
	for _, name := range []string{"register-audit.jsonl", "dag-audit.jsonl"} {
		data, err := os.ReadFile(filepath.Join(state, name))
		if err != nil {
			t.Fatal(err)
		}
		logs += string(data)
	}
	for _, secret := range []string{graphTestToken, preview.ApprovalToken, stranded.ApprovalToken} {
		if strings.Contains(logs, secret) {
			t.Error("daemon log or gateway audit contains a credential")
		}
	}
}
