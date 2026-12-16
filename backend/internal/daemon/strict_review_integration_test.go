package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/sha1" //nolint:gosec // Git blob object digests use SHA-1 to match git hash-object.
	"crypto/sha256"
	"database/sql"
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
	"reflect"
	"sort"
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
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewreceipt"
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
	checksByHead     map[string][]map[string]any
	reviewsByPR      map[int][]strictFakeGitHubReview
	postCount        int
	failFirstPost500 bool
	nextID           int64
}

func newStrictFakeGitHubServer(t *testing.T) *strictFakeGitHubServer {
	t.Helper()
	f := &strictFakeGitHubServer{
		heads:        map[int]string{},
		baseSHAs:     map[int]string{},
		checksByHead: map[string][]map[string]any{},
		reviewsByPR:  map[int][]strictFakeGitHubReview{},
		nextID:       100,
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
			} else if idx := strings.Index(payload.Query, "number:"); idx >= 0 {
				rest := strings.TrimSpace(payload.Query[idx+len("number:"):])
				end := 0
				for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
					end++
				}
				if end > 0 {
					if parsed, convErr := strconv.Atoi(rest[:end]); convErr == nil && parsed > 0 {
						prNum = parsed
					}
				}
			}
			f.mu.Lock()
			head := f.heads[prNum]
			base := f.baseSHAs[prNum]
			checks := f.checksByHead[head]
			f.mu.Unlock()
			rollupJSON := "null"
			if len(checks) > 0 {
				encoded, _ := json.Marshal(map[string]any{
					"state": "SUCCESS",
					"contexts": map[string]any{
						"nodes":    checks,
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
					},
				})
				rollupJSON = string(encoded)
			}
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
				"commits": {"nodes": [{"commit": {"oid": %q, "statusCheckRollup": %s}}]}
			}`, prNum, prNum, prURL, prNum, base, prNum, head, head, rollupJSON)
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

func (f *strictFakeGitHubServer) setPassedChecks(headSHA string, names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(names) == 0 {
		delete(f.checksByHead, headSHA)
		return
	}
	var nodes []map[string]any
	for _, name := range names {
		nodes = append(nodes, map[string]any{
			"__typename": "StatusContext",
			"context":    name,
			"state":      "SUCCESS",
			"targetUrl":  "https://github.com/acme/app/checks",
		})
	}
	f.checksByHead[headSHA] = nodes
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

func startRealProductionStrictHarness(
	t *testing.T,
	dataDir, repoDir, ownerToken string,
	strictCfg reviewauthority.StrictPilotConfig,
	receiptsCfg config.StrictReviewReceiptConfig,
	ghFake *strictFakeGitHubServer,
	store *sqlite.Store,
	cfgOpts ...func(*config.Config),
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
		DataDir:              dataDir,
		RunFilePath:          filepath.Join(dataDir, "running.json"),
		Agent:                string(domain.HarnessCodex),
		StrictFullReview:     strictCfg,
		StrictReviewReceipts: receiptsCfg,
	}
	for _, opt := range cfgOpts {
		opt(&cfg)
	}
	t.Cleanup(func() {
		_ = filepath.Walk(filepath.Join(dataDir, "review-evidence"), func(p string, info os.FileInfo, _ error) error {
			if info == nil {
				return nil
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
	// Invoke the actual production startSession constructor with zero fake receipt injection.
	sessSvc, revSvc, _, err := startSession(
		context.Background(), cfg, ghAuth, rt, store, lcm, nil, messenger, telemetryadapter.NoopSink{},
		&strictFakeNotifications{}, agents, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, &strictFakeThreadRefresher{}, log,
	)
	if err != nil {
		t.Fatalf("startSession: %v", err)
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

func TestDaemonProductionStrictUnreadyReceiptRefusalAndLegacyIsolation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const (
		ownerToken = "eval-owner-capability-secret-token-32ch"
		pr10URL    = "https://github.com/acme/app/pull/10"
		pr11URL    = "https://github.com/acme/app/pull/11"
	)
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	ghFake.setBase(11, baseSHA)
	ghFake.setHead(11, head1SHA)

	// Configure a snapshot_verifier with a missing binary via the actual production config.
	store, revSvc, _, router := startRealProductionStrictHarness(
		t, dataDir, repoDir, ownerToken,
		reviewauthority.StrictPilotConfig{
			Enabled: true,
			Cohort: []reviewauthority.StrictCohortEntry{
				{ProjectID: "proj-1", PRURL: pr10URL, SourceID: "owner-v1"},
			},
		},
		config.StrictReviewReceiptConfig{
			Producers: []config.StrictReviewReceiptProducerConfig{{
				ID:            "snap-verifier",
				Kind:          "verifier",
				Mode:          config.StrictReceiptModeSnapshotVerifier,
				Command:       []string{filepath.Join(t.TempDir(), "does-not-exist-verifier")},
				CoverageUnits: []string{"component:strict-runtime"},
			}},
		},
		ghFake, nil,
	)

	pr10 := domain.PullRequest{URL: pr10URL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app", Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	pr11 := domain.PullRequest{URL: pr11URL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app", Number: 11, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	strictWorker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr10, "rt-w10")
	legacyWorker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr11, "rt-w11")

	pol := strictIntegrationPolicy("owner-v1")
	pol.EvidenceProducers = []reviewcontract.EvidenceProducer{{
		ID: "snap-verifier", Kind: "verifier", Description: "Real snapshot verifier",
	}}
	registerBody, _ := json.Marshal(map[string]any{
		"policy":              pol,
		"authorizationReason": "seed owner policy",
	})
	if raw, st := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/owner-v1", string(registerBody), ownerToken); st != http.StatusCreated {
		t.Fatalf("PUT review-authority = %d body=%s", st, raw)
	}

	// Diagnostics expose exact unready receipt status while incremental stays disabled.
	pilotBody, pilotStatus := doRouterJSON(t, router, http.MethodGet, "/api/v1/reviews/strict-pilot", "", ownerToken)
	if pilotStatus != http.StatusOK {
		t.Fatalf("GET strict-pilot = %d body=%s", pilotStatus, pilotBody)
	}
	var pilotResp controllers.StrictPilotStatusResponse
	if err := json.Unmarshal(pilotBody, &pilotResp); err != nil {
		t.Fatal(err)
	}
	if pilotResp.Pilot.TrustedReceiptReady || pilotResp.Pilot.IncrementalEnabled || pilotResp.Pilot.ReceiptReadinessError == "" || len(pilotResp.Pilot.ReceiptProducers) != 1 || pilotResp.Pilot.ReceiptProducers[0].Ready {
		t.Fatalf("unexpected pilot readiness = %+v", pilotResp.Pilot)
	}

	// Enrolled PR #10 reports blocked and refuses launch (no round debit); unrelated PR #11 runs legacy cleanly.
	listedStrict, err := revSvc.List(ctx, strictWorker)
	if err != nil || len(listedStrict.Reviews) != 1 || listedStrict.Reviews[0].StrictReview == nil || listedStrict.Reviews[0].StrictReview.EnrollmentState != "blocked" {
		t.Fatalf("strictWorker List = %+v err=%v", listedStrict, err)
	}
	if _, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL}); err == nil {
		t.Fatal("expected strict launch refusal when configured receipt producer dependency is missing")
	}
	legacyTrig, err := revSvc.TriggerAutoWithOptions(ctx, legacyWorker, reviewcore.TriggerOptions{PRURL: pr11URL})
	if err != nil || len(legacyTrig.CreatedRuns) != 1 || legacyTrig.CreatedRuns[0].StrictPlanDigest != "" {
		t.Fatalf("unrelated PR #11 TriggerAutoWithOptions = (%+v, %v), want legacy launch", legacyTrig, err)
	}
}

func TestDaemonProductionStrictReceiptsAndOwnerHoldAdjudication(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const (
		ownerToken = "eval-owner-capability-secret-token-32ch"
		pr10URL    = "https://github.com/acme/app/pull/10"
		pr12URL    = "https://github.com/acme/app/pull/12"
	)

	_, extPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	extPub := extPriv.Public().(ed25519.PublicKey)

	verifierScript := filepath.Join(t.TempDir(), "strict-verifier.sh")
	verifierSrc := `#!/bin/sh
set -eu
test -n "$AO_REVIEW_RUN_ID"
test -s "$AO_REVIEW_SNAPSHOT_DIR/backend/app.go"
test -s "$AO_REVIEW_PATCH_PATH"
grep -q '^package app$' backend/app.go
grep -q 'func Guard(v string) bool' backend/app.go
if command -v gofmt >/dev/null 2>&1; then
  test -z "$(gofmt -l backend/app.go)"
fi
printf '{"coverageUnitIds":["rule:api_architecture_contract","rule:essential_test_coverage","rule:mandatory_project_rule","supported-input:backend","excluded-input:release"]}\n'
`
	if err := os.WriteFile(verifierScript, []byte(verifierSrc), 0o700); err != nil {
		t.Fatal(err)
	}

	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	// Deliberately omit ci/unit on head1SHA so github_checks producer withholds receipt on Round 1.

	receiptsCfg := config.StrictReviewReceiptConfig{
		Producers: []config.StrictReviewReceiptProducerConfig{
			{
				ID:             "gh-checks",
				Kind:           "github-checks",
				Mode:           config.StrictReceiptModeGitHubChecks,
				RequiredChecks: []string{"ci/unit"},
				CoverageUnits:  []string{"acceptance:AC-1", "rule:acceptance_violation", "rule:correctness", "rule:regression", "rule:security_data_integrity"},
			},
			{
				ID:            "snap-verifier",
				Kind:          "verifier",
				Mode:          config.StrictReceiptModeSnapshotVerifier,
				Command:       []string{verifierScript},
				CoverageUnits: []string{"rule:api_architecture_contract", "rule:essential_test_coverage", "rule:mandatory_project_rule", "supported-input:backend", "excluded-input:release"},
			},
			{
				ID:        "ext-finding-attestor",
				Kind:      "finding-attestor",
				Mode:      config.StrictReceiptModeExternalEd25519,
				KeyID:     "k1",
				PublicKey: reviewreceipt.FormatPublicKey(extPub),
			},
		},
	}
	pilotCfg := reviewauthority.StrictPilotConfig{
		Enabled: true,
		Cohort:  []reviewauthority.StrictCohortEntry{{ProjectID: "proj-1", PRURL: pr10URL, SourceID: "owner-v1"}},
	}

	store, revSvc, rt, router := startRealProductionStrictHarness(
		t, dataDir, repoDir, ownerToken, pilotCfg, receiptsCfg, ghFake, nil,
	)

	pr10 := domain.PullRequest{URL: pr10URL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app", Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	strictWorker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr10, "rt-w10")

	pol := strictIntegrationPolicy("owner-v1")
	pol.EvidenceProducers = []reviewcontract.EvidenceProducer{
		{ID: "gh-checks", Kind: "github-checks", Description: "GitHub commit checks"},
		{ID: "snap-verifier", Kind: "verifier", Description: "Pinned snapshot verifier"},
		{ID: "ext-finding-attestor", Kind: "finding-attestor", Description: "External signed finding attestor"},
	}
	latePackets := 2
	pol.PerPRAllowances.LateRepairPackets = &latePackets
	regBody, _ := json.Marshal(map[string]any{"policy": pol, "authorizationReason": "enable real receipt producers"})
	if raw, st := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/owner-v1", string(regBody), ownerToken); st != http.StatusCreated {
		t.Fatalf("PUT review-authority = %d body=%s", st, raw)
	}

	// Pilot status exposes ready receipt producers.
	pilotBody, _ := doRouterJSON(t, router, http.MethodGet, "/api/v1/reviews/strict-pilot", "", ownerToken)
	var pilotResp controllers.StrictPilotStatusResponse
	_ = json.Unmarshal(pilotBody, &pilotResp)
	if !pilotResp.Pilot.TrustedReceiptReady || pilotResp.Pilot.IncrementalEnabled || len(pilotResp.Pilot.ReceiptProducers) != 3 {
		t.Fatalf("pilot status = %+v", pilotResp.Pilot)
	}

	// Round 1: ci/unit check is NOT yet passing -> github_checks producer withholds passing receipt.
	// Submitting a clean claim fails closed into hold (`trusted_receipt_unavailable`), zero GitHub post, #57 round used = 1.
	trig1, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL})
	if err != nil || len(trig1.CreatedRuns) != 1 {
		t.Fatalf("Round 1 TriggerAutoWithOptions = (%+v, %v)", trig1, err)
	}
	run1 := trig1.CreatedRuns[0]
	auth1 := run1.AssessmentAuthority
	pin1, _ := auth1.Policy.Pin()
	accDigest1, _ := reviewcontract.SnapshotDigest(auth1.Acceptance)
	evStore := reviewcore.NewGitReviewEvidenceStore(dataDir)
	view1, err := evStore.Resolve(ctx, *run1.EvidencePlan)
	if err != nil {
		t.Fatal(err)
	}
	file1Bytes, _ := os.ReadFile(filepath.Join(view1.WorkspacePath, "backend", "app.go"))
	span1 := makeSpanRef(t, "s-entry", head1SHA, "backend/app.go", file1Bytes, 3, 5, reviewcontract.EvidenceEntry)
	span2 := makeSpanRef(t, "s-branch", head1SHA, "backend/app.go", file1Bytes, 1, 5, reviewcontract.EvidenceBranch)
	span3 := makeSpanRef(t, "s-output", head1SHA, "backend/app.go", file1Bytes, 4, 4, reviewcontract.EvidenceOutput)

	// Fake/unauthenticated receipt digest cited without daemon storage triggers hold.
	cov1 := make([]reviewcontract.CoverageUnit, 0, len(auth1.RequiredCoverage))
	ev1 := []reviewcontract.EvidenceReference{span1, span2, span3}
	for i, cuID := range auth1.RequiredCoverage {
		eid := fmt.Sprintf("rcpt-cov-%d", i)
		ev1 = append(ev1, reviewcontract.EvidenceReference{
			ID: eid, Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
			HeadSHA: head1SHA, ProducerID: "gh-checks",
			ReceiptSHA256: reviewcontract.TextDigest("unverified-" + cuID),
			SubjectSHA256: reviewreceipt.CoverageSubjectDigest(run1.ID, run1.PRURL, head1SHA, run1.StrictPlanDigest, pin1.Digest, cuID, []string{eid}),
		})
		cov1 = append(cov1, reviewcontract.CoverageUnit{ID: cuID, Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{eid}})
	}
	// Also test forged external Ed25519 receipt rejection on POST /reviews/runs/{runId}/receipts.
	forgedPayload := reviewreceipt.ReceiptPayload{
		Version: reviewreceipt.Version, ProducerID: "ext-finding-attestor", ProducerKind: "finding-attestor",
		RunID: run1.ID, PRURL: pr10URL, BaseSHA: baseSHA, TargetSHA: head1SHA, PlanDigest: run1.StrictPlanDigest,
		PolicyDigest: pin1.Digest, EvidencePlanID: run1.EvidencePlan.EvidenceID,
		SubjectSHA256: reviewcontract.TextDigest("forged"), IssuedAt: time.Now().UTC(),
	}
	forgedSigned, _, _ := reviewreceipt.SignReceipt(forgedPayload, "k1", extPriv)
	forgedSigned.Payload.SubjectSHA256 = reviewcontract.TextDigest("mutated-after-sign")
	forgedJSON, _ := json.Marshal(forgedSigned)
	if _, st := doRouterJSON(t, router, http.MethodPost, "/api/v1/reviews/runs/"+run1.ID+"/receipts", string(forgedJSON), ownerToken); st != http.StatusUnprocessableEntity {
		t.Fatalf("forged receipt submission status = %d, want 422", st)
	}

	assess1 := reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: run1.ID, TargetSHA: head1SHA, Policy: pin1,
		Acceptance: auth1.Acceptance, AcceptanceDigest: accDigest1, PlanDigest: run1.StrictPlanDigest,
		Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: cov1, Evidence: ev1, Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{},
	}
	res1, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run1.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove, Assessment: &assess1,
	}})
	if err != nil || len(res1) != 1 || res1[0].Verdict != domain.VerdictNone {
		t.Fatalf("Round 1 submit = (%+v, %v), want VerdictNone hold", res1, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 0 || len(rt.messages()) != 0 {
		t.Fatalf("held Round 1 caused external side effects: posts=%d msgs=%d", posts, len(rt.messages()))
	}

	// Owner hold inspection sees active hold + 0 held findings.
	holdRaw, holdSt := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold?prUrl=%s", strictWorker, pr10URL), "", ownerToken)
	if holdSt != http.StatusOK {
		t.Fatalf("GET hold = %d body=%s", holdSt, holdRaw)
	}
	var holdResp controllers.ReviewHoldInspectionResponse
	_ = json.Unmarshal(holdRaw, &holdResp)
	if !holdResp.HoldActive || holdResp.HoldReason == "" {
		t.Fatalf("holdResp = %+v, want active hold", holdResp)
	}

	// Missing owner capability token on hold endpoints is rejected.
	if _, st := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold", strictWorker), "", "wrong-token"); st != http.StatusForbidden {
		t.Fatalf("unauthorized GET hold = %d, want 403", st)
	}

	// Push head2SHA + pass ci/unit on head2SHA, then recover hold with verified immutable Git span.
	head2SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn v != \"\"\n}\n", "round 2 commit")
	pr10.HeadSHA = head2SHA
	ghFake.setHead(10, head2SHA)
	ghFake.setPassedChecks(head2SHA, "ci/unit")
	if err := store.WriteSCMObservation(ctx, pr10, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	head2Bytes, _ := os.ReadFile(filepath.Join(repoDir, "backend", "app.go"))
	spanHead2 := makeSpanRef(t, "s-repair-h2", head2SHA, "backend/app.go", head2Bytes, 1, 5, reviewcontract.EvidenceRepair)

	// Unverified/tampered span fails closed on POST /hold/recover.
	tamperedSpan := spanHead2
	tamperedSpan.ContentSHA256 = reviewcontract.TextDigest("forged span bytes")
	tamperedRecover, _ := json.Marshal(map[string]any{
		"adjudicationId": "adj-tampered", "expectedRevision": holdResp.Revision,
		"targetSha": head1SHA, "currentHeadSha": head2SHA,
		"evidence": []reviewcontract.EvidenceReference{tamperedSpan}, "reason": "tampered test",
	})
	if _, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", strictWorker), string(tamperedRecover), ownerToken); st != http.StatusUnprocessableEntity {
		t.Fatalf("tampered recover status = %d, want 422", st)
	}

	// Stale revision fails with 409 Conflict.
	staleRecover, _ := json.Marshal(map[string]any{
		"adjudicationId": "adj-stale", "expectedRevision": holdResp.Revision + 9,
		"targetSha": head1SHA, "currentHeadSha": head2SHA,
		"evidence": []reviewcontract.EvidenceReference{spanHead2}, "reason": "stale rev",
	})
	if _, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", strictWorker), string(staleRecover), ownerToken); st != http.StatusConflict {
		t.Fatalf("stale recover status = %d, want 409", st)
	}

	// Real verified recover succeeds and replays idempotently without consuming a #57 round.
	validRecover, _ := json.Marshal(map[string]any{
		"adjudicationId": "adj-r1", "expectedRevision": holdResp.Revision,
		"expectedHoldReason": holdResp.HoldReason,
		"targetSha":          head1SHA, "currentHeadSha": head2SHA,
		"evidence": []reviewcontract.EvidenceReference{spanHead2}, "reason": "owner authorizes rereview on fixed commit",
	})
	if recRaw, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", strictWorker), string(validRecover), ownerToken); st != http.StatusOK || !strings.Contains(string(recRaw), `"holdActive":false`) {
		t.Fatalf("POST hold/recover = %d body=%s", st, recRaw)
	}
	if repRaw, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", strictWorker), string(validRecover), ownerToken); st != http.StatusOK || !strings.Contains(string(repRaw), `"replay":true`) {
		t.Fatalf("replay POST hold/recover = %d body=%s", st, repRaw)
	}

	// Restart daemon via actual startSession(...) constructor; hold remains cleared cleanly.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened1, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, rt, router = startRealProductionStrictHarness(
		t, dataDir, repoDir, ownerToken, pilotCfg, receiptsCfg, ghFake, reopened1,
	)

	// Round 2 on head2SHA: daemon runs github_checks + snapshot_verifier automatically!
	trig2, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL})
	if err != nil || len(trig2.CreatedRuns) != 1 {
		t.Fatalf("Round 2 TriggerAutoWithOptions = (%+v, %v)", trig2, err)
	}
	run2 := trig2.CreatedRuns[0]
	auth2 := run2.AssessmentAuthority
	pin2, _ := auth2.Policy.Pin()
	accDigest2, _ := reviewcontract.SnapshotDigest(auth2.Acceptance)

	rcptRaw, rcptSt := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", strictWorker, run2.ID), "", ownerToken)
	if rcptSt != http.StatusOK {
		t.Fatalf("GET receipts = %d body=%s", rcptSt, rcptRaw)
	}
	var rcptList controllers.ListTrustedReviewReceiptsResponse
	_ = json.Unmarshal(rcptRaw, &rcptList)
	if len(rcptList.Receipts) == 0 {
		t.Fatalf("expected daemon-produced github_checks/snapshot_verifier receipts, got 0")
	}

	// Submit external Ed25519 receipt attesting a real actionable finding on head2SHA -> posts REQUEST_CHANGES & hands off feedback!
	ev2Store := reviewcore.NewGitReviewEvidenceStore(dataDir)
	view2, err := ev2Store.Resolve(ctx, *run2.EvidencePlan)
	if err != nil {
		t.Fatal(err)
	}
	view2Bytes, _ := os.ReadFile(filepath.Join(view2.WorkspacePath, "backend", "app.go"))
	r2Span := makeSpanRef(t, "s-f2", head2SHA, "backend/app.go", view2Bytes, 3, 5, reviewcontract.EvidenceEntry)
	r2Branch := makeSpanRef(t, "s-b2", head2SHA, "backend/app.go", view2Bytes, 1, 5, reviewcontract.EvidenceBranch)
	r2Out := makeSpanRef(t, "s-o2", head2SHA, "backend/app.go", view2Bytes, 4, 4, reviewcontract.EvidenceOutput)
	r2Repair := makeSpanRef(t, "s-rep2", head2SHA, "backend/app.go", view2Bytes, 3, 5, reviewcontract.EvidenceRepair)

	covRefs2, covUnits2 := buildReceiptCoverageFromDaemonRefs(head2SHA, auth2.RequiredCoverage, rcptList.Receipts)
	findingObj := reviewcontract.Finding{
		ID: "f-local-1", RuleID: reviewcontract.RuleAcceptanceViolation, CoverageUnitID: "acceptance:AC-1", AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginLateDiscovery,
		Disposition: reviewcontract.ApprovalBlocking, RepairAuthorization: reviewcontract.RepairLateBounded, RepairBoundaryID: "local-guard",
		RepairScope:    &reviewcontract.RepairScope{Files: []string{"backend/app.go"}, ChangedLines: 1},
		OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
		Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
		EvidenceStrength: reviewcontract.EvidenceCurrentStatic, Urgency: reviewcontract.UrgencyBeforeAcceptance,
		Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{
			Title: "Whitespace token accepted", Trigger: "v is whitespace", Preconditions: "caller calls Guard",
			Expected: "false returned for whitespace-only input", Oracle: "AC-1", Actual: "only compares empty string",
			Impact: "invalid token passes guard", Affected: "backend/app.go", ConsideredGuards: "none",
			WhyDeferralFails: "mandatory AC-1", ProposedRepair: "use strings.TrimSpace",
			RepairBoundary: "local-guard", Verification: "unit test",
		},
		EvidenceIDs: []string{"s-f2", "s-b2", "s-o2", "s-rep2", "ext-rcpt-1"},
	}
	findEnc, _ := json.Marshal(findingObj)
	findDigest := reviewcontract.TextDigest(string(findEnc))
	signedExt, extSHA, err := reviewreceipt.SignReceipt(reviewreceipt.ReceiptPayload{
		Version: reviewreceipt.Version, ProducerID: "ext-finding-attestor", ProducerKind: "finding-attestor",
		RunID: run2.ID, PRURL: pr10URL, BaseSHA: baseSHA, TargetSHA: head2SHA,
		PlanDigest: run2.StrictPlanDigest, PolicyDigest: pin2.Digest, EvidencePlanID: run2.EvidencePlan.EvidenceID,
		SubjectSHA256: findDigest, FindingDigest: findDigest,
		VerifiedSpans: []reviewcontract.EvidenceReference{r2Span}, IssuedAt: time.Now().UTC(),
	}, "k1", extPriv)
	if err != nil {
		t.Fatal(err)
	}
	extBody, _ := json.Marshal(signedExt)
	if _, st := doRouterJSON(t, router, http.MethodPost, "/api/v1/reviews/runs/"+run2.ID+"/receipts", string(extBody), ownerToken); st != http.StatusCreated {
		t.Fatalf("POST signed external receipt status = %d", st)
	}

	ev2All := append([]reviewcontract.EvidenceReference{r2Span, r2Branch, r2Out, r2Repair, {
		ID: "ext-rcpt-1", Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
		HeadSHA: head2SHA, ProducerID: "ext-finding-attestor", ReceiptSHA256: extSHA, SubjectSHA256: findDigest,
	}}, covRefs2...)
	assess2 := reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: run2.ID, TargetSHA: head2SHA, Policy: pin2,
		Acceptance: auth2.Acceptance, AcceptanceDigest: accDigest2, PlanDigest: run2.StrictPlanDigest,
		Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: covUnits2, Evidence: ev2All, Prior: []reviewcontract.PriorFinding{},
		Findings: []reviewcontract.Finding{findingObj},
	}
	res2, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictChangesRequested, Event: githubreview.EventRequestChanges,
		Body: "Whitespace tokens must be rejected.", Assessment: &assess2,
	}})
	if err != nil || len(res2) != 1 || res2[0].Verdict != domain.VerdictChangesRequested || res2[0].GithubReviewID == "" {
		t.Fatalf("Round 2 submit = (%+v, %v), want VerdictChangesRequested + GitHub review", res2, err)
	}
	if len(rt.messages()) != 1 {
		t.Fatalf("expected 1 worker feedback delivery after actionable finding, got %d", len(rt.messages()))
	}

	// Commit head3SHA resolving the finding; first verify omitting prior finding fails closed, then complete clean pass!
	head3SHA := commitStrictRepoHead(t, repoDir, "package app\n\nimport \"strings\"\n\nfunc Guard(v string) bool {\n\treturn strings.TrimSpace(v) != \"\"\n}\n", "round 3 trim fix")
	pr10.HeadSHA = head3SHA
	ghFake.setHead(10, head3SHA)
	ghFake.setPassedChecks(head3SHA, "ci/unit")
	if err := store.WriteSCMObservation(ctx, pr10, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	trig3, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL})
	if err != nil || len(trig3.CreatedRuns) != 1 {
		t.Fatalf("Round 3 TriggerAutoWithOptions = (%+v, %v)", trig3, err)
	}
	run3 := trig3.CreatedRuns[0]
	auth3 := run3.AssessmentAuthority
	if len(auth3.PriorFindings) != 1 {
		t.Fatalf("Round 3 auth3.PriorFindings = %+v, want 1", auth3.PriorFindings)
	}
	pin3, _ := auth3.Policy.Pin()
	accDigest3, _ := reviewcontract.SnapshotDigest(auth3.Acceptance)
	rcpt3Raw, _ := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", strictWorker, run3.ID), "", ownerToken)
	var rcpt3List controllers.ListTrustedReviewReceiptsResponse
	_ = json.Unmarshal(rcpt3Raw, &rcpt3List)
	covRefs3, covUnits3 := buildReceiptCoverageFromDaemonRefs(head3SHA, auth3.RequiredCoverage, rcpt3List.Receipts)
	view3, err := ev2Store.Resolve(ctx, *run3.EvidencePlan)
	if err != nil {
		t.Fatal(err)
	}
	view3Bytes, _ := os.ReadFile(filepath.Join(view3.WorkspacePath, "backend", "app.go"))
	r3Span := makeSpanRef(t, "s-repair-3", head3SHA, "backend/app.go", view3Bytes, 5, 7, reviewcontract.EvidenceRepair)
	r3Branch := makeSpanRef(t, "s-b3", head3SHA, "backend/app.go", view3Bytes, 1, 7, reviewcontract.EvidenceBranch)
	r3Out := makeSpanRef(t, "s-o3", head3SHA, "backend/app.go", view3Bytes, 6, 6, reviewcontract.EvidenceOutput)
	ev3All := append([]reviewcontract.EvidenceReference{r3Span, r3Branch, r3Out}, covRefs3...)

	// Submitting while omitting outstanding prior finding is rejected fail-closed!
	omittedPrior := reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: run3.ID, TargetSHA: head3SHA, Policy: pin3,
		Acceptance: auth3.Acceptance, AcceptanceDigest: accDigest3, PlanDigest: run3.StrictPlanDigest,
		Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: covUnits3, Evidence: ev3All, Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{},
	}
	if _, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run3.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove, Assessment: &omittedPrior,
	}}); err == nil {
		t.Fatal("omitted prior finding assessment should fail closed")
	}

	// Clean resolved assessment with real daemon receipts approves & posts GitHub APPROVE.
	cleanAssess := omittedPrior
	cleanAssess.Prior = []reviewcontract.PriorFinding{{
		ID: auth3.PriorFindings[0].ID, Transition: reviewcontract.PriorResolved, EvidenceIDs: []string{"s-repair-3"},
	}}
	res3, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run3.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "TrimSpace fix verified.", Assessment: &cleanAssess,
	}})
	if err != nil || len(res3) != 1 || res3[0].Verdict != domain.VerdictApproved || res3[0].GithubReviewID == "" {
		t.Fatalf("Round 3 clean approval = (%+v, %v)", res3, err)
	}
	postsBeforeRestart, storedBeforeRestart := ghFake.totalReviews()
	if postsBeforeRestart != 2 || storedBeforeRestart != 2 {
		t.Fatalf("GitHub reviews = (%d, %d), want (2, 2)", postsBeforeRestart, storedBeforeRestart)
	}

	// Restart daemon again + replay SubmitMany: zero duplicate GitHub publication, budget debit, or handoff!
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened2, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, _, router = startRealProductionStrictHarness(
		t, dataDir, repoDir, ownerToken, pilotCfg, receiptsCfg, ghFake, reopened2,
	)
	replay3, err := revSvc.SubmitMany(ctx, strictWorker, []reviewsvc.SubmittedReview{{
		RunID: run3.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "TrimSpace fix verified.", Assessment: &cleanAssess,
	}})
	if err != nil || len(replay3) != 1 || replay3[0].GithubReviewID != res3[0].GithubReviewID {
		t.Fatalf("replay3 = (%+v, %v)", replay3, err)
	}
	postsAfterReplay, storedAfterReplay := ghFake.totalReviews()
	if postsAfterReplay != 2 || storedAfterReplay != 2 {
		t.Fatalf("replay duplicated GitHub writes: (%d, %d)", postsAfterReplay, storedAfterReplay)
	}

	// Replay submit uses explicit same-commit hold & dispose flow or replay checks:
	// First verify idempotent replay on clean approval, then also test stop & rollback continuity.
	if _, st := doRouterJSON(t, router, http.MethodPost, "/api/v1/reviews/strict-pilot/stop", `{"authorizationReason":"smoke rollback"}`, ownerToken); st != http.StatusOK {
		t.Fatalf("POST strict-pilot/stop = %d", st)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened3, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, _, _ = startRealProductionStrictHarness(
		t, dataDir, repoDir, ownerToken, reviewauthority.StrictPilotConfig{Enabled: false}, config.StrictReviewReceiptConfig{}, ghFake, reopened3,
	)
	pr12 := domain.PullRequest{URL: pr12URL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app", Number: 12, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	ghFake.setBase(12, baseSHA)
	ghFake.setHead(12, head1SHA)
	w12 := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr12, "rt-w12")
	leg12, err := revSvc.TriggerAutoWithOptions(ctx, w12, reviewcore.TriggerOptions{PRURL: pr12URL})
	if err != nil || len(leg12.CreatedRuns) != 1 || leg12.CreatedRuns[0].StrictPlanDigest != "" {
		t.Fatalf("PR #12 after rollback = (%+v, %v)", leg12, err)
	}
	head4SHA := commitStrictRepoHead(t, repoDir, "package app\n\nimport \"strings\"\n\nfunc Guard(v string) bool {\n\treturn len(strings.TrimSpace(v)) > 0\n}\n", "round 4 post-rollback commit")
	pr10.HeadSHA = head4SHA
	ghFake.setHead(10, head4SHA)
	if err := store.WriteSCMObservation(ctx, pr10, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if _, err := revSvc.TriggerRequested(ctx, strictWorker, reviewsvc.TriggerRequest{Source: domain.ReviewTriggerManual, PRURL: pr10URL}); err == nil {
		t.Fatal("manual legacy bypass on PR #10 after rollback must fail closed")
	}
	if _, err := revSvc.TriggerAutoWithOptions(ctx, strictWorker, reviewcore.TriggerOptions{PRURL: pr10URL}); err == nil {
		t.Fatal("auto legacy bypass on PR #10 after rollback with disabled selector must fail closed")
	}

	// Same-commit owner hold disposition (POST /hold/dispose -> confirmed) & same-head recovery
	// preserving StateConfirmed obligations across restart on a fresh PR #13.
	const pr13URL = "https://github.com/acme/app/pull/13"
	head13SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn len(v) > 2\n}\n", "pr13 head")
	ghFake.setBase(13, baseSHA)
	ghFake.setHead(13, head13SHA)
	ghFake.setPassedChecks(head13SHA, "ci/unit")
	pr13 := domain.PullRequest{URL: pr13URL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app", Number: 13, BaseSHA: baseSHA, HeadSHA: head13SHA, Author: "worker-human"}
	pilot13Cfg := reviewauthority.StrictPilotConfig{
		Enabled: true,
		Cohort:  []reviewauthority.StrictCohortEntry{{ProjectID: "proj-1", PRURL: pr13URL, SourceID: "owner-v1"}},
	}
	if err := reopened3.Close(); err != nil {
		t.Fatal(err)
	}
	reopened4, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, _, router = startRealProductionStrictHarness(
		t, dataDir, repoDir, ownerToken, pilot13Cfg, receiptsCfg, ghFake, reopened4,
	)
	w13 := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr13, "rt-w13")
	// Resume pilot if previously paused in reopened3 and inspect PR #13 launch.
	_, _ = doRouterJSON(t, router, http.MethodPost, "/api/v1/reviews/strict-pilot/resume", `{"authorizationReason":"resume for hold dispose integration test"}`, ownerToken)
	trig13, err := revSvc.TriggerAutoWithOptions(ctx, w13, reviewcore.TriggerOptions{PRURL: pr13URL})
	if err != nil || len(trig13.CreatedRuns) != 1 {
		t.Fatalf("PR #13 TriggerAutoWithOptions = (%+v, %v)", trig13, err)
	}
	run13 := trig13.CreatedRuns[0]
	auth13 := run13.AssessmentAuthority
	pin13, _ := auth13.Policy.Pin()
	acc13, _ := reviewcontract.SnapshotDigest(auth13.Acceptance)
	rcpt13Raw, _ := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", w13, run13.ID), "", ownerToken)
	var rcpt13List controllers.ListTrustedReviewReceiptsResponse
	_ = json.Unmarshal(rcpt13Raw, &rcpt13List)
	covRefs13, covUnits13 := buildReceiptCoverageFromDaemonRefs(head13SHA, auth13.RequiredCoverage, rcpt13List.Receipts)
	view13, err := ev2Store.Resolve(ctx, *run13.EvidencePlan)
	if err != nil {
		t.Fatal(err)
	}
	v13Bytes, _ := os.ReadFile(filepath.Join(view13.WorkspacePath, "backend", "app.go"))
	s13 := makeSpanRef(t, "s13-e", head13SHA, "backend/app.go", v13Bytes, 3, 5, reviewcontract.EvidenceEntry)
	s13b := makeSpanRef(t, "s13-b", head13SHA, "backend/app.go", v13Bytes, 1, 5, reviewcontract.EvidenceBranch)
	s13o := makeSpanRef(t, "s13-o", head13SHA, "backend/app.go", v13Bytes, 4, 4, reviewcontract.EvidenceOutput)
	s13r := makeSpanRef(t, "s13-r", head13SHA, "backend/app.go", v13Bytes, 3, 5, reviewcontract.EvidenceRepair)
	heldFinding := reviewcontract.Finding{
		ID: "f-held-13", RuleID: reviewcontract.RuleAcceptanceViolation, CoverageUnitID: "acceptance:AC-1", AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginFirstPass,
		Disposition: reviewcontract.ApprovalHold, RepairAuthorization: reviewcontract.RepairNone,
		OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
		Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
		EvidenceStrength: reviewcontract.EvidenceAnchoredIncomplete, Urgency: reviewcontract.UrgencyBeforeAcceptance,
		Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{
			Title: "Held length rule uncertainty", Trigger: "v length == 3", Preconditions: "caller calls Guard",
			Expected: "clear rule compliance", Oracle: "AC-1", Actual: "uncertain boundary",
			Impact: "potential invalid accept", Affected: "backend/app.go", ConsideredGuards: "none",
			WhyDeferralFails: "mandatory AC-1", ProposedRepair: "clarify check",
			RepairBoundary: "local-guard", Verification: "unit test",
			UncertaintyReason: "runtime trace unavailable without execution harness",
		},
		EvidenceIDs: []string{"s13-e", "s13-b", "s13-o", "s13-r"},
	}
	heldAssess13 := reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: run13.ID, TargetSHA: head13SHA, Policy: pin13,
		Acceptance: auth13.Acceptance, AcceptanceDigest: acc13, PlanDigest: run13.StrictPlanDigest,
		Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: covUnits13, Evidence: append([]reviewcontract.EvidenceReference{s13, s13b, s13o, s13r}, covRefs13...),
		Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{heldFinding},
	}
	res13, err := revSvc.SubmitMany(ctx, w13, []reviewsvc.SubmittedReview{{
		RunID: run13.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove, Assessment: &heldAssess13,
	}})
	if err != nil || len(res13) != 1 || res13[0].Verdict != domain.VerdictNone {
		t.Fatalf("PR #13 held submit = (%+v, %v)", res13, err)
	}
	h13Raw, _ := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold?prUrl=%s", w13, pr13URL), "", ownerToken)
	var h13 controllers.ReviewHoldInspectionResponse
	_ = json.Unmarshal(h13Raw, &h13)
	if !h13.HoldActive || h13.HeldFindings != 1 || len(h13.Findings) != 1 {
		t.Fatalf("PR #13 hold inspect = %+v", h13)
	}
	// Attempting same-head recovery BEFORE disposing StateHeld finding fails closed (409 Conflict).
	earlyRec, _ := json.Marshal(map[string]any{
		"adjudicationId": "adj13-early", "expectedRevision": h13.Revision,
		"targetSha": head13SHA, "currentHeadSha": head13SHA,
		"evidence": []reviewcontract.EvidenceReference{s13}, "reason": "premature",
	})
	if _, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", w13), string(earlyRec), ownerToken); st != http.StatusConflict {
		t.Fatalf("premature same-head recover status = %d, want 409", st)
	}
	// Owner disposes held finding to StateConfirmed with real verified span bytes -> idempotent replay -> then recovers hold on same head!
	disp13Body, _ := json.Marshal(map[string]any{
		"dispositionId": "disp13-1", "findingId": h13.Findings[0].ID, "disposition": "confirmed",
		"expectedRevision": h13.Revision, "targetSha": head13SHA,
		"evidence": []reviewcontract.EvidenceReference{s13}, "reason": "confirm finding cleanly",
	})
	dispRaw, dispSt := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/dispose", w13), string(disp13Body), ownerToken)
	if dispSt != http.StatusOK || !strings.Contains(string(dispRaw), `"heldFindings":0`) {
		t.Fatalf("POST hold/dispose = %d body=%s", dispSt, dispRaw)
	}
	var dispResp controllers.DisposeReviewHoldFindingResponse
	_ = json.Unmarshal(dispRaw, &dispResp)
	if !dispResp.HoldActive {
		t.Fatal("hold/dispose must NOT silently clear hold_active")
	}
	if repDisp, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/dispose", w13), string(disp13Body), ownerToken); st != http.StatusOK || !strings.Contains(string(repDisp), `"replay":true`) {
		t.Fatalf("replay POST hold/dispose = %d body=%s", st, repDisp)
	}
	sameHeadRec, _ := json.Marshal(map[string]any{
		"adjudicationId": "adj13-samehead", "expectedRevision": dispResp.LedgerRevision,
		"targetSha": head13SHA, "currentHeadSha": head13SHA,
		"evidence": []reviewcontract.EvidenceReference{s13}, "reason": "clear hold while confirmed finding stays tracked",
	})
	if recRaw, st := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", w13), string(sameHeadRec), ownerToken); st != http.StatusOK || !strings.Contains(string(recRaw), `"holdActive":false`) {
		t.Fatalf("POST same-head hold/recover = %d body=%s", st, recRaw)
	}
	post13Raw, _ := doRouterJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold?prUrl=%s", w13, pr13URL), "", ownerToken)
	var post13 controllers.ReviewHoldInspectionResponse
	_ = json.Unmarshal(post13Raw, &post13)
	if post13.HoldActive || post13.OutstandingFindings != 1 || post13.Findings[0].State != "confirmed" {
		t.Fatalf("post13 hold state = %+v, want holdActive=false and 1 confirmed finding retained", post13)
	}
}

func TestDaemonProductionStructuralOnlyQualificationAndProfileContinuity(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const (
		ownerToken = "eval-owner-capability-secret-token-32ch"
		prURL      = "https://github.com/acme/app/pull/10"
	)
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	structuralCfg := reviewauthority.StrictPilotConfig{
		Enabled: true, QualificationProfile: reviewcontract.QualificationProfileStructuralOnly,
		IncrementalEnabled: true,
		Cohort:             []reviewauthority.StrictCohortEntry{{ProjectID: "proj-1", PRURL: prURL, SourceID: "structural-v1"}},
	}
	receiptsCfg := config.StrictReviewReceiptConfig{Producers: []config.StrictReviewReceiptProducerConfig{{
		ID: "gh-checks", Kind: "github-checks", Mode: config.StrictReceiptModeGitHubChecks,
		RequiredChecks: []string{"ci/unit"}, CoverageUnits: []string{"acceptance:AC-1"},
	}}}
	store, revSvc, _, router := startRealProductionStrictHarness(t, dataDir, repoDir, ownerToken, structuralCfg, receiptsCfg, ghFake, nil)
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	pr := domain.PullRequest{URL: prURL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	worker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr, "rt-structural")
	policy := strictIntegrationPolicy("structural-v1")
	policy.PerPRAllowances.LateRepairPackets = intPtr(3)
	policy.EvidenceProducers = []reviewcontract.EvidenceProducer{{
		ID: "gh-checks", Kind: "github-checks", Description: "Passing GitHub commit checks on the exact reviewed head.",
	}}
	registration, _ := json.Marshal(map[string]any{"policy": policy, "authorizationReason": "owner opted into structural-only pilot"})
	if raw, status := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/structural-v1", string(registration), ownerToken); status != http.StatusCreated {
		t.Fatalf("register structural policy = %d body=%s", status, raw)
	}
	var pilotStatus controllers.StrictPilotStatusResponse
	if raw, status := doRouterJSON(t, router, http.MethodGet, "/api/v1/reviews/strict-pilot", "", ownerToken); status != http.StatusOK {
		t.Fatalf("strict pilot status = %d body=%s", status, raw)
	} else if err := json.Unmarshal(raw, &pilotStatus); err != nil {
		t.Fatal(err)
	}
	if pilotStatus.Pilot.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly ||
		!pilotStatus.Pilot.TrustedReceiptReady || !pilotStatus.Pilot.IncrementalConfigured || !pilotStatus.Pilot.IncrementalEnabled ||
		len(pilotStatus.Pilot.RequiredReceiptCoverage) != 0 {
		t.Fatalf("structural-only pilot status = %+v", pilotStatus.Pilot)
	}

	// CI is a merge gate, not a review gate: with no CI receipt for the head a
	// valid approved assessment is still recorded and published exactly once.
	trig1, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig1.CreatedRuns) != 1 {
		t.Fatalf("missing-CI launch = (%+v, %v)", trig1, err)
	}
	run1 := trig1.CreatedRuns[0]
	if run1.AssessmentAuthority.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly ||
		len(run1.AssessmentAuthority.RequiredReceiptRequirements) != 0 {
		t.Fatalf("structural-only run must pin no CI receipt requirement: %+v", run1.AssessmentAuthority)
	}
	assessment1 := buildStructuralOnlyAssessment(t, run1, repoDir, nil, nil, false)
	result1, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run1.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove, Assessment: &assessment1,
	}})
	if err != nil || len(result1) != 1 || result1[0].Verdict != domain.VerdictApproved || result1[0].GithubReviewID == "" {
		t.Fatalf("missing-CI assessment = (%+v, %v), want recorded approval", result1, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 1 {
		t.Fatalf("missing-CI approval posts = %d, want 1", posts)
	}
	missingCILedger, found, err := store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || missingCILedger.HoldActive {
		t.Fatalf("read missing-CI ledger = %+v found=%v err=%v, want no hold", missingCILedger, found, err)
	}
	if baseline, found, err := store.GetLatestAcceptedReviewBaseline(ctx, missingCILedger); err != nil || !found || baseline.ID != run1.ID {
		t.Fatalf("missing-CI approval baseline = (%+v, %v, %v), want run %s", baseline, found, err, run1.ID)
	}

	// New head, CI still pending (no checks reported): review proceeds regardless.
	head2SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn true // validation fix is still under review\n}\n", "structural pilot second head")
	pr.HeadSHA = head2SHA
	ghFake.setHead(10, head2SHA)
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, rt, router := startRealProductionStrictHarness(t, dataDir, repoDir, ownerToken, structuralCfg, receiptsCfg, ghFake, reopened)

	trig2, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig2.CreatedRuns) != 1 {
		t.Fatalf("CI-qualified structural launch = (%+v, %v)", trig2, err)
	}
	run2 := trig2.CreatedRuns[0]
	if run2.ReviewPlan == nil || run2.ReviewPlan.Mode != domain.ReviewPlanModeIncremental || run2.ReviewPlan.BaselineRunID != run1.ID {
		t.Fatalf("CI-less structural baseline must support an incremental plan: %+v", run2.ReviewPlan)
	}
	receiptRaw, status := doRouterJSON(t, router, http.MethodGet,
		fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", worker, run2.ID), "", ownerToken)
	if status != http.StatusOK {
		t.Fatalf("list structural run receipts = %d body=%s", status, receiptRaw)
	}
	var receiptList controllers.ListTrustedReviewReceiptsResponse
	if err := json.Unmarshal(receiptRaw, &receiptList); err != nil || len(receiptList.Receipts) != 0 {
		t.Fatalf("pending-CI head must have no receipts, got %+v err=%v", receiptList.Receipts, err)
	}
	assessment2 := buildStructuralOnlyAssessment(t, run2, repoDir, nil, nil, true)
	result2, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictChangesRequested, Event: githubreview.EventRequestChanges,
		Body: "A bounded, source-backed blocker remains.", Assessment: &assessment2,
	}})
	if err != nil || len(result2) != 1 || result2[0].Verdict != domain.VerdictChangesRequested || result2[0].GithubReviewID == "" {
		t.Fatalf("structural changes-requested result = (%+v, %v)", result2, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 2 || len(rt.messages()) != 1 {
		t.Fatalf("structural publication/handoff = posts:%d handoffs:%d, want 2 posts and 1 handoff", posts, len(rt.messages()))
	}
	ledger, found, err := store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledger.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly || len(ledger.Findings) != 1 || ledger.VerifiedCoverageHeadSHA != "" {
		t.Fatalf("structural finding ledger = %+v found=%v err=%v", ledger, found, err)
	}
	findingID := ""
	for id, finding := range ledger.Findings {
		if finding.Disposition == reviewcontract.ApprovalBlocking {
			findingID = id
		}
	}
	if findingID == "" {
		t.Fatalf("blocking finding missing from structural ledger: %+v", ledger.Findings)
	}
	storedRun2, found, err := store.GetReviewRun(ctx, run2.ID)
	if err != nil || !found {
		t.Fatalf("read structural run: found=%v err=%v", found, err)
	}
	diagnostics, err := store.GetReviewRunDiagnostics(ctx, storedRun2)
	wantDeclaredCoverage := append([]string(nil), run2.AssessmentAuthority.RequiredCoverage...)
	sort.Strings(wantDeclaredCoverage)
	if err != nil || diagnostics.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly ||
		diagnostics.CoverageOutcome != domain.ReviewPlanCoverageDeclared || diagnostics.CoverageEvidenceState != "recorded" ||
		!reflect.DeepEqual(diagnostics.DeclaredCoverage, wantDeclaredCoverage) ||
		len(diagnostics.VerifiedCoverage) != 0 {
		t.Fatalf("structural convergence diagnostics = %+v err=%v", diagnostics, err)
	}
	baseline2, found, err := store.GetLatestAcceptedReviewBaseline(ctx, ledger)
	if err != nil || !found || baseline2.ID != run2.ID || baseline2.Verdict != domain.VerdictChangesRequested {
		t.Fatalf("CI-backed structural changes-requested baseline = (%+v, %v, %v), want run %s", baseline2, found, err, run2.ID)
	}
	if ledger.VerifiedCoverageHeadSHA != "" {
		t.Fatalf("structural declared coverage was relabeled as verified at %q", ledger.VerifiedCoverageHeadSHA)
	}
	budget2, err := store.GetStoredAutoReviewRoundBudget(ctx, prURL, head2SHA)
	if err != nil || budget2.RoundsUsed != 2 {
		t.Fatalf("structural run debit = %+v err=%v, want two rounds (CI-less approval + changes-requested)", budget2, err)
	}

	// Restart and replay: publication and round debit stay exactly once.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err = sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, rt, router = startRealProductionStrictHarness(t, dataDir, repoDir, ownerToken, structuralCfg, receiptsCfg, ghFake, reopened)
	replay2, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictChangesRequested, Event: githubreview.EventRequestChanges,
		Body: "A bounded, source-backed blocker remains.", Assessment: &assessment2,
	}})
	if err != nil || len(replay2) != 1 || replay2[0].GithubReviewID != result2[0].GithubReviewID {
		t.Fatalf("structural replay after restart = (%+v, %v)", replay2, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 2 || len(rt.messages()) != 0 {
		t.Fatalf("structural replay duplicated effects: posts=%d new handoffs=%d", posts, len(rt.messages()))
	}
	budgetAfterReplay, err := store.GetStoredAutoReviewRoundBudget(ctx, prURL, head2SHA)
	if err != nil || budgetAfterReplay.RoundsUsed != budget2.RoundsUsed {
		t.Fatalf("structural replay changed round debit: before=%+v after=%+v err=%v", budget2, budgetAfterReplay, err)
	}
	if _, err := revSvc.AuthorizePRReviewRounds(ctx, worker, prURL, intPtr(6), "owner allows a bounded convergence repeat"); err != nil {
		t.Fatalf("authorize convergence round: %v", err)
	}

	// A repeated structural finding converges on the same daemon-issued identity without semantic attestation.
	head3SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn v != \"\" // whitespace-only tokens still pass\n}\n", "structural repeated finding")
	pr.HeadSHA = head3SHA
	ghFake.setHead(10, head3SHA)
	ghFake.setPassedChecks(head3SHA, "ci/unit")
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	trig3, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig3.CreatedRuns) != 1 || len(trig3.CreatedRuns[0].AssessmentAuthority.PriorFindings) != 1 {
		t.Fatalf("repeat structural launch = (%+v, %v)", trig3, err)
	}
	run3 := trig3.CreatedRuns[0]
	if run3.ReviewPlan == nil || run3.ReviewPlan.Mode != domain.ReviewPlanModeIncremental ||
		run3.ReviewPlan.BaselineRunID != run2.ID || run3.ReviewPlan.BaselineSHA != head2SHA ||
		run3.ReviewPlan.BaselineQualificationProfile != reviewcontract.QualificationProfileStructuralOnly ||
		run3.ReviewPlan.BaselineCoverageOutcome != domain.ReviewPlanCoverageDeclared || run3.ReviewPlan.Impact == nil {
		t.Fatalf("structural incremental plan = %+v, want delta from declared head %s", run3.ReviewPlan, head2SHA)
	}
	selectedChangedFile := false
	for _, path := range run3.ReviewPlan.Impact.SelectedPaths {
		selectedChangedFile = selectedChangedFile || path == "backend/app.go"
	}
	if !selectedChangedFile {
		t.Fatalf("incremental plan omitted changed file: %+v", run3.ReviewPlan.Impact.SelectedPaths)
	}
	receiptRaw, status = doRouterJSON(t, router, http.MethodGet,
		fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", worker, run3.ID), "", ownerToken)
	if status != http.StatusOK {
		t.Fatalf("list repeat structural receipts = %d body=%s", status, receiptRaw)
	}
	if err := json.Unmarshal(receiptRaw, &receiptList); err != nil {
		t.Fatal(err)
	}
	assessment3 := buildStructuralOnlyAssessment(t, run3, repoDir, receiptList.Receipts,
		[]reviewcontract.PriorFinding{{ID: findingID, Transition: reviewcontract.PriorRetained, EvidenceIDs: []string{"structural-entry"}}}, true)
	assessment3.Findings[0].ID = findingID
	assessment3.Findings[0].PriorID = findingID
	result3, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run3.ID, Verdict: domain.VerdictChangesRequested, Event: githubreview.EventRequestChanges,
		Body: "The same bounded blocker remains.", Assessment: &assessment3,
	}})
	if err != nil || len(result3) != 1 || result3[0].Verdict != domain.VerdictChangesRequested {
		t.Fatalf("repeat structural finding result = (%+v, %v)", result3, err)
	}
	ledger, found, err = store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || len(ledger.Findings) != 1 || ledger.Findings[findingID].LatestRunID != run3.ID {
		t.Fatalf("repeat structural finding did not converge: ledger=%+v found=%v err=%v", ledger, found, err)
	}
	baseline3, found, err := store.GetLatestAcceptedReviewBaseline(ctx, ledger)
	if err != nil || !found || baseline3.ID != run3.ID || baseline3.ReviewPlan == nil || baseline3.ReviewPlan.Mode != domain.ReviewPlanModeIncremental {
		t.Fatalf("accepted structural delta did not advance baseline = (%+v, %v, %v)", baseline3, found, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 3 || len(rt.messages()) != 1 {
		t.Fatalf("repeat structural effects = posts:%d handoffs:%d, want 3 posts and 1 handoff", posts, len(rt.messages()))
	}

	// Resolve the stable prior finding on a new head; declared coverage remains distinct from the verified baseline.
	head4SHA := commitStrictRepoHead(t, repoDir, "package app\n\nimport \"strings\"\n\nfunc Guard(v string) bool {\n\treturn strings.TrimSpace(v) != \"\"\n}\n", "structural pilot fix")
	pr.HeadSHA = head4SHA
	ghFake.setHead(10, head4SHA)
	ghFake.setPassedChecks(head4SHA, "ci/unit")
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	trig4, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig4.CreatedRuns) != 1 || len(trig4.CreatedRuns[0].AssessmentAuthority.PriorFindings) != 1 {
		t.Fatalf("structural approval launch = (%+v, %v)", trig4, err)
	}
	run4 := trig4.CreatedRuns[0]
	if run4.ReviewPlan == nil || run4.ReviewPlan.Mode != domain.ReviewPlanModeIncremental || run4.ReviewPlan.BaselineRunID != run3.ID {
		t.Fatalf("prior valid incremental result did not advance baseline: %+v", run4.ReviewPlan)
	}
	receiptRaw, status = doRouterJSON(t, router, http.MethodGet,
		fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", worker, run4.ID), "", ownerToken)
	if status != http.StatusOK {
		t.Fatalf("list structural approval receipts = %d body=%s", status, receiptRaw)
	}
	if err := json.Unmarshal(receiptRaw, &receiptList); err != nil {
		t.Fatal(err)
	}
	assessment4 := buildStructuralOnlyAssessment(t, run4, repoDir, receiptList.Receipts,
		[]reviewcontract.PriorFinding{{ID: findingID, Transition: reviewcontract.PriorResolved, EvidenceIDs: []string{"structural-repair"}, Reason: "fixed on the current head"}}, false)
	result4, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run4.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "The blocking finding is resolved.", Assessment: &assessment4,
	}})
	if err != nil || len(result4) != 1 || result4[0].Verdict != domain.VerdictApproved || result4[0].GithubReviewID == "" {
		t.Fatalf("structural approval = (%+v, %v)", result4, err)
	}
	ledger, found, err = store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledger.Findings[findingID].State != "resolved" || ledger.VerifiedCoverageHeadSHA != "" {
		t.Fatalf("structural resolution ledger = %+v found=%v err=%v", ledger, found, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 4 {
		t.Fatalf("structural native publication count = %d, want one per distinct completed run", posts)
	}
	budgetBeforeProfileChange, err := store.GetStoredAutoReviewRoundBudget(ctx, prURL, head4SHA)
	if err != nil {
		t.Fatalf("read round budget before profile-change rejection: %v", err)
	}

	// Owner opt-out preserves structural continuity while selecting a full plan for the next head.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err = sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	optOutCfg := structuralCfg
	optOutCfg.IncrementalEnabled = false
	store, revSvc, _, router = startRealProductionStrictHarness(t, dataDir, repoDir, ownerToken, optOutCfg, receiptsCfg, ghFake, reopened)
	ledger, found, err = store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledger.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly {
		t.Fatalf("structural profile history after restart = %+v found=%v err=%v", ledger, found, err)
	}
	if raw, status := doRouterJSON(t, router, http.MethodGet, "/api/v1/reviews/strict-pilot", "", ownerToken); status != http.StatusOK {
		t.Fatalf("strict pilot status with incremental opt-out = %d body=%s", status, raw)
	} else if err := json.Unmarshal(raw, &pilotStatus); err != nil || pilotStatus.Pilot.IncrementalConfigured || pilotStatus.Pilot.IncrementalEnabled {
		t.Fatalf("strict pilot status did not expose owner opt-out: %+v err=%v", pilotStatus.Pilot, err)
	}
	head5SHA := commitStrictRepoHead(t, repoDir, "package app\n\nimport \"strings\"\n\nfunc Guard(v string) bool {\n\treturn strings.TrimSpace(v) != \"\" // profile transition probe\n}\n", "profile transition probe")
	pr.HeadSHA = head5SHA
	ghFake.setHead(10, head5SHA)
	ghFake.setPassedChecks(head5SHA, "ci/unit")
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	trig5, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig5.CreatedRuns) != 1 {
		t.Fatalf("owner opt-out launch = (%+v, %v)", trig5, err)
	}
	run5 := trig5.CreatedRuns[0]
	if run5.ReviewPlan == nil || run5.ReviewPlan.Mode != domain.ReviewPlanModeFullFallback ||
		run5.ReviewPlan.FallbackReason != "incremental_selection_disabled" || run5.ReviewPlan.BaselineRunID != run4.ID {
		t.Fatalf("owner opt-out plan = %+v, want full fallback preserving baseline %s", run5.ReviewPlan, run4.ID)
	}
	receiptRaw, status = doRouterJSON(t, router, http.MethodGet,
		fmt.Sprintf("/api/v1/sessions/%s/reviews/runs/%s/receipts", worker, run5.ID), "", ownerToken)
	if status != http.StatusOK {
		t.Fatalf("list owner opt-out receipts = %d body=%s", status, receiptRaw)
	}
	if err := json.Unmarshal(receiptRaw, &receiptList); err != nil {
		t.Fatal(err)
	}
	assessment5 := buildStructuralOnlyAssessment(t, run5, repoDir, receiptList.Receipts, nil, false)
	result5, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run5.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove,
		Body: "The full review remains authoritative while incremental selection is opted out.", Assessment: &assessment5,
	}})
	if err != nil || len(result5) != 1 || result5[0].Verdict != domain.VerdictApproved {
		t.Fatalf("owner opt-out full review result = (%+v, %v)", result5, err)
	}
	ledger, found, err = store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledger.TargetSHA != head5SHA {
		t.Fatalf("owner opt-out full review ledger = %+v found=%v err=%v", ledger, found, err)
	}
	acceptedLedger5 := ledger

	// A restart preserves profile history and refuses changing this PR back to receipt-qualified.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err = sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, _, _ = startRealProductionStrictHarness(t, dataDir, repoDir, ownerToken, reviewauthority.StrictPilotConfig{
		Enabled: true, Cohort: structuralCfg.Cohort, QualificationProfile: reviewcontract.QualificationProfileReceiptQualified,
	}, receiptsCfg, ghFake, reopened)
	ledger, found, err = store.GetReviewFindingLedger(ctx, prURL)
	if err != nil || !found || ledger.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly {
		t.Fatalf("structural profile history after restart = %+v found=%v err=%v", ledger, found, err)
	}
	head6SHA := commitStrictRepoHead(t, repoDir, "package app\n\nimport \"strings\"\n\nfunc Guard(v string) bool {\n\treturn strings.TrimSpace(v) != \"\" // profile transition probe after opt-out\n}\n", "profile transition probe")
	pr.HeadSHA = head6SHA
	ghFake.setHead(10, head6SHA)
	ghFake.setPassedChecks(head6SHA, "ci/unit")
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	profileBudgetBefore, err := store.GetStoredAutoReviewRoundBudget(ctx, prURL, head6SHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL}); err == nil {
		t.Fatal("profile change from structural_only to receipt_qualified was accepted")
	}
	if posts, _ := ghFake.totalReviews(); posts != 5 {
		t.Fatalf("rejected profile transition caused native publication: %d", posts)
	}
	budgetAfterProfileChange, err := store.GetStoredAutoReviewRoundBudget(ctx, prURL, head6SHA)
	if err != nil || budgetAfterProfileChange.RoundsUsed != profileBudgetBefore.RoundsUsed {
		t.Fatalf("rejected profile transition changed round debit: before=%+v after=%+v err=%v", profileBudgetBefore, budgetAfterProfileChange, err)
	}
	if budgetBeforeProfileChange.RoundsUsed < 1 {
		t.Fatalf("accepted structural run did not debit its expected round: %+v", budgetBeforeProfileChange)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `DROP TRIGGER pr_review_trusted_receipt_no_delete`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `DELETE FROM pr_review_trusted_receipt WHERE run_id = ?`, run5.ID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err = sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	// CI receipts are not part of a structural review baseline: losing one
	// must not invalidate the recorded review verdict.
	baselineWithoutReceipt, found, err := store.GetLatestAcceptedReviewBaseline(ctx, acceptedLedger5)
	if err != nil || !found || baselineWithoutReceipt.ID != run5.ID {
		t.Fatalf("structural baseline after CI receipt removal = (%+v, %v, %v), want run %s retained", baselineWithoutReceipt, found, err, run5.ID)
	}
}

func buildStructuralOnlyAssessment(
	t *testing.T,
	run domain.ReviewRun,
	repoDir string,
	receipts []domain.StrictReceiptRef,
	prior []reviewcontract.PriorFinding,
	includeFinding bool,
) reviewcontract.Assessment {
	t.Helper()
	if run.AssessmentAuthority == nil {
		t.Fatalf("run %s has no structural-only authority", run.ID)
	}
	authority := run.AssessmentAuthority
	content, err := os.ReadFile(filepath.Join(repoDir, "backend", "app.go"))
	if err != nil {
		t.Fatal(err)
	}
	endLine := strictSourceLineCount(content)
	spans := []reviewcontract.EvidenceReference{
		makeSpanRef(t, "structural-entry", run.TargetSHA, "backend/app.go", content, 1, endLine, reviewcontract.EvidenceEntry),
		makeSpanRef(t, "structural-branch", run.TargetSHA, "backend/app.go", content, 1, endLine, reviewcontract.EvidenceBranch),
		makeSpanRef(t, "structural-output", run.TargetSHA, "backend/app.go", content, 1, endLine, reviewcontract.EvidenceOutput),
		makeSpanRef(t, "structural-repair", run.TargetSHA, "backend/app.go", content, 1, endLine, reviewcontract.EvidenceRepair),
	}
	evidence := append([]reviewcontract.EvidenceReference(nil), spans...)
	byUnit := make(map[string]domain.StrictReceiptRef)
	for _, receipt := range receipts {
		for _, unit := range receipt.CoverageUnitIDs {
			byUnit[unit] = receipt
		}
	}
	coverage := make([]reviewcontract.CoverageUnit, 0, len(authority.RequiredCoverage))
	for _, unitID := range authority.RequiredCoverage {
		if receipt, ok := byUnit[unitID]; ok {
			evidenceID := receipt.EvidenceID
			if evidenceID == "" && len(receipt.EvidenceIDs) > 0 {
				evidenceID = receipt.EvidenceIDs[0]
			}
			evidence = append(evidence, reviewcontract.EvidenceReference{
				ID: evidenceID, Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
				HeadSHA: run.TargetSHA, ProducerID: receipt.ProducerID,
				ReceiptSHA256: receipt.ReceiptSHA256, SubjectSHA256: receipt.SubjectSHA256,
			})
			coverage = append(coverage, reviewcontract.CoverageUnit{ID: unitID, Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{evidenceID}})
		} else {
			coverage = append(coverage, reviewcontract.CoverageUnit{ID: unitID, Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"structural-output"}})
		}
	}
	if prior == nil {
		prior = []reviewcontract.PriorFinding{}
	}
	assessment := reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: run.ID, TargetSHA: run.TargetSHA,
		Acceptance: append([]reviewcontract.AcceptanceClause(nil), authority.Acceptance...),
		PlanDigest: run.StrictPlanDigest, Completion: reviewcontract.CompletionComplete,
		Consistency: reviewcontract.ConsistencyChecked, Coverage: coverage, Evidence: evidence, Prior: prior,
		Findings: []reviewcontract.Finding{},
	}
	assessment.Policy, err = authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	assessment.AcceptanceDigest, err = reviewcontract.SnapshotDigest(authority.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	if includeFinding {
		finding := reviewcontract.Finding{
			ID: "reviewer-structural-blocker", RuleID: reviewcontract.RuleAcceptanceViolation,
			CoverageUnitID: "acceptance:AC-1", AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginLateDiscovery,
			Disposition: reviewcontract.ApprovalBlocking, RepairAuthorization: reviewcontract.RepairLateBounded,
			RepairBoundaryID: "local-guard", RepairScope: &reviewcontract.RepairScope{Files: []string{"backend/app.go"}, ChangedLines: 1},
			OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
			Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
			EvidenceStrength: reviewcontract.EvidenceCurrentStatic, Urgency: reviewcontract.UrgencyBeforeAcceptance,
			Deferrability: reviewcontract.DeferralForbidden,
			Claim: reviewcontract.SemanticClaim{
				Title: "Guard accepts an invalid token", Trigger: "A caller passes whitespace-only input.",
				Preconditions: "The public Guard function receives the value.", Expected: "The token is rejected.",
				Oracle: "AC-1", Actual: "The current implementation returns true.", Impact: "Invalid tokens can pass the backend boundary.",
				Affected: "backend/app.go", ConsideredGuards: "No earlier validation is present.",
				WhyDeferralFails: "AC-1 is mandatory.", ProposedRepair: "Trim and validate before returning success.",
				RepairBoundary: "local-guard", Verification: "Add a whitespace-token regression test.",
			},
			EvidenceIDs: []string{"structural-entry", "structural-branch", "structural-output", "structural-repair"},
		}
		if len(prior) != 0 {
			finding.ID, finding.PriorID = prior[0].ID, prior[0].ID
			finding.Origin = reviewcontract.OriginDemonstratedRepeat
			finding.RepairAuthorization = reviewcontract.RepairBounded
		}
		assessment.Findings = []reviewcontract.Finding{finding}
	}
	if err := reviewcontract.ValidateFullAssessment(*authority, &assessment); err != nil {
		t.Fatalf("build structural-only assessment: %v", err)
	}
	return assessment
}

func strictSourceLineCount(content []byte) int {
	count := strings.Count(string(content), "\n")
	if len(content) > 0 && content[len(content)-1] != '\n' {
		count++
	}
	return count
}

func makeSpanRef(t *testing.T, id, headSHA, path string, fileBytes []byte, startLine, endLine int, role reviewcontract.EvidenceRole) reviewcontract.EvidenceReference {
	t.Helper()
	h := sha1.New() //nolint:gosec
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(fileBytes))
	_, _ = h.Write(fileBytes)
	blobSHA := hex.EncodeToString(h.Sum(nil))
	lines := strings.SplitAfter(string(fileBytes), "\n")
	if startLine < 1 || endLine > len(lines) {
		t.Fatalf("line span %d..%d out of range for %d lines", startLine, endLine, len(lines))
	}
	var snippet strings.Builder
	for i := startLine - 1; i < endLine; i++ {
		snippet.WriteString(lines[i])
	}
	return reviewcontract.EvidenceReference{
		ID:            id,
		Kind:          reviewcontract.EvidenceSourceSpan,
		Role:          role,
		HeadSHA:       headSHA,
		Path:          path,
		BlobSHA:       blobSHA,
		StartLine:     startLine,
		EndLine:       endLine,
		ContentSHA256: reviewcontract.TextDigest(snippet.String()),
	}
}

func buildReceiptCoverageFromDaemonRefs(targetSHA string, required []string, refs []domain.StrictReceiptRef) ([]reviewcontract.EvidenceReference, []reviewcontract.CoverageUnit) {
	byCU := make(map[string]domain.StrictReceiptRef, len(refs))
	for _, r := range refs {
		for _, cu := range r.CoverageUnitIDs {
			byCU[cu] = r
		}
	}
	var ev []reviewcontract.EvidenceReference
	var units []reviewcontract.CoverageUnit
	for _, cu := range required {
		ref, ok := byCU[cu]
		if !ok {
			continue
		}
		evID := ref.EvidenceID
		if evID == "" && len(ref.EvidenceIDs) > 0 {
			evID = ref.EvidenceIDs[0]
		}
		ev = append(ev, reviewcontract.EvidenceReference{
			ID:            evID,
			Kind:          reviewcontract.EvidenceReceipt,
			Role:          reviewcontract.EvidenceOther,
			HeadSHA:       targetSHA,
			ProducerID:    ref.ProducerID,
			ReceiptSHA256: ref.ReceiptSHA256,
			SubjectSHA256: ref.SubjectSHA256,
		})
		units = append(units, reviewcontract.CoverageUnit{
			ID:          cu,
			Status:      reviewcontract.CoverageChecked,
			EvidenceIDs: []string{evID},
		})
	}
	return ev, units
}

// A deployed owner policy may carry a CI-only acceptance clause (here
// "ci-green"). Removing receipt requirements alone leaves it in the mandatory
// review coverage, so an honest reviewer cannot finish while CI is pending.
// This exercises the explicit owner-authorized revision migration through the
// production path: pre-migration the clause blocks a verdict; the owner
// registers a compare-and-set revision without it; already-pinned runs keep
// their original authority; new runs no longer carry the CI-only obligation.
func TestDaemonProductionOwnerPolicyMigrationRemovesCIOnlyAcceptanceClause(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const (
		ownerToken = "eval-owner-capability-secret-token-32ch"
		prURL      = "https://github.com/acme/app/pull/10"
		sourceID   = "structural-ci-v1"
		ciClause   = "acceptance:ci-green"
	)
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	structuralCfg := reviewauthority.StrictPilotConfig{
		Enabled: true, QualificationProfile: reviewcontract.QualificationProfileStructuralOnly,
		Cohort: []reviewauthority.StrictCohortEntry{{ProjectID: "proj-1", PRURL: prURL, SourceID: sourceID}},
	}
	store, revSvc, rt, router := startRealProductionStrictHarness(t, dataDir, repoDir, ownerToken, structuralCfg, config.StrictReviewReceiptConfig{}, ghFake, nil)
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	pr := domain.PullRequest{URL: prURL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	worker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr, "rt-ci-migration")

	// The real deployed shape: a semantic clause plus a CI-only clause.
	ciText := "The configured ci-ok check must pass on the exact reviewed head."
	policyV1 := strictIntegrationPolicy(sourceID)
	policyV1.Acceptance = append(policyV1.Acceptance, reviewcontract.AcceptanceClause{
		ID: "ci-green", Text: ciText, TextSHA256: reviewcontract.TextDigest(ciText),
	})
	register := func(policy reviewcontract.Policy, expectedDigest, reason string, want int) controllers.OwnerReviewPolicyResponse {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"policy": policy, "expectedPreviousDigest": expectedDigest, "authorizationReason": reason})
		raw, status := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/"+sourceID, string(body), ownerToken)
		if status != want {
			t.Fatalf("register policy = %d body=%s, want %d", status, raw, want)
		}
		var out controllers.OwnerReviewPolicyResponse
		_ = json.Unmarshal(raw, &out)
		return out
	}
	rev1 := register(policyV1, "", "initial structural-ci-v1 policy", http.StatusCreated)

	// Before migration: the CI-only clause is mandatory coverage.
	trig1, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig1.CreatedRuns) != 1 {
		t.Fatalf("pre-migration launch = (%+v, %v)", trig1, err)
	}
	run1 := trig1.CreatedRuns[0]
	if !containsString(run1.AssessmentAuthority.RequiredCoverage, ciClause) {
		t.Fatalf("pre-migration coverage must include %s: %v", ciClause, run1.AssessmentAuthority.RequiredCoverage)
	}
	// With CI pending an honest reviewer reports a gap (no fake CI span evidence).
	assessment1 := buildStructuralOnlyAssessment(t, run1, repoDir, nil, nil, false)
	for i := range assessment1.Coverage {
		if assessment1.Coverage[i].ID == ciClause {
			assessment1.Coverage[i] = reviewcontract.CoverageUnit{ID: ciClause, Status: reviewcontract.CoverageGap, Reason: "ci-ok has not reported on this head"}
		}
	}
	assessment1.Completion = reviewcontract.CompletionIncomplete
	assessment1.Uncertainty = []string{"ci-ok has not reported on this head"}
	held, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run1.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove, Assessment: &assessment1,
	}})
	if err != nil || len(held) != 1 || held[0].Verdict != domain.VerdictNone {
		t.Fatalf("pre-migration gap assessment = (%+v, %v), want hold with no verdict", held, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 0 || len(rt.messages()) != 0 {
		t.Fatalf("pre-migration hold caused effects: posts=%d handoffs=%d", posts, len(rt.messages()))
	}

	// Owner-authorized migration: compare-and-set revision without the CI-only clause.
	policyV2 := strictIntegrationPolicy(sourceID)
	policyV2.Revision = "pilot-rev-2"
	register(policyV2, "sha256:"+strings.Repeat("0", 64), "stale digest", http.StatusConflict)
	rev2 := register(policyV2, rev1.Revision.PolicyPin.Digest, "owner removes CI-only acceptance clause from review scope (#270)", http.StatusCreated)
	if rev2.Revision.Sequence != rev1.Revision.Sequence+1 || rev2.Revision.PolicyPin.Digest == rev1.Revision.PolicyPin.Digest {
		t.Fatalf("migration revision = %+v (previous %+v)", rev2.Revision, rev1.Revision)
	}

	// The already-pinned run keeps its original authority; nothing is reinterpreted.
	stored1, found, err := store.GetReviewRun(ctx, run1.ID)
	if err != nil || !found || !containsString(stored1.AssessmentAuthority.RequiredCoverage, ciClause) ||
		stored1.AssessmentAuthority.Policy.Revision != "pilot-rev-1" {
		t.Fatalf("pinned run was reinterpreted: found=%v err=%v authority=%+v", found, err, stored1.AssessmentAuthority)
	}

	// Existing hold: owner-authorized recovery on a new head, then a fresh run under the migrated policy.
	holdRaw, status := doRouterJSON(t, router, http.MethodGet,
		fmt.Sprintf("/api/v1/sessions/%s/reviews/hold?prUrl=%s", worker, prURL), "", ownerToken)
	var hold controllers.ReviewHoldInspectionResponse
	if status != http.StatusOK || json.Unmarshal(holdRaw, &hold) != nil || !hold.HoldActive {
		t.Fatalf("inspect pre-migration hold = %d body=%s", status, holdRaw)
	}
	head2SHA := commitStrictRepoHead(t, repoDir, "package app\n\nfunc Guard(v string) bool {\n\treturn true // post-migration head\n}\n", "post-migration head")
	pr.HeadSHA = head2SHA
	ghFake.setHead(10, head2SHA) // no CI reported: pending
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	head2Bytes, err := os.ReadFile(filepath.Join(repoDir, "backend", "app.go"))
	if err != nil {
		t.Fatal(err)
	}
	recoveryEvidence := makeSpanRef(t, "migration-recovery", head2SHA, "backend/app.go", head2Bytes, 1, strictSourceLineCount(head2Bytes), reviewcontract.EvidenceRepair)
	recoveryBody, _ := json.Marshal(map[string]any{
		"adjudicationId": "ci-migration-recover-1", "expectedRevision": hold.Revision,
		"expectedHoldReason": hold.HoldReason, "targetSha": head1SHA, "currentHeadSha": head2SHA,
		"evidence": []reviewcontract.EvidenceReference{recoveryEvidence}, "reason": "policy migrated; owner authorizes fresh review on the new head",
	})
	if raw, status := doRouterJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/reviews/hold/recover", worker), string(recoveryBody), ownerToken); status != http.StatusOK || !strings.Contains(string(raw), `"holdActive":false`) {
		t.Fatalf("hold recovery after migration = %d body=%s", status, raw)
	}

	// After migration: no CI-only coverage; a valid approval is recorded with CI pending.
	trig2, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig2.CreatedRuns) != 1 {
		t.Fatalf("post-migration launch = (%+v, %v)", trig2, err)
	}
	run2 := trig2.CreatedRuns[0]
	if containsString(run2.AssessmentAuthority.RequiredCoverage, ciClause) || run2.AssessmentAuthority.Policy.Revision != "pilot-rev-2" ||
		len(run2.AssessmentAuthority.RequiredReceiptRequirements) != 0 {
		t.Fatalf("post-migration authority still carries CI obligations: %+v", run2.AssessmentAuthority)
	}
	assessment2 := buildStructuralOnlyAssessment(t, run2, repoDir, nil, nil, false)
	result2, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
		RunID: run2.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove, Assessment: &assessment2,
	}})
	if err != nil || len(result2) != 1 || result2[0].Verdict != domain.VerdictApproved || result2[0].GithubReviewID == "" {
		t.Fatalf("post-migration approval with pending CI = (%+v, %v)", result2, err)
	}
	if posts, _ := ghFake.totalReviews(); posts != 1 {
		t.Fatalf("post-migration publication count = %d, want 1", posts)
	}
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
