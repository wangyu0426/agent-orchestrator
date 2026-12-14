package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestOwnerReviewPolicyRegistrationUsesCASAndRevalidatesCurrentRevision(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "owner-policy")
	provider := reviewauthority.NewProvider(s, func() time.Time { return time.Date(2026, 12, 14, 1, 2, 3, 0, time.UTC) })
	policy := ownerReviewTestPolicy("source/review")

	first, err := provider.RegisterOwnerPolicy(ctx, "owner-policy", policy.SourceID, policy, "", "owner approved initial policy")
	if err != nil {
		t.Fatalf("register initial policy: %v", err)
	}
	if first.Sequence != 1 || first.Authorization.Method != "local_review_owner_capability" || first.Authorization.Actor != "owner_capability" {
		t.Fatalf("initial revision provenance = %+v", first)
	}
	resolved, err := provider.Resolve(ctx, "owner-policy", policy.SourceID)
	if err != nil || resolved.PolicyPin != first.PolicyPin || resolved.AcceptanceDigest != first.AcceptanceDigest {
		t.Fatalf("resolved initial revision = %+v, err=%v", resolved, err)
	}

	secondPolicy := ownerReviewTestPolicy(policy.SourceID)
	secondPolicy.Revision = "policy-v2"
	secondPolicy.Acceptance[0].Text = "The owner-approved acceptance text for revision two."
	secondPolicy.Acceptance[0].TextSHA256 = reviewcontract.TextDigest(secondPolicy.Acceptance[0].Text)
	if _, err := provider.RegisterOwnerPolicy(ctx, "owner-policy", policy.SourceID, secondPolicy, "sha256:wrong", "owner approved revision two"); !errors.Is(err, reviewauthority.ErrConflict) {
		t.Fatalf("register with stale expected digest = %v, want conflict", err)
	}
	second, err := provider.RegisterOwnerPolicy(ctx, "owner-policy", policy.SourceID, secondPolicy, first.PolicyPin.Digest, "owner approved revision two")
	if err != nil {
		t.Fatalf("register second revision: %v", err)
	}
	if second.Sequence != 2 || second.PreviousDigest != first.PolicyPin.Digest || second.AcceptanceDigest == first.AcceptanceDigest {
		t.Fatalf("second revision lineage = %+v", second)
	}
	if _, err := provider.Revalidate(ctx, "owner-policy", policy.SourceID, first.PolicyPin, first.AcceptanceDigest); !errors.Is(err, reviewauthority.ErrStale) {
		t.Fatalf("revalidate old revision = %v, want stale", err)
	}

	revoked, err := provider.RevokeOwnerPolicy(ctx, "owner-policy", policy.SourceID, "owner revoked the source")
	if err != nil || revoked.Active {
		t.Fatalf("revoke current revision = %+v, err=%v", revoked, err)
	}
	if _, err := provider.Resolve(ctx, "owner-policy", policy.SourceID); !errors.Is(err, reviewauthority.ErrRevoked) {
		t.Fatalf("resolve revoked policy = %v, want revoked", err)
	}
	inspected, err := provider.Inspect(ctx, "owner-policy", policy.SourceID)
	if err != nil || inspected.Active || inspected.PolicyPin != second.PolicyPin {
		t.Fatalf("inspect revoked source = %+v, err=%v", inspected, err)
	}
}

func TestOwnerReviewRunPinSurvivesRestartAndLegacyVerdictPathFailsClosed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s != nil {
			_ = s.Close()
		}
	})
	seedProject(t, s, "owner-pin")
	session, err := s.CreateSession(ctx, sampleRecord("owner-pin"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertReview(ctx, domain.Review{ID: "owner-pin-review", SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	const prURL = "https://github.com/acme/repo/pull/224"
	if err := s.InsertReviewRun(ctx, domain.ReviewRun{ID: "owner-pin-run", ReviewID: "owner-pin-review", SessionID: session.ID,
		Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, PRURL: prURL, TargetSHA: strings.Repeat("a", 40),
		Status: domain.ReviewRunRunning, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	provider := reviewauthority.NewProvider(s, nil)
	policy := ownerReviewTestPolicy("source/owner-pin")
	revision, err := provider.RegisterOwnerPolicy(ctx, "owner-pin", policy.SourceID, policy, "", "owner approved run policy")
	if err != nil {
		t.Fatal(err)
	}
	pin, err := provider.PinRun(ctx, "owner-pin-run", "owner-pin", policy.SourceID)
	if err != nil {
		t.Fatalf("pin run: %v", err)
	}
	if pin.PolicyDigest != revision.PolicyPin.Digest || pin.AcceptanceDigest != revision.AcceptanceDigest || pin.Snapshot.Policy.Acceptance[0].Text != policy.Acceptance[0].Text {
		t.Fatalf("run pin did not capture owner snapshot: %+v", pin)
	}
	if len(pin.Snapshot.Policy.EvidenceProducers) != 1 || len(pin.Snapshot.Policy.RepairBoundaries) != 1 ||
		len(pin.Snapshot.Policy.Deferrals) != 1 || len(pin.Snapshot.Policy.AttentionRules) != 1 ||
		pin.Snapshot.Policy.PerPRAllowances.PacketObligations == nil || *pin.Snapshot.Policy.PerPRAllowances.PacketObligations != 2 {
		t.Fatalf("run pin omitted owner policy bounds: %+v", pin.Snapshot.Policy)
	}
	mutated := pin
	mutated.Snapshot.Policy.Acceptance[0].Text = "reviewer-authored replacement"
	if err := reviewauthority.ValidateRunPin(mutated); !errors.Is(err, reviewauthority.ErrInvalid) {
		t.Fatalf("mutated acceptance snapshot validation = %v, want invalid", err)
	}
	if _, err := provider.RevalidateRun(ctx, pin.RunID); err != nil {
		t.Fatalf("revalidate initial run pin: %v", err)
	}
	if _, err := s.UpdateReviewRunResult(ctx, pin.RunID, domain.ReviewRunComplete, domain.VerdictApproved, "legacy result", "", false); err == nil {
		t.Fatal("legacy review result path accepted a verdict for a policy-pinned run")
	}
	run, found, err := s.GetReviewRun(ctx, pin.RunID)
	if err != nil || !found || run.StrictPlanDigest == "" || run.EvidencePlan != nil {
		t.Fatalf("pinned run downgrade marker = %+v, found=%v err=%v", run, found, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil

	s, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	provider = reviewauthority.NewProvider(s, nil)
	restartedPin, err := provider.RevalidateRun(ctx, pin.RunID)
	if err != nil || restartedPin.PinDigest != pin.PinDigest || restartedPin.Snapshot.PolicyPin != revision.PolicyPin {
		t.Fatalf("revalidated pin after restart = %+v, err=%v", restartedPin, err)
	}

	changed := ownerReviewTestPolicy(policy.SourceID)
	changed.Revision = "policy-v2"
	changed.Acceptance[0].Text = "New owner-approved acceptance for the next revision."
	changed.Acceptance[0].TextSHA256 = reviewcontract.TextDigest(changed.Acceptance[0].Text)
	if _, err := provider.RegisterOwnerPolicy(ctx, "owner-pin", policy.SourceID, changed, revision.PolicyPin.Digest, "owner approved next revision"); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.RevalidateRun(ctx, pin.RunID); !errors.Is(err, reviewauthority.ErrStale) {
		t.Fatalf("revalidate pin after policy revision = %v, want stale", err)
	}
	storedPin, err := provider.RetrieveRunSnapshot(ctx, pin.RunID)
	if err != nil || storedPin.PinDigest != pin.PinDigest || storedPin.Snapshot.Policy.Acceptance[0].Text != policy.Acceptance[0].Text {
		t.Fatalf("immutable stored snapshot = %+v err=%v", storedPin, err)
	}
}

func ownerReviewTestPolicy(sourceID string) reviewcontract.Policy {
	acceptance := "An owner-authorized policy pins exact mandatory acceptance text."
	packetObligations, lateRepairFindingIDs := 2, 3
	rules := []reviewcontract.RuleDefinition{}
	for _, id := range []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleCorrectness,
		reviewcontract.RuleRegression, reviewcontract.RuleSecurityIntegrity, reviewcontract.RuleAPIArchitecture,
		reviewcontract.RuleEssentialTests, reviewcontract.RuleMandatoryProject} {
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-selected category " + string(id)})
	}
	return reviewcontract.Policy{Version: reviewcontract.Version, OwnerID: "project-owner", Revision: "policy-v1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig, SourceID: sourceID, TaskClass: "backend",
		Rules: rules, Acceptance: []reviewcontract.AcceptanceClause{{ID: "AC-1", Text: acceptance, TextSHA256: reviewcontract.TextDigest(acceptance)}},
		SupportedInputs: []reviewcontract.PolicyEntry{{ID: "backend", Text: "Backend implementation."}},
		ExcludedInputs:  []reviewcontract.PolicyEntry{{ID: "release", Text: "Release and deployment behavior."}},
		ProtectedInvariants: []reviewcontract.PolicyEntry{{ID: "legacy", Text: "Preserve legacy review behavior.",
			TextSHA256: reviewcontract.TextDigest("Preserve legacy review behavior."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity}}},
		MandatoryRules: []reviewcontract.PolicyEntry{{ID: "daemon-boundary", Text: "Configuration remains daemon-owned.",
			TextSHA256: reviewcontract.TextDigest("Configuration remains daemon-owned."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleMandatoryProject}}},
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
