package controllers_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

const reviewPolicyOwnerToken = "owner-review-policy-capability-test-value-32chars"

func TestOwnerReviewPolicyHTTPConfigurationPersistsValidatedImmutableRevisions(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if store != nil {
			_ = store.Close()
		}
	})
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "policy-project", Path: "/tmp/policy-project", RegisteredAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	server := newReviewPolicyTestServer(store)
	t.Cleanup(func() {
		if server != nil {
			server.Close()
		}
	})
	path := "/projects/policy-project/review-authority/task-224"
	if body, status := reviewPolicyRequest(t, server, http.MethodGet, path, "", reviewPolicyOwnerToken, nil); status != http.StatusNotFound {
		t.Fatalf("missing owner policy GET = %d (%s), want 404", status, body)
	}

	policy := controllerOwnerReviewTestPolicy("task-224")
	validBody := ownerPolicyRequestBody(t, policy, "owner approved initial task policy", "")
	for _, tc := range []struct {
		name       string
		token      string
		caller     bool
		body       string
		wantStatus int
	}{
		{name: "missing capability", body: validBody, wantStatus: http.StatusForbidden},
		{name: "wrong capability", token: "incorrect", body: validBody, wantStatus: http.StatusForbidden},
		{name: "managed caller", token: reviewPolicyOwnerToken, caller: true, body: validBody, wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, status := reviewPolicyRequest(t, server, http.MethodPut, path, tc.body, tc.token, &requestOptions{caller: tc.caller})
			if status != tc.wantStatus {
				t.Fatalf("registration status = %d, want %d", status, tc.wantStatus)
			}
		})
	}
	lanRouter := newReviewPolicyTestRouter(store)
	lanRequest := httptest.NewRequest(http.MethodPut, path, strings.NewReader(validBody))
	lanRequest.Header.Set("Authorization", "Bearer "+reviewPolicyOwnerToken)
	lanRequest = lanRequest.WithContext(requestscope.WithLAN(lanRequest.Context()))
	lanResponse := httptest.NewRecorder()
	lanRouter.ServeHTTP(lanResponse, lanRequest)
	if lanResponse.Code != http.StatusForbidden {
		t.Fatalf("LAN registration status = %d, want 403 (body=%s)", lanResponse.Code, lanResponse.Body.String())
	}

	maliciousPRPolicy := strings.TrimSuffix(validBody, "}") + `,"pullRequest":{"ownerId":"attacker","acceptance":[{"id":"AC-1","text":"changed by PR"}]}}`
	if body, status := reviewPolicyRequest(t, server, http.MethodPut, path, maliciousPRPolicy, reviewPolicyOwnerToken, nil); status != http.StatusBadRequest {
		t.Fatalf("PR-authored extra policy field status = %d (%s), want 400", status, body)
	}
	changedAcceptance := controllerOwnerReviewTestPolicy("task-224")
	changedAcceptance.Acceptance[0].Text = "Untrusted acceptance text without an owner recomputed hash."
	if body, status := reviewPolicyRequest(t, server, http.MethodPut, path, ownerPolicyRequestBody(t, changedAcceptance, "owner attempted invalid config", ""), reviewPolicyOwnerToken, nil); status != http.StatusBadRequest {
		t.Fatalf("mismatched acceptance hash status = %d (%s), want 400", status, body)
	}
	duplicateAcceptance := controllerOwnerReviewTestPolicy("task-224")
	duplicateAcceptance.Acceptance = append(duplicateAcceptance.Acceptance, duplicateAcceptance.Acceptance[0])
	if body, status := reviewPolicyRequest(t, server, http.MethodPut, path, ownerPolicyRequestBody(t, duplicateAcceptance, "owner attempted duplicate ids", ""), reviewPolicyOwnerToken, nil); status != http.StatusBadRequest {
		t.Fatalf("duplicate acceptance IDs status = %d (%s), want 400", status, body)
	}
	wrongSource := controllerOwnerReviewTestPolicy("task-224")
	wrongSource.SourceKind = reviewcontract.PolicySourceProtectedRef
	if body, status := reviewPolicyRequest(t, server, http.MethodPut, path, ownerPolicyRequestBody(t, wrongSource, "owner attempted unsupported source", ""), reviewPolicyOwnerToken, nil); status != http.StatusBadRequest {
		t.Fatalf("unsupported source kind status = %d (%s), want 400", status, body)
	}

	body, status := reviewPolicyRequest(t, server, http.MethodPut, path, validBody, reviewPolicyOwnerToken, nil)
	if status != http.StatusCreated {
		t.Fatalf("register owner policy = %d (%s), want 201", status, body)
	}
	var first struct {
		Revision reviewauthority.Revision `json:"revision"`
	}
	if err := json.Unmarshal([]byte(body), &first); err != nil {
		t.Fatal(err)
	}
	if first.Revision.Sequence != 1 || first.Revision.Authorization.Method != "local_review_owner_capability" ||
		first.Revision.Policy.Acceptance[0].Text != policy.Acceptance[0].Text {
		t.Fatalf("registered revision did not retain owner provenance and acceptance: %+v", first.Revision)
	}
	if len(first.Revision.Policy.EvidenceProducers) != 1 || len(first.Revision.Policy.RepairBoundaries) != 1 ||
		len(first.Revision.Policy.Deferrals) != 1 || len(first.Revision.Policy.AttentionRules) != 1 ||
		first.Revision.Policy.PerPRAllowances.PacketObligations == nil || *first.Revision.Policy.PerPRAllowances.PacketObligations != 2 ||
		first.Revision.Policy.RepairBoundaries[0].MaxChangedLines != 40 || first.Revision.Policy.Deferrals[0].ExpiryEvent == "" {
		t.Fatalf("registered revision omitted owner configuration dimensions: %+v", first.Revision.Policy)
	}

	wrongCAS := controllerOwnerReviewTestPolicy("task-224")
	wrongCAS.Revision = "policy-v2"
	wrongCAS.Acceptance[0].Text = "Second explicit owner-approved acceptance revision."
	wrongCAS.Acceptance[0].TextSHA256 = reviewcontract.TextDigest(wrongCAS.Acceptance[0].Text)
	if body, status := reviewPolicyRequest(t, server, http.MethodPut, path, ownerPolicyRequestBody(t, wrongCAS, "owner updated policy", "sha256:stale"), reviewPolicyOwnerToken, nil); status != http.StatusConflict {
		t.Fatalf("stale CAS policy update = %d (%s), want 409", status, body)
	}

	server.Close()
	server = nil
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = nil
	// Reopen the same SQLite database path for restart persistence.
	store, err = sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	server = newReviewPolicyTestServer(store)
	body, status = reviewPolicyRequest(t, server, http.MethodGet, path, "", reviewPolicyOwnerToken, nil)
	if status != http.StatusOK {
		t.Fatalf("owner policy read after daemon/store restart = %d (%s), want 200", status, body)
	}
	var restored struct {
		Revision reviewauthority.Revision `json:"revision"`
	}
	if err := json.Unmarshal([]byte(body), &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Revision.PolicyPin.Digest != first.Revision.PolicyPin.Digest || restored.Revision.AcceptanceDigest != first.Revision.AcceptanceDigest {
		t.Fatalf("policy digests changed after restart: first=%+v restored=%+v", first.Revision, restored.Revision)
	}
	if len(restored.Revision.Policy.EvidenceProducers) != 1 || len(restored.Revision.Policy.RepairBoundaries) != 1 ||
		len(restored.Revision.Policy.Deferrals) != 1 || len(restored.Revision.Policy.AttentionRules) != 1 ||
		restored.Revision.Policy.PerPRAllowances.PacketObligations == nil || *restored.Revision.Policy.PerPRAllowances.PacketObligations != 2 {
		t.Fatalf("owner policy details were not restored: %+v", restored.Revision.Policy)
	}

	updateBody := ownerPolicyRequestBody(t, wrongCAS, "owner updated policy", first.Revision.PolicyPin.Digest)
	body, status = reviewPolicyRequest(t, server, http.MethodPut, path, updateBody, reviewPolicyOwnerToken, nil)
	if status != http.StatusCreated {
		t.Fatalf("owner CAS update = %d (%s), want 201", status, body)
	}
	var second struct {
		Revision reviewauthority.Revision `json:"revision"`
	}
	if err := json.Unmarshal([]byte(body), &second); err != nil {
		t.Fatal(err)
	}
	if second.Revision.Sequence != 2 || second.Revision.PreviousDigest != first.Revision.PolicyPin.Digest ||
		second.Revision.AcceptanceDigest == first.Revision.AcceptanceDigest {
		t.Fatalf("updated owner revision lineage = %+v", second.Revision)
	}
	revokeBody := `{"authorizationReason":"owner revoked this task source"}`
	if body, status := reviewPolicyRequest(t, server, http.MethodPost, path+"/revoke", revokeBody, "", nil); status != http.StatusForbidden {
		t.Fatalf("revoke without capability = %d (%s), want 403", status, body)
	}
	body, status = reviewPolicyRequest(t, server, http.MethodPost, path+"/revoke", revokeBody, reviewPolicyOwnerToken, nil)
	if status != http.StatusOK {
		t.Fatalf("revoke owner policy = %d (%s), want 200", status, body)
	}
	var revoked struct {
		Revision reviewauthority.Revision `json:"revision"`
	}
	if err := json.Unmarshal([]byte(body), &revoked); err != nil {
		t.Fatal(err)
	}
	if revoked.Revision.Active {
		t.Fatalf("revoked revision remains active: %+v", revoked.Revision)
	}
}

type requestOptions struct {
	caller bool
}

func newReviewPolicyTestServer(store *sqlite.Store) *httptest.Server {
	return httptest.NewServer(newReviewPolicyTestRouter(store))
}

func newReviewPolicyTestRouter(store *sqlite.Store) *chi.Mux {
	router := chi.NewRouter()
	router.Use(caller.Middleware)
	(&controllers.ProjectsController{ReviewPolicies: reviewauthority.NewProvider(store, nil),
		ReviewPolicyOwnerDigest: sha256.Sum256([]byte(reviewPolicyOwnerToken))}).Register(router)
	return router
}

func reviewPolicyRequest(t *testing.T, server *httptest.Server, method, path, body, token string, options *requestOptions) (string, int) {
	t.Helper()
	request, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if options != nil && options.caller {
		request.Header.Set(caller.Header, "agent-session")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var out strings.Builder
	if _, err := io.Copy(&out, response.Body); err != nil {
		t.Fatal(err)
	}
	return out.String(), response.StatusCode
}

func ownerPolicyRequestBody(t *testing.T, policy reviewcontract.Policy, reason, previous string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"policy": policy, "authorizationReason": reason, "expectedPreviousDigest": previous})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func controllerOwnerReviewTestPolicy(sourceID string) reviewcontract.Policy {
	text := "A mandatory acceptance check rejects invalid state."
	packetObligations, lateRepairFindingIDs := 2, 3
	rules := []reviewcontract.RuleDefinition{}
	for _, id := range []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleCorrectness,
		reviewcontract.RuleRegression, reviewcontract.RuleSecurityIntegrity, reviewcontract.RuleAPIArchitecture,
		reviewcontract.RuleEssentialTests, reviewcontract.RuleMandatoryProject} {
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-selected " + string(id)})
	}
	return reviewcontract.Policy{Version: reviewcontract.Version, OwnerID: "project-owner", Revision: "policy-v1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig, SourceID: sourceID, TaskClass: "backend",
		Rules: rules, Acceptance: []reviewcontract.AcceptanceClause{{ID: "AC-1", Text: text, TextSHA256: reviewcontract.TextDigest(text)}},
		SupportedInputs: []reviewcontract.PolicyEntry{{ID: "backend", Text: "Backend implementation."}},
		ExcludedInputs:  []reviewcontract.PolicyEntry{{ID: "deploy", Text: "No deployment behavior."}},
		ProtectedInvariants: []reviewcontract.PolicyEntry{{ID: "legacy", Text: "Preserve legacy review behavior.",
			TextSHA256: reviewcontract.TextDigest("Preserve legacy review behavior."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity}}},
		MandatoryRules: []reviewcontract.PolicyEntry{{ID: "daemon", Text: "Policy remains daemon-owned.",
			TextSHA256: reviewcontract.TextDigest("Policy remains daemon-owned."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleMandatoryProject}}},
		EvidenceProducers: []reviewcontract.EvidenceProducer{{ID: "go-test-receipt", Kind: "go-test", Description: "Owner-approved Go test receipt."}},
		RepairBoundaries: []reviewcontract.RepairBoundary{{ID: "bounded-backend-repair", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleCorrectness},
			PathPatterns: []string{"backend/internal/reviewauthority/*"}, MaxFiles: 2, MaxChangedLines: 40,
			Verification: "go test ./internal/reviewauthority", ForbiddenScopes: []string{"backend/internal/storage/*"}}},
		Deferrals: []reviewcontract.DeferralPolicy{{ID: "bounded-disabled-feature", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleCorrectness},
			Predicate: "The owner-disabled feature remains disabled.", Containment: "Keep the feature disabled.",
			ExpiryEvent: "Reassess when the feature is enabled.", AccountableRole: "project-owner"}},
		AttentionRules: []reviewcontract.AttentionRule{{ID: "urgent-integrity", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity},
			Trigger: "Credible active integrity exposure without containment.", RequiredEvidence: []string{reviewcontract.AttentionEvidenceReceipt},
			AccountableRole: "security-owner", Level: reviewcontract.AttentionUrgent}},
		PerPRAllowances: reviewcontract.Allowances{PacketObligations: &packetObligations, LateRepairFindingIDs: &lateRepairFindingIDs},
	}
}
