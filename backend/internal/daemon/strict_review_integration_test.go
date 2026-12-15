package daemon

import (
	"context"
	//nolint:gosec // Git blob object digests use SHA-1 to match git hash-object.
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	telemetryadapter "github.com/aoagents/agent-orchestrator/backend/internal/adapters/telemetry"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type strictIntegrationRuntime struct {
	selectableRuntime
	mu           sync.Mutex
	creates      []ports.RuntimeConfig
	sentMessages []string
	nextHandle   int
}

func (r *strictIntegrationRuntime) Create(_ context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextHandle++
	r.creates = append(r.creates, cfg)
	return ports.RuntimeHandle{ID: fmt.Sprintf("strict-rt-%d", r.nextHandle)}, nil
}

func (r *strictIntegrationRuntime) SendMessage(_ context.Context, _ ports.RuntimeHandle, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sentMessages = append(r.sentMessages, message)
	return nil
}

func (r *strictIntegrationRuntime) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sentMessages...)
}

type strictFakeGitHubReview struct {
	ID       int64  `json:"id"`
	State    string `json:"state"`
	CommitID string `json:"commit_id"`
	HTMLURL  string `json:"html_url"`
	Body     string `json:"body"`
	User     struct {
		Login string `json:"login"`
	} `json:"user"`
}

type strictFakeGitHubServer struct {
	mu               sync.Mutex
	srv              *httptest.Server
	heads            map[int]string
	baseSHAs         map[int]string
	reviewsByPR      map[int][]strictFakeGitHubReview
	postCount        int
	failFirstPost500 bool
	nextID           int64
}

func newStrictFakeGitHubServer(t *testing.T) *strictFakeGitHubServer {
	t.Helper()
	f := &strictFakeGitHubServer{
		heads:       map[int]string{},
		baseSHAs:    map[int]string{},
		reviewsByPR: map[int][]strictFakeGitHubReview{},
		nextID:      100,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/app" {
			slug := "ao-reviewer"
			var id int64 = 101
			if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				parts := strings.Split(tok, ".")
				if len(parts) >= 2 {
					if payload, decErr := base64.RawURLEncoding.DecodeString(parts[1]); decErr == nil && strings.Contains(string(payload), `"303"`) {
						slug = "ao-worker"
						id = 303
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": slug, "id": id})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":        "ghs_app_token_test",
				"expires_at":   "2099-01-01T00:00:00Z",
				"repositories": []map[string]string{{"full_name": "acme/app"}},
			})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/graphql" {
			bodyBytes, _ := io.ReadAll(r.Body)
			var payload struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.Unmarshal(bodyBytes, &payload)
			prNum := 10
			if n, ok := payload.Variables["number"].(float64); ok && int(n) > 0 {
				prNum = int(n)
			}
			f.mu.Lock()
			head := f.heads[prNum]
			base := f.baseSHAs[prNum]
			f.mu.Unlock()
			prURL := fmt.Sprintf("https://github.com/acme/app/pull/%d", prNum)
			prNode := fmt.Sprintf(`{
				"id": "PR_%d",
				"number": %d,
				"url": %q,
				"state": "OPEN",
				"isDraft": false,
				"merged": false,
				"closed": false,
				"title": "Pilot PR #%d",
				"mergeable": "MERGEABLE",
				"mergeStateStatus": "CLEAN",
				"reviewDecision": "REVIEW_REQUIRED",
				"baseRefName": "main",
				"baseRefOid": %q,
				"headRefName": "feat/pilot-%d",
				"headRefOid": %q,
				"headRepository": {"nameWithOwner": "acme/app"},
				"updatedAt": "2026-12-15T10:00:00Z",
				"author": {"__typename": "User", "login": "worker-human"},
				"reviewSummaries": {"nodes": []},
				"reviewThreads": {"nodes": []},
				"commits": {"nodes": [{"commit": {"oid": %q, "statusCheckRollup": null}}]}
			}`, prNum, prNum, prURL, prNum, base, prNum, head, head)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"data":{"pr0":{"pullRequest":%s},"repo":{"pullRequest":%s},"repository":{"pullRequest":%s}}}`, prNode, prNode, prNode)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/repos/acme/app/pulls/")
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) == 0 || parts[0] == "" {
			http.NotFound(w, r)
			return
		}
		prNum, err := strconv.Atoi(parts[0])
		if err != nil {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(parts) == 1 && r.Method == http.MethodGet {
			head := f.heads[prNum]
			base := f.baseSHAs[prNum]
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   prNum,
				"html_url": fmt.Sprintf("https://github.com/acme/app/pull/%d", prNum),
				"title":    fmt.Sprintf("Pilot PR #%d", prNum),
				"state":    "open",
				"merged":   false,
				"draft":    false,
				"base":     map[string]any{"ref": "main", "sha": base, "repo": map[string]any{"full_name": "acme/app"}},
				"head":     map[string]any{"ref": "feat/pilot", "sha": head, "repo": map[string]any{"full_name": "acme/app"}},
				"user":     map[string]any{"login": "worker-human", "type": "User", "id": 1},
			})
			return
		}
		if len(parts) == 2 && parts[1] == "reviews" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(f.reviewsByPR[prNum])
			return
		}
		if len(parts) == 2 && parts[1] == "reviews" && r.Method == http.MethodPost {
			var in struct {
				CommitID string `json:"commit_id"`
				Body     string `json:"body"`
				Event    string `json:"event"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			state := "COMMENTED"
			switch in.Event {
			case githubreview.EventApprove:
				state = "APPROVED"
			case githubreview.EventRequestChanges:
				state = "CHANGES_REQUESTED"
			}
			f.nextID++
			f.postCount++
			rec := strictFakeGitHubReview{
				ID:       f.nextID,
				State:    state,
				CommitID: in.CommitID,
				HTMLURL:  fmt.Sprintf("https://github.com/acme/app/pull/%d#pullrequestreview-%d", prNum, f.nextID),
				Body:     in.Body,
			}
			rec.User.Login = "ao-reviewer[bot]"
			f.reviewsByPR[prNum] = append(f.reviewsByPR[prNum], rec)
			if f.failFirstPost500 {
				// Simulate a provider write whose response is lost before receipt delivery.
				f.failFirstPost500 = false
				http.Error(w, "ambiguous upstream response after write", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(rec)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *strictFakeGitHubServer) setHead(pr int, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heads[pr] = sha
}

func (f *strictFakeGitHubServer) setBase(pr int, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.baseSHAs[pr] = sha
}

func (f *strictFakeGitHubServer) totalReviews() (posts, stored int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, list := range f.reviewsByPR {
		stored += len(list)
	}
	return f.postCount, stored
}

type strictFakeReceipts struct {
	mu       sync.Mutex
	receipts map[string]reviewcore.TrustedReceipt
}

func (p *strictFakeReceipts) ResolveTrustedReceipt(_ context.Context, q reviewcore.ReceiptQuery) (reviewcore.TrustedReceipt, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.receipts[q.ReceiptSHA256]
	if !ok {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	if rec.RunID != q.RunID || rec.PRURL != q.PRURL || rec.TargetSHA != q.TargetSHA ||
		rec.PlanDigest != q.PlanDigest || rec.PolicyDigest != q.PolicyDigest || rec.ProducerID != q.ProducerID {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	return rec, true, nil
}

type strictFakeNotifications struct {
	mu     sync.Mutex
	events []ports.NotificationIntent
}

func (n *strictFakeNotifications) Notify(_ context.Context, ev ports.NotificationIntent) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
	return nil
}

func (*strictFakeNotifications) Resolve(context.Context, ports.NotificationResolution) error {
	return nil
}

type strictFakeThreadRefresher struct{}

func (*strictFakeThreadRefresher) RequestReviewRefresh(string) {}

func initStrictIntegrationGitRepo(t *testing.T, dir string) (baseSHA, head1SHA string) {
	t.Helper()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(filepath.Join(dir, "backend"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "AO Test")
	runGit("config", "user.email", "ao-test@example.com")
	runGit("remote", "add", "origin", "https://github.com/acme/app.git")
	filePath := filepath.Join(dir, "backend", "app.go")
	if err := os.WriteFile(filePath, []byte("package app\n\nfunc Guard(v string) bool {\n\treturn true\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "initial base")
	baseSHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filePath, []byte("package app\n\nfunc Guard(v string) bool {\n\treturn v == \"allow\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "round 1 candidate change")
	head1SHA = runGit("rev-parse", "HEAD")
	return baseSHA, head1SHA
}

func commitStrictRepoHead(t *testing.T, dir, content, msg string) string {
	t.Helper()
	filePath := filepath.Join(dir, "backend", "app.go")
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", dir, "add", "-A"},
		{"-C", dir, "commit", "-m", msg},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func strictIntegrationPolicy(sourceID string) reviewcontract.Policy {
	acc := "Guard must enforce non-empty validated tokens at the backend boundary."
	packetObligations, lateRepairFindingIDs := 3, 4
	var rules []reviewcontract.RuleDefinition
	for _, id := range []reviewcontract.RuleID{
		reviewcontract.RuleAcceptanceViolation,
		reviewcontract.RuleCorrectness,
		reviewcontract.RuleRegression,
		reviewcontract.RuleSecurityIntegrity,
		reviewcontract.RuleAPIArchitecture,
		reviewcontract.RuleEssentialTests,
		reviewcontract.RuleMandatoryProject,
	} {
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-selected rule " + string(id)})
	}
	return reviewcontract.Policy{
		Version:    reviewcontract.Version,
		OwnerID:    "eval-owner",
		Revision:   "pilot-rev-1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig,
		SourceID:   sourceID,
		TaskClass:  "backend",
		Rules:      rules,
		Acceptance: []reviewcontract.AcceptanceClause{{
			ID:         "AC-1",
			Text:       acc,
			TextSHA256: reviewcontract.TextDigest(acc),
		}},
		SupportedInputs:   []reviewcontract.PolicyEntry{{ID: "backend", Text: "Go backend implementation."}},
		ExcludedInputs:    []reviewcontract.PolicyEntry{{ID: "release", Text: "Deployment steps."}},
		EvidenceProducers: []reviewcontract.EvidenceProducer{{ID: "coverage-producer", Kind: "test-observer", Description: "Fake trusted coverage/finding producer."}},
		RepairBoundaries: []reviewcontract.RepairBoundary{{
			ID:              "local-guard",
			RuleIDs:         []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleCorrectness},
			PathPatterns:    []string{"backend/app.go"},
			MaxFiles:        1,
			MaxChangedLines: 20,
			Verification:    "go test ./...",
		}},
		PerPRAllowances: reviewcontract.Allowances{
			PacketObligations:    &packetObligations,
			LateRepairFindingIDs: &lateRepairFindingIDs,
		},
	}
}

func buildDaemonStrictAssessment(
	t *testing.T,
	run domain.ReviewRun,
	repoDir string,
	receipts *strictFakeReceipts,
	findings []reviewcontract.Finding,
	prior []reviewcontract.PriorFinding,
) reviewcontract.Assessment {
	t.Helper()
	if run.AssessmentAuthority == nil {
		t.Fatalf("run %s has nil AssessmentAuthority", run.ID)
	}
	auth := *run.AssessmentAuthority
	content, err := os.ReadFile(filepath.Join(repoDir, "backend", "app.go"))
	if err != nil {
		t.Fatal(err)
	}
	blobData := append([]byte(fmt.Sprintf("blob %d\x00", len(content))), content...)
	//nolint:gosec // Git blob digest uses SHA-1.
	blobSum := sha1.Sum(blobData)
	blobSHA := hex.EncodeToString(blobSum[:])
	contentDigest := reviewcontract.TextDigest(string(content))

	spanRef := func(id string, role reviewcontract.EvidenceRole) reviewcontract.EvidenceReference {
		return reviewcontract.EvidenceReference{
			ID: id, Kind: reviewcontract.EvidenceSourceSpan, Role: role,
			HeadSHA: run.TargetSHA, Path: "backend/app.go", BlobSHA: blobSHA,
			StartLine: 1, EndLine: 5, ContentSHA256: contentDigest,
		}
	}
	evidence := []reviewcontract.EvidenceReference{
		spanRef("static-span", reviewcontract.EvidenceEntry),
		spanRef("static-branch", reviewcontract.EvidenceBranch),
		spanRef("static-output", reviewcontract.EvidenceOutput),
		spanRef("repair", reviewcontract.EvidenceRepair),
	}

	policyPin, err := auth.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(auth.Acceptance)
	if err != nil {
		t.Fatal(err)
	}

	coverage := make([]reviewcontract.CoverageUnit, 0, len(auth.RequiredCoverage))
	for i, unitID := range auth.RequiredCoverage {
		receiptID := fmt.Sprintf("receipt-cov-%d", i)
		unit := reviewcontract.CoverageUnit{
			ID: unitID, Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{receiptID},
		}
		type covSubj struct {
			RunID, PRURL, TargetSHA, PlanDigest, PolicyDigest, UnitID string
			EvidenceIDs                                               []string
		}
		subjEncoded, _ := json.Marshal(covSubj{
			RunID: run.ID, PRURL: run.PRURL, TargetSHA: run.TargetSHA, PlanDigest: run.StrictPlanDigest,
			PolicyDigest: policyPin.Digest, UnitID: unit.ID, EvidenceIDs: append([]string(nil), unit.EvidenceIDs...),
		})
		subjSHA := reviewcontract.TextDigest(string(subjEncoded))
		rcptSHA := reviewcontract.TextDigest(fmt.Sprintf("cov/%s/%s", run.ID, unitID))
		evidence = append(evidence, reviewcontract.EvidenceReference{
			ID: receiptID, Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceFixture,
			HeadSHA: run.TargetSHA, ProducerID: "coverage-producer", ReceiptSHA256: rcptSHA, SubjectSHA256: subjSHA,
		})
		if receipts != nil {
			receipts.mu.Lock()
			receipts.receipts[rcptSHA] = reviewcore.TrustedReceipt{
				RunID: run.ID, PRURL: run.PRURL, TargetSHA: run.TargetSHA,
				PlanDigest: run.StrictPlanDigest, PolicyDigest: policyPin.Digest,
				ProducerID: "coverage-producer", ProducerKind: "test-observer",
				ReceiptSHA256: rcptSHA, SubjectSHA256: subjSHA, CoverageUnitIDs: []string{unitID},
			}
			receipts.mu.Unlock()
		}
		coverage = append(coverage, unit)
	}

	outFindings := make([]reviewcontract.Finding, 0, len(findings))
	for i, f := range findings {
		if f.CoverageUnitID == "" && len(coverage) > 0 {
			f.CoverageUnitID = coverage[0].ID
		}
		rcptID := fmt.Sprintf("receipt-finding-%d", i)
		f.EvidenceIDs = append(append([]string(nil), f.EvidenceIDs...), rcptID)
		encodedFinding, _ := json.Marshal(f)
		findingDigest := reviewcontract.TextDigest(string(encodedFinding))
		subjSHA := reviewcontract.TextDigest(fmt.Sprintf("finding-subject/%s/%d", run.ID, i))
		rcptSHA := reviewcontract.TextDigest(fmt.Sprintf("finding-rcpt/%s/%d", run.ID, i))
		evidence = append(evidence, reviewcontract.EvidenceReference{
			ID: rcptID, Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
			HeadSHA: run.TargetSHA, ProducerID: "coverage-producer", ReceiptSHA256: rcptSHA, SubjectSHA256: subjSHA,
		})
		if receipts != nil {
			receipts.mu.Lock()
			receipts.receipts[rcptSHA] = reviewcore.TrustedReceipt{
				RunID: run.ID, PRURL: run.PRURL, TargetSHA: run.TargetSHA,
				PlanDigest: run.StrictPlanDigest, PolicyDigest: policyPin.Digest,
				ProducerID: "coverage-producer", ProducerKind: "test-observer",
				ReceiptSHA256: rcptSHA, SubjectSHA256: subjSHA, FindingDigest: findingDigest,
			}
			receipts.mu.Unlock()
		}
		outFindings = append(outFindings, f)
	}
	if prior == nil {
		prior = []reviewcontract.PriorFinding{}
	}
	assessment := reviewcontract.Assessment{
		Version:          reviewcontract.Version,
		RunID:            run.ID,
		TargetSHA:        run.TargetSHA,
		Policy:           policyPin,
		Acceptance:       append([]reviewcontract.AcceptanceClause(nil), auth.Acceptance...),
		AcceptanceDigest: acceptanceDigest,
		PlanDigest:       run.StrictPlanDigest,
		Completion:       reviewcontract.CompletionComplete,
		Consistency:      reviewcontract.ConsistencyChecked,
		Coverage:         coverage,
		Evidence:         evidence,
		Prior:            prior,
		Findings:         outFindings,
	}
	if err := reviewcontract.ValidateFullAssessment(auth, &assessment); err != nil {
		t.Fatalf("buildDaemonStrictAssessment produced invalid assessment: %v", err)
	}
	return assessment
}

func startStrictDaemonTestHarness(
	t *testing.T,
	dataDir, repoDir, ownerToken string,
	strictCfg reviewauthority.StrictPilotConfig,
	ghFake *strictFakeGitHubServer,
	receipts reviewcore.TrustedReceiptProvider,
	store *sqlite.Store,
) (
	*sqlite.Store,
	*reviewsvc.Service,
	*strictIntegrationRuntime,
	http.Handler,
) {
	t.Helper()
	binDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeExecutable(t, filepath.Join(binDir, "codex"))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if store == nil {
		var err error
		store, err = sqlitetest.Open(dataDir)
		if err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	lcm := lifecycle.New(store, nil)
	rt := &strictIntegrationRuntime{}
	cfg := config.Config{
		DataDir:          dataDir,
		RunFilePath:      filepath.Join(dataDir, "running.json"),
		Agent:            string(domain.HarnessCodex),
		StrictFullReview: strictCfg,
	}
	t.Cleanup(func() {
		_ = filepath.Walk(filepath.Join(dataDir, "review-evidence"), func(p string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if info.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	})
	messenger := newSessionMessenger(store, rt, log)
	agents, err := buildAgentResolver(string(domain.HarnessCodex), log)
	if err != nil {
		t.Fatal(err)
	}
	reviewerKeyPath := generateTestRSAKeyFile(t)
	workerKeyPath := generateTestRSAKeyFile(t)
	ghAuth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:              true,
		AppID:                101,
		InstallationID:       202,
		InstallationOwner:    "acme",
		Repositories:         []string{"app"},
		PrivateKeyPath:       reviewerKeyPath,
		APIBaseURL:           ghFake.srv.URL,
		GitHubHost:           "github.com",
		WorkerBrokerEnabled:  true,
		WorkerIsolationMode:  "unsafe-same-uid",
		WorkerAppEnabled:     true,
		WorkerAppID:          303,
		WorkerInstallationID: 404,
		WorkerPrivateKeyPath: workerKeyPath,
		WorkerAPIBaseURL:     ghFake.srv.URL,
		GrantsPath:           filepath.Join(dataDir, "grants.json"),
	}, log)
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}
	notifications := &strictFakeNotifications{}
	sessSvc, revSvc, _, err := startSessionWithReviewReceipts(
		context.Background(), cfg, ghAuth, rt, store, lcm, nil, messenger, telemetryadapter.NoopSink{},
		notifications, agents, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, &strictFakeThreadRefresher{}, receipts, log,
	)
	if err != nil {
		t.Fatalf("startSessionWithReviewReceipts: %v", err)
	}
	ownerDigest := sha256.Sum256([]byte(ownerToken))
	router := httpd.NewRouterWithControl(cfg, log, nil, httpd.APIDeps{
		Sessions:                sessSvc,
		Reviews:                 revSvc,
		ReviewPolicies:          reviewauthority.NewProvider(store, nil),
		ReviewPolicyOwnerDigest: ownerDigest,
	}, httpd.ControlDeps{})
	return store, revSvc, rt, router
}

func doRouterJSON(t *testing.T, router http.Handler, method, path, body, bearer string) ([]byte, int) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Body.Bytes(), rec.Code
}

func seedDaemonWorkerAndPR(t *testing.T, store *sqlite.Store, projectID, repoDir string, pr domain.PullRequest, rtHandle string) domain.SessionID {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID:            projectID,
		Path:          repoDir,
		RepoOriginURL: "https://github.com/acme/app.git",
		RegisteredAt:  now,
		Config: domain.ProjectConfig{
			Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerCodex}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	created, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID:         domain.ProjectID(projectID),
		Kind:              domain.KindWorker,
		Harness:           domain.HarnessCodex,
		ProvisionState:    domain.SessionProvisionReady,
		AutoReviewEnabled: true,
		AutoInjectReview:  true,
		Activity:          domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-2 * time.Minute)},
		Metadata:          domain.SessionMetadata{WorkspacePath: repoDir, RuntimeHandleID: rtHandle},
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	pr.SessionID = created.ID
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func TestDaemonWiringStrictPilotDefaultOffAndIncrementalOff(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(dataDir, "repo")
	baseSHA, headSHA := initStrictIntegrationGitRepo(t, repoDir)
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(9, baseSHA)
	ghFake.setHead(9, headSHA)

	const ownerToken = "eval-owner-capability-token-for-pilot-32ch"
	store, revSvc, _, _ := startStrictDaemonTestHarness(
		t, dataDir, repoDir, ownerToken,
		reviewauthority.StrictPilotConfig{}, // explicit default-off
		ghFake, nil, nil,
	)
	t.Cleanup(func() { _ = store.Close() })

	pr9 := domain.PullRequest{
		URL:      "https://github.com/acme/app/pull/9",
		Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 9, BaseSHA: baseSHA, HeadSHA: headSHA, Author: "worker-human",
	}
	workerID := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr9, "rt-w9")

	// Even if an owner policy exists in SQLite, default-off must keep legacy admission and incremental OFF.
	owner := reviewauthority.NewProvider(store, nil)
	if _, err := owner.RegisterOwnerPolicy(ctx, "proj-1", "owner-v1", strictIntegrationPolicy("owner-v1"), "", "seed policy"); err != nil {
		t.Fatal(err)
	}

	summary, err := revSvc.StrictPilotSummary(ctx)
	if err != nil {
		t.Fatalf("StrictPilotSummary: %v", err)
	}
	if summary.Enabled || summary.IncrementalEnabled || len(summary.Cohort) != 0 {
		t.Fatalf("default-off summary = %+v", summary)
	}

	out, err := revSvc.TriggerAutoWithOptions(ctx, workerID, reviewcore.TriggerOptions{})
	if err != nil {
		t.Fatalf("TriggerAutoWithOptions: %v", err)
	}
	if len(out.CreatedRuns) != 1 || out.CreatedRuns[0].StrictPlanDigest != "" || out.CreatedRuns[0].ReviewPlan != nil {
		t.Fatalf("default-off run should remain legacy, got %+v", out)
	}
	listed, err := revSvc.List(ctx, workerID)
	if err != nil || len(listed.Reviews) != 1 || listed.Reviews[0].StrictReview == nil {
		t.Fatalf("List: %+v err=%v", listed, err)
	}
	if listed.Reviews[0].StrictReview.EffectiveMode != "legacy" || listed.Reviews[0].StrictReview.IncrementalEnabled {
		t.Fatalf("default-off StrictReview = %+v", listed.Reviews[0].StrictReview)
	}
}

func TestDaemonWiringStrictPilotProductionNilReceiptHoldsFailClosed(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(dataDir, "repo")
	baseSHA, headSHA := initStrictIntegrationGitRepo(t, repoDir)
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, headSHA)

	pr10URL := "https://github.com/acme/app/pull/10"
	cohort, err := reviewauthority.ParseStrictCohort("proj-1@" + pr10URL + "=owner-v1")
	if err != nil {
		t.Fatal(err)
	}
	const ownerToken = "eval-owner-capability-token-for-pilot-32ch"
	// Production default passes nil TrustedReceiptProvider (via startSessionWithReviewReceipts(..., nil)).
	store, revSvc, rt, router := startStrictDaemonTestHarness(
		t, dataDir, repoDir, ownerToken,
		reviewauthority.StrictPilotConfig{Enabled: true, Cohort: cohort},
		ghFake, nil, nil,
	)
	t.Cleanup(func() { _ = store.Close() })

	pr10 := domain.PullRequest{
		URL:      pr10URL,
		Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: headSHA, Author: "worker-human",
	}
	workerID := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr10, "rt-w-nil")

	// Register policy over HTTP controller with owner token.
	regPayload, _ := json.Marshal(controllers.RegisterOwnerReviewPolicyRequest{
		Policy:              strictIntegrationPolicy("owner-v1"),
		AuthorizationReason: "authorize pilot policy",
	})
	body, status := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/owner-v1", string(regPayload), ownerToken)
	if status != http.StatusCreated {
		t.Fatalf("PUT review-authority = %d body=%s", status, body)
	}

	out, err := revSvc.TriggerAutoWithOptions(ctx, workerID, reviewcore.TriggerOptions{})
	if err != nil {
		t.Fatalf("TriggerAutoWithOptions: %v", err)
	}
	if len(out.CreatedRuns) != 1 || out.CreatedRuns[0].StrictPlanDigest == "" || out.CreatedRuns[0].ReviewPlan == nil || out.CreatedRuns[0].ReviewPlan.Mode != domain.ReviewPlanModeFull {
		t.Fatalf("enrolled run must pin strict FULL plan, got %+v", out)
	}
	run, _, _ := store.GetReviewRun(ctx, out.CreatedRuns[0].ID)

	// Submit a clean assessment while no TrustedReceiptProvider is wired (production daemon state).
	assessment := buildDaemonStrictAssessment(t, run, repoDir, nil, nil, nil)
	subPayload, _ := json.Marshal(map[string]any{
		"runId":      run.ID,
		"verdict":    "approved",
		"event":      githubreview.EventApprove,
		"body":       "attempt approval without trusted receipts",
		"assessment": assessment,
	})
	body, status = doRouterJSON(t, router, http.MethodPost, "/api/v1/sessions/"+string(workerID)+"/reviews/submit", string(subPayload), "")
	if status != http.StatusOK {
		t.Fatalf("submit failed status=%d body=%s", status, body)
	}
	posts, stored := ghFake.totalReviews()
	if posts != 0 || stored != 0 {
		t.Fatalf("nil receipt path posted externally: posts=%d stored=%d", posts, stored)
	}
	if len(rt.messages()) != 0 {
		t.Fatalf("nil receipt path delivered handoff unexpectedly: %v", rt.messages())
	}

	persistedRun, _, _ := store.GetReviewRun(ctx, run.ID)
	if persistedRun.Verdict != domain.VerdictNone || persistedRun.GithubReviewID != "" {
		t.Fatalf("nil receipt path emitted verdict/GitHub ID: %+v", persistedRun)
	}
	budget, err := store.GetStoredAutoReviewRoundBudget(ctx, pr10URL, headSHA)
	if err != nil || budget.RoundsUsed != 0 {
		t.Fatalf("nil receipt path debited round budget: %+v err=%v", budget, err)
	}

	// Verify GET /sessions/{id}/reviews and GET /convergence surface hold and qualification status.
	body, status = doRouterJSON(t, router, http.MethodGet, "/api/v1/sessions/"+string(workerID)+"/reviews", "", "")
	if status != http.StatusOK || !strings.Contains(string(body), `"holdActive":true`) {
		t.Fatalf("GET reviews after nil-receipt hold status=%d body=%s", status, body)
	}
	body, status = doRouterJSON(t, router, http.MethodGet, "/api/v1/sessions/"+string(workerID)+"/reviews/convergence?prUrl="+pr10URL, "", "")
	if status != http.StatusOK || !strings.Contains(string(body), `"coverageOutcome":"held"`) || !strings.Contains(string(body), `"reviewHoldActive":true`) {
		t.Fatalf("GET convergence after nil-receipt hold status=%d body=%s", status, body)
	}
}

func TestDaemonWiringStrictPilotBoundedFlowAndRollback(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(dataDir, "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	ghFake.setBase(11, baseSHA)
	ghFake.setHead(11, head1SHA)
	ghFake.setBase(12, baseSHA)
	ghFake.setHead(12, head1SHA)

	pr10URL := "https://github.com/acme/app/pull/10"
	pr11URL := "https://github.com/acme/app/pull/11"
	pr12URL := "https://github.com/acme/app/pull/12"
	cohort, err := reviewauthority.ParseStrictCohort("proj-1@" + pr10URL + "=owner-v1")
	if err != nil {
		t.Fatal(err)
	}
	const ownerToken = "eval-owner-capability-token-for-pilot-32ch"
	receipts := &strictFakeReceipts{receipts: map[string]reviewcore.TrustedReceipt{}}
	store, revSvc, rt, router := startStrictDaemonTestHarness(
		t, dataDir, repoDir, ownerToken,
		reviewauthority.StrictPilotConfig{Enabled: true, Cohort: cohort},
		ghFake, receipts, nil,
	)
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()

	pr10 := domain.PullRequest{
		URL:      pr10URL,
		Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human",
	}
	pr11 := domain.PullRequest{
		URL:      pr11URL,
		Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 11, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human",
	}
	strictWorker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr10, "rt-w10")
	pr10.SessionID = strictWorker
	legacyWorker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr11, "rt-w11")

	// Missing policy fails closed on enrolled PR #10 while leaving unrelated PR #11 legacy.
	if outMissing, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL}); err == nil {
		t.Fatalf("enrolled PR #10 without owner policy should fail closed, got %+v", outMissing)
	}
	legacyOut, err := revSvc.TriggerAutoWithOptions(ctx, legacyWorker, reviewcore.TriggerOptions{PRURL: pr11URL})
	if err != nil || len(legacyOut.CreatedRuns) != 1 || legacyOut.CreatedRuns[0].StrictPlanDigest != "" {
		t.Fatalf("unrelated PR #11 should launch legacy review, got out=%+v err=%v", legacyOut, err)
	}

	// Register owner policy.
	regPayload, _ := json.Marshal(controllers.RegisterOwnerReviewPolicyRequest{
		Policy:              strictIntegrationPolicy("owner-v1"),
		AuthorizationReason: "enable strict pilot for PR #10",
	})
	if body, status := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/owner-v1", string(regPayload), ownerToken); status != http.StatusCreated {
		t.Fatalf("register policy = %d body=%s", status, body)
	}

	// Legacy manual bypass must be rejected on enrolled PR #10.
	if _, err := revSvc.TriggerRequested(ctx, strictWorker, reviewsvc.TriggerRequest{Source: domain.ReviewTriggerManual, PRURL: pr10URL}); err == nil {
		t.Fatal("manual trigger on enrolled PR #10 must be rejected")
	}

	// Round 1 strict FULL launch on PR #10.
	strictOut1, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL})
	if err != nil || len(strictOut1.CreatedRuns) != 1 {
		t.Fatalf("TriggerAutoWithOptions PR #10 round 1 = (%+v, %v)", strictOut1, err)
	}
	run1, _, _ := store.GetReviewRun(ctx, strictOut1.CreatedRuns[0].ID)
	if run1.StrictPlanDigest == "" || run1.ReviewPlan == nil || run1.ReviewPlan.Mode != domain.ReviewPlanModeFull {
		t.Fatalf("round 1 plan = %+v", run1.ReviewPlan)
	}

	// Stale head / wrong plan digest must fail closed without debit or GitHub post.
	badAssessment := buildDaemonStrictAssessment(t, run1, repoDir, receipts, nil, nil)
	badAssessment.PlanDigest = "sha256:" + strings.Repeat("f", 64)
	if _, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run1.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "attacker spoofed plan", Assessment: &badAssessment,
	}}); err == nil {
		t.Fatal("spoofed planDigest submission must be rejected")
	}

	// Round 1 valid actionable blocking finding + advisory finding:
	// admitted finding ID flows to worker feedback without leaking advisory or reviewer labels.
	blocker := reviewcontract.Finding{
		ID: "reviewer-spoof-id-1", RuleID: reviewcontract.RuleAcceptanceViolation, AcceptanceClauseID: "AC-1",
		Origin: reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalBlocking,
		RepairAuthorization: reviewcontract.RepairBounded, RepairBoundaryID: "local-guard",
		RepairScope:    &reviewcontract.RepairScope{Files: []string{"backend/app.go"}, ChangedLines: 1},
		OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
		Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
		EvidenceStrength: reviewcontract.EvidenceCurrentStatic, Urgency: reviewcontract.UrgencyBeforeAcceptance,
		Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{
			Title: "Empty token accepted", Trigger: "v is empty", Preconditions: "caller calls Guard",
			Expected: "false returned for invalid tokens", Oracle: "AC-1", Actual: "only compares == allow",
			Impact: "unexpected behavior", Affected: "backend/app.go", ConsideredGuards: "none",
			WhyDeferralFails: "mandatory AC-1", ProposedRepair: "validate explicit token rules",
			RepairBoundary: "local-guard", Verification: "unit test",
		},
		EvidenceIDs: []string{"static-span", "static-branch", "static-output", "repair"},
	}
	advisory := reviewcontract.Finding{
		ID: "reviewer-advisory-only", RuleID: reviewcontract.RuleCorrectness,
		Origin: reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalAdvisory,
		RepairAuthorization: reviewcontract.RepairNone, OwnerAttention: reviewcontract.AttentionNone,
		Obligation: reviewcontract.ObligationOptionalGoal, Consequence: reviewcontract.ConsequenceS2,
		Reachability: reviewcontract.ReachSupported, EvidenceStrength: reviewcontract.EvidenceCurrentStatic,
		Urgency: reviewcontract.UrgencyNone, Deferrability: reviewcontract.DeferralForbidden,
		Claim:       reviewcontract.SemanticClaim{Title: "Advisory naming note"},
		EvidenceIDs: []string{"static-span"},
	}
	assess1 := buildDaemonStrictAssessment(t, run1, repoDir, receipts, []reviewcontract.Finding{blocker, advisory}, nil)
	res1, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run1.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body:       "untrusted body must not leak to worker",
		Comments:   []githubreview.Comment{{Path: "backend/app.go", Line: 3, Side: "RIGHT", Body: "untrusted inline"}},
		Assessment: &assess1,
	}})
	if err != nil || len(res1) != 1 || res1[0].Verdict != domain.VerdictChangesRequested || res1[0].GithubReviewState != domain.GithubReviewStateChangesRequested {
		t.Fatalf("Round 1 blocker outcome = %+v err=%v", res1, err)
	}
	if len(rt.messages()) != 1 {
		t.Fatalf("worker handoff messages = %v, want 1", rt.messages())
	}
	handoff := rt.messages()[0]
	if !strings.Contains(handoff, "finding-") || strings.Contains(handoff, "reviewer-spoof-id-1") || strings.Contains(handoff, "Advisory naming note") || strings.Contains(handoff, "untrusted body") {
		t.Fatalf("handoff breached admitted-ID boundary: %q", handoff)
	}

	// Inspect ledger to get daemon-issued IDs for Round 2.
	ledger, found, err := store.GetReviewFindingLedger(ctx, pr10URL)
	if err != nil || !found || len(ledger.Findings) != 2 {
		t.Fatalf("ledger after round 1 = %+v found=%v err=%v", ledger, found, err)
	}
	var blockingID, advisoryID string
	for id, f := range ledger.Findings {
		if f.Disposition == reviewcontract.ApprovalBlocking {
			blockingID = id
		} else {
			advisoryID = id
		}
	}

	// Advance PR #10 head to Round 2 commit.
	head2SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn len(v) > 3 && v == \"allow\"\n}\n", "round 2 fix")
	pr10.HeadSHA = head2SHA
	ghFake.setHead(10, head2SHA)
	if err := store.WriteSCMObservation(ctx, pr10, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}

	strictOut2, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL})
	if err != nil || len(strictOut2.CreatedRuns) != 1 {
		t.Fatalf("TriggerAutoWithOptions PR #10 round 2 = (%+v, %v)", strictOut2, err)
	}
	run2, _, _ := store.GetReviewRun(ctx, strictOut2.CreatedRuns[0].ID)

	priorTransitions := make([]reviewcontract.PriorFinding, 0, len(run2.AssessmentAuthority.PriorFindings))
	for _, pf := range run2.AssessmentAuthority.PriorFindings {
		priorTransitions = append(priorTransitions, reviewcontract.PriorFinding{
			ID: pf.ID, Transition: reviewcontract.PriorResolved, Reason: "validated token guard added", EvidenceIDs: []string{"static-output"},
		})
	}
	_ = blockingID
	_ = advisoryID

	// Fail closed when omitting outstanding prior finding.
	omittedPrior := buildDaemonStrictAssessment(t, run2, repoDir, receipts, nil, priorTransitions)
	omittedPrior.Prior = []reviewcontract.PriorFinding{}
	if _, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "omit prior finding", Assessment: &omittedPrior,
	}}); err == nil {
		t.Fatal("omitting prior outstanding finding must be rejected fail closed")
	}

	// Simulate ambiguous GitHub receipt loss on Round 2 + replay after daemon restart -> idempotent single publish/debit.
	ghFake.mu.Lock()
	ghFake.failFirstPost500 = true
	ghFake.mu.Unlock()
	assess2 := buildDaemonStrictAssessment(t, run2, repoDir, receipts, nil, priorTransitions)
	res2, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "clean approval after resolution", Assessment: &assess2,
	}})
	if err != nil || len(res2) != 1 || res2[0].Verdict != domain.VerdictApproved || res2[0].GithubReviewState != domain.GithubReviewStateApproved {
		t.Fatalf("Round 2 lost-receipt reconciliation outcome = %+v err=%v", res2, err)
	}
	postsAfter2, storedAfter2 := ghFake.totalReviews()
	if postsAfter2 != 2 || storedAfter2 != 2 {
		t.Fatalf("posts=%d stored=%d after round 2, want 2/2", postsAfter2, storedAfter2)
	}

	// Replay identical submission after closing & restarting daemon SQLite store: no duplicate publish/debit.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, _, router = startStrictDaemonTestHarness(
		t, dataDir, repoDir, ownerToken,
		reviewauthority.StrictPilotConfig{Enabled: true, Cohort: cohort},
		ghFake, receipts, reopened,
	)
	replayRes, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "clean approval after resolution", Assessment: &assess2,
	}})
	if err != nil || len(replayRes) != 1 || replayRes[0].GithubReviewID != res2[0].GithubReviewID {
		t.Fatalf("replay after restart = %+v err=%v", replayRes, err)
	}
	postsReplay, storedReplay := ghFake.totalReviews()
	if postsReplay != 2 || storedReplay != 2 {
		t.Fatalf("replay duplicated external GitHub writes: posts=%d stored=%d", postsReplay, storedReplay)
	}
	budget2, err := store.GetStoredAutoReviewRoundBudget(ctx, pr10URL, head2SHA)
	if err != nil || budget2.RoundsUsed != 2 {
		t.Fatalf("round budget after replay = %+v err=%v, want RoundsUsed=2", budget2, err)
	}

	// #57 round cap exhaustion blocks Round 3 when limit is 2.
	head3SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn len(v) > 4\n}\n", "round 3 commit")
	pr10.HeadSHA = head3SHA
	ghFake.setHead(10, head3SHA)
	if err := store.WriteSCMObservation(ctx, pr10, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if _, err := revSvc.AuthorizePRReviewRounds(ctx, strictWorker, pr10URL, intPtr(2), "enforce 2 round cap"); err != nil {
		t.Fatal(err)
	}
	cappedOut, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL})
	if err != nil {
		t.Fatalf("TriggerAutoWithOptions at exhausted cap returned unexpected err: %v", err)
	}
	if len(cappedOut.CreatedRuns) != 0 {
		t.Fatalf("exhausted #57 round budget created new run unexpectedly: %+v", cappedOut.CreatedRuns)
	}

	// Revoking the active policy updates GET /api/v1/reviews/strict-pilot to "revoked" and blocks new strict launches.
	revBody, revStatus := doRouterJSON(t, router, http.MethodPost, "/api/v1/projects/proj-1/review-authority/owner-v1/revoke", `{"authorizationReason":"test revocation fail closed"}`, ownerToken)
	if revStatus != http.StatusOK || !strings.Contains(string(revBody), `"active":false`) {
		t.Fatalf("POST review-authority/revoke = %d body=%s", revStatus, revBody)
	}
	pilotBody, pilotStatus := doRouterJSON(t, router, http.MethodGet, "/api/v1/reviews/strict-pilot", "", ownerToken)
	if pilotStatus != http.StatusOK || !strings.Contains(string(pilotBody), `"authorityState":"revoked"`) || !strings.Contains(string(pilotBody), `"incrementalEnabled":false`) {
		t.Fatalf("GET strict-pilot after revoke = %d body=%s", pilotStatus, pilotBody)
	}
	if _, err := revSvc.AuthorizePRReviewRounds(ctx, strictWorker, pr10URL, intPtr(5), "lift cap to verify revoked authority fail closed"); err != nil {
		t.Fatal(err)
	}
	if _, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL}); err == nil {
		t.Fatal("strict launch with revoked policy must fail closed")
	}

	// Owner stop/rollback via POST /api/v1/reviews/strict-pilot/stop:
	// pauses new enrollment while preserving strict continuity on PR #10 across restart.
	stopBody, stopStatus := doRouterJSON(t, router, http.MethodPost, "/api/v1/reviews/strict-pilot/stop", `{"authorizationReason":"pause pilot after round 2"}`, ownerToken)
	if stopStatus != http.StatusOK || !strings.Contains(string(stopBody), `"enrollmentPaused":true`) {
		t.Fatalf("POST strict-pilot/stop = %d body=%s", stopStatus, stopBody)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopenedAfterStop, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, _, _ = startStrictDaemonTestHarness(
		t, dataDir, repoDir, ownerToken,
		reviewauthority.StrictPilotConfig{Enabled: false}, // config turned off on rollback
		ghFake, receipts, reopenedAfterStop,
	)
	pr12 := domain.PullRequest{
		URL:      pr12URL,
		Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 12, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human",
	}
	postStopWorker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr12, "rt-w12")

	// New unrelated PR #12 runs legacy cleanly after rollback.
	postStopLegacy, err := revSvc.TriggerAutoWithOptions(ctx, postStopWorker, reviewcore.TriggerOptions{PRURL: pr12URL})
	if err != nil || len(postStopLegacy.CreatedRuns) != 1 || postStopLegacy.CreatedRuns[0].StrictPlanDigest != "" {
		t.Fatalf("new PR #12 after rollback = (%+v, %v), want legacy", postStopLegacy, err)
	}
	// Existing strict PR #10 preserves continuity and blocks legacy bypass (both manual and auto)!
	if _, err := revSvc.TriggerRequested(ctx, strictWorker, reviewsvc.TriggerRequest{Source: domain.ReviewTriggerManual, PRURL: pr10URL}); err == nil {
		t.Fatal("manual legacy bypass on rolled-back strict PR #10 must fail closed")
	}
	if _, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL}); err == nil {
		t.Fatal("auto legacy bypass on rolled-back strict PR #10 with disabled selector must fail closed")
	}
	listedAfterRollback, err := revSvc.List(ctx, strictWorker)
	if err != nil || len(listedAfterRollback.Reviews) != 1 || listedAfterRollback.Reviews[0].StrictReview == nil {
		t.Fatalf("List after rollback = %+v err=%v", listedAfterRollback, err)
	}
	if listedAfterRollback.Reviews[0].StrictReview.EnrollmentState != "continuity_locked" || listedAfterRollback.Reviews[0].StrictReview.EffectiveMode != "blocked" {
		t.Fatalf("rolled-back strict status = %+v, want continuity_locked/blocked", listedAfterRollback.Reviews[0].StrictReview)
	}
}

func intPtr(v int) *int { return &v }
