package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type strictCheckingLauncher struct {
	*fakeLauncher
	supportErr error
}

func (l *strictCheckingLauncher) SupportsStrictReview(domain.ReviewerHarness, domain.ReviewerInterfaceMode) error {
	return l.supportErr
}

type staticPilotControlStore struct {
	paused bool
}

func (s *staticPilotControlStore) GetStrictPilotControl(context.Context) (reviewauthority.StrictPilotControl, error) {
	return reviewauthority.StrictPilotControl{EnrollmentPaused: s.paused}, nil
}

func (s *staticPilotControlStore) SetStrictPilotEnrollmentPaused(_ context.Context, paused bool, actor, reason string, now time.Time) (reviewauthority.StrictPilotControl, error) {
	s.paused = paused
	return reviewauthority.StrictPilotControl{EnrollmentPaused: paused, Actor: actor, Reason: reason, UpdatedAt: &now}, nil
}

func TestStrictPilotEngineFailsClosedOnMissingNativeTransportAndUnsupportedHarness(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpenAt(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	worker := liveWorker()
	worker.ProjectID = "mer"
	seedReviewWorker(t, store, worker)
	headSHA, baseSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pr := domain.PullRequest{
		URL: "https://github.com/o/r/pull/101", SessionID: worker.ID,
		Provider: "github", Host: "github.com", Repo: "o/r", HeadRepo: "o/r",
		Number: 101, BaseSHA: baseSHA, HeadSHA: headSHA,
	}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	owner := reviewauthority.NewProvider(store, nil)
	policy := lifecycleAdmissionTestPolicy()
	if _, err := owner.RegisterOwnerPolicy(ctx, string(worker.ProjectID), policy.SourceID, policy, "", "pilot test"); err != nil {
		t.Fatal(err)
	}
	cohort, err := reviewauthority.ParseStrictCohort("mer@" + pr.URL + "=" + policy.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	pilot := reviewauthority.NewPilot(owner, reviewauthority.StrictPilotConfig{Enabled: true, Cohort: cohort}, store, false, false)
	admission := reviewauthority.NewFullReviewPlanProvider(owner, pilot.Selector())

	t.Run("missing native transport refuses without spawning", func(t *testing.T) {
		launcher := &fakeLauncher{handle: "reviewer-pane"}
		engine := New(Deps{
			Store: store, Sessions: fakeSessions{rec: worker, ok: true}, PRs: fakePRs{prs: []domain.PullRequest{pr}},
			Projects: fakeProjects{}, Evidence: &fakeReviewEvidence{}, Launcher: launcher,
			NativeReviewSubmissions: false,
			FullReviewAdmission:     admission,
			StrictReviewInspector:   pilot,
			NewID:                   func() string { return "run-no-native" },
		})
		if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("TriggerWithOptions without native transport = %v, want ErrInvalid", err)
		}
		if launcher.spawned {
			t.Fatal("launcher spawned despite missing native transport")
		}
		listed, err := engine.List(ctx, worker.ID)
		if err != nil || len(listed.Reviews) != 1 || listed.Reviews[0].StrictReview == nil {
			t.Fatalf("List() = %+v err=%v", listed, err)
		}
		if listed.Reviews[0].StrictReview.EffectiveMode != "blocked" {
			t.Fatalf("StrictReview = %+v, want blocked mode", listed.Reviews[0].StrictReview)
		}
	})

	t.Run("unsupported harness transport refuses without spawning", func(t *testing.T) {
		launcher := &strictCheckingLauncher{
			fakeLauncher: &fakeLauncher{handle: "reviewer-pane"},
			supportErr:   errors.New("harness fake does not support strict prompts"),
		}
		pilotWithNative := reviewauthority.NewPilot(owner, reviewauthority.StrictPilotConfig{Enabled: true, Cohort: cohort}, store, true, false)
		engine := New(Deps{
			Store: store, Sessions: fakeSessions{rec: worker, ok: true}, PRs: fakePRs{prs: []domain.PullRequest{pr}},
			Projects: fakeProjects{}, Evidence: &fakeReviewEvidence{}, Launcher: launcher,
			NativeReviewSubmissions: true,
			FullReviewAdmission:     admission,
			StrictReviewInspector:   pilotWithNative,
			NewID:                   func() string { return "run-bad-harness" },
		})
		if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("TriggerWithOptions unsupported harness = %v, want ErrInvalid", err)
		}
		if launcher.spawned {
			t.Fatal("launcher spawned despite unsupported harness")
		}
	})
}

func TestStrictPilotBlocksLegacyBypassAndActiveHold(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpenAt(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	worker := liveWorker()
	worker.ProjectID = "mer"
	seedReviewWorker(t, store, worker)
	headSHA, baseSHA := strings.Repeat("c", 40), strings.Repeat("d", 40)
	pr := domain.PullRequest{
		URL: "https://github.com/o/r/pull/102", SessionID: worker.ID,
		Provider: "github", Host: "github.com", Repo: "o/r", HeadRepo: "o/r",
		Number: 102, BaseSHA: baseSHA, HeadSHA: headSHA,
	}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	owner := reviewauthority.NewProvider(store, nil)
	policy := lifecycleAdmissionTestPolicy()
	rev, err := owner.RegisterOwnerPolicy(ctx, string(worker.ProjectID), policy.SourceID, policy, "", "pilot test")
	if err != nil {
		t.Fatal(err)
	}
	ctrl := &staticPilotControlStore{paused: false}
	cohort, err := reviewauthority.ParseStrictCohort("mer@" + pr.URL + "=" + policy.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	pilot := reviewauthority.NewPilot(owner, reviewauthority.StrictPilotConfig{Enabled: true, Cohort: cohort}, ctrl, true, false)
	admission := reviewauthority.NewFullReviewPlanProvider(owner, pilot.Selector())
	launcher := &fakeLauncher{handle: "reviewer-pane"}
	engine := New(Deps{
		Store: store, Sessions: fakeSessions{rec: worker, ok: true}, PRs: fakePRs{prs: []domain.PullRequest{pr}},
		Projects: fakeProjects{}, Evidence: &fakeReviewEvidence{}, Launcher: launcher,
		NativeReviewSubmissions: true,
		FullReviewAdmission:     admission,
		StrictReviewInspector:   pilot,
		Clock:                   func() time.Time { return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) },
		NewID:                   func() string { return "run-bypass-1" },
	})

	// Manual trigger must fail closed rather than silently creating a legacy review for an enrolled strict PR.
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerManual}); !errors.Is(err, ErrConflict) {
		t.Fatalf("manual trigger on enrolled strict PR = %v, want ErrConflict", err)
	}
	if launcher.spawned {
		t.Fatal("manual legacy trigger spawned reviewer on enrolled strict PR")
	}

	// Pin an initial strict run and commit a hold on it.
	res, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto})
	if err != nil || !res.Created {
		t.Fatalf("initial strict TriggerWithOptions = (%+v, %v)", res, err)
	}
	run, _, _ := store.GetReviewRun(ctx, res.Run.ID)
	pin, err := rev.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	accDigest, err := reviewcontract.SnapshotDigest(rev.Policy.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(run.ID + run.TargetSHA))
	coverage := make([]reviewcontract.CoverageUnit, 0, len(run.AssessmentAuthority.RequiredCoverage))
	for _, unitID := range run.AssessmentAuthority.RequiredCoverage {
		coverage = append(coverage, reviewcontract.CoverageUnit{
			ID: unitID, Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"},
		})
	}
	if len(coverage) == 0 {
		coverage = []reviewcontract.CoverageUnit{{ID: "acceptance:AC-1", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"}}}
	}
	covUnitID := coverage[0].ID
	holdAssessment := &reviewcontract.Assessment{
		Version:          reviewcontract.Version,
		RunID:            run.ID,
		TargetSHA:        run.TargetSHA,
		Policy:           pin,
		Acceptance:       append([]reviewcontract.AcceptanceClause(nil), rev.Policy.Acceptance...),
		AcceptanceDigest: accDigest,
		PlanDigest:       run.StrictPlanDigest,
		Completion:       reviewcontract.CompletionComplete,
		Consistency:      reviewcontract.ConsistencyUncertain,
		Uncertainty:      []string{"trusted_receipt_unavailable"},
		Coverage:         coverage,
		Evidence: []reviewcontract.EvidenceReference{{
			ID: "entry", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceEntry,
			HeadSHA: run.TargetSHA, Path: "backend/a.go", BlobSHA: strings.Repeat("7", 40),
			StartLine: 1, EndLine: 2, ContentSHA256: "sha256:" + strings.Repeat("8", 64),
		}},
		Prior: []reviewcontract.PriorFinding{},
		Findings: []reviewcontract.Finding{{
			RuleID: reviewcontract.RuleAcceptanceViolation, CoverageUnitID: covUnitID,
			AcceptanceClauseID: "AC-1",
			Origin:             reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalHold,
			RepairAuthorization: reviewcontract.RepairNone, OwnerAttention: reviewcontract.AttentionNone,
			Obligation: reviewcontract.ObligationAcceptance, Consequence: reviewcontract.ConsequenceS1,
			Reachability: reviewcontract.ReachSupported, EvidenceStrength: reviewcontract.EvidenceAnchoredIncomplete,
			Urgency: reviewcontract.UrgencyBeforeAcceptance, Deferrability: reviewcontract.DeferralForbidden,
			Claim: reviewcontract.SemanticClaim{
				Title:             "Held acceptance check",
				Trigger:           "Submission missing trusted receipt.",
				Preconditions:     "Strict full review active.",
				Expected:          "Trusted coverage receipt verified.",
				Oracle:            "Pinned acceptance policy.",
				Actual:            "Trusted receipt unavailable.",
				Impact:            "Cannot verify complete coverage.",
				Affected:          "Pull request acceptance boundary.",
				ConsideredGuards:  "None.",
				WhyDeferralFails:  "Hold cannot be deferred.",
				UncertaintyReason: "Missing trusted receipt.",
			},
			EvidenceIDs: []string{"entry"},
		}},
	}
	// Note: ledger.PrepareCommit assigns canonical finding IDs when finding.ID == "".
	// ValidateAssessment requires non-empty local finding ID only before ID strip, so
	// give a temporary local ID for preflight validation, then clear it for PrepareCommit.
	holdAssessment.Findings[0].ID = "temp-hold-1"
	if err := reviewcontract.ValidateFullAssessment(*run.AssessmentAuthority, holdAssessment); err != nil {
		t.Fatalf("validate hold assessment: %v", err)
	}
	encodedAssessment, err := json.Marshal(holdAssessment)
	if err != nil {
		t.Fatal(err)
	}
	encodedEvidence, err := json.Marshal(holdAssessment.Evidence[0])
	if err != nil {
		t.Fatal(err)
	}
	fullRec := reviewledger.SealFullRecord(reviewledger.FullRecord{
		QualificationVersion: 1,
		Scope:                "full",
		At:                   time.Date(2026, 12, 15, 0, 1, 0, 0, time.UTC),
		EvidencePlanID:       run.EvidencePlan.EvidenceID,
		PolicyDigest:         pin.Digest,
		VerifiedAssessment:   reviewcontract.TextDigest(string(encodedAssessment)),
		VerifiedCoverage:     []string{covUnitID},
		VerifiedEvidence: []reviewledger.EvidenceQualification{{
			ID: "entry", Digest: reviewcontract.TextDigest(string(encodedEvidence)),
		}},
		Witnesses: []reviewledger.Witness{{
			Key:              "held-1",
			VerifiedEvidence: []string{"entry"},
		}},
		HoldReasons: []string{"trusted_receipt_unavailable"},
	})
	if _, _, err := store.CommitReviewFindingAssessment(ctx, reviewledger.CommitInput{
		Run: run, Authority: *run.AssessmentAuthority, Assessment: holdAssessment, Full: &fullRec,
		ExpectedRevision: 0, CoverageRevision: 1, RequestDigest: hex.EncodeToString(digest[:]),
		CurrentPolicyRevision: rev.Policy.Revision, CurrentPolicyDigest: pin.Digest,
		DecisionBasisJSON: `{"basis":"hold"}`, GithubReviewState: domain.GithubReviewStateNotPosted,
	}); err != nil {
		t.Fatalf("commit hold assessment: %v", err)
	}

	// Active hold blocks new auto strict launch and exposes hold on List().
	pr.HeadSHA = strings.Repeat("e", 40)
	engine.prs = fakePRs{prs: []domain.PullRequest{pr}}
	engine.newID = func() string { return "run-after-hold" }
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto}); !errors.Is(err, ErrConflict) {
		t.Fatalf("auto trigger with active hold = %v, want ErrConflict", err)
	}
	listed, err := engine.List(ctx, worker.ID)
	if err != nil || len(listed.Reviews) != 1 || listed.Reviews[0].StrictReview == nil || !listed.Reviews[0].StrictReview.HoldActive {
		t.Fatalf("listed reviews after hold = %+v err=%v", listed, err)
	}

	// Pause pilot enrollment: manual and auto triggers must still fail closed due to continuity/hold.
	ctrl.paused = true
	engine.newID = func() string { return "run-bypass-paused" }
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerManual}); !errors.Is(err, ErrConflict) {
		t.Fatalf("manual trigger after pause on strict continuity PR = %v, want ErrConflict", err)
	}
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto}); !errors.Is(err, ErrConflict) {
		t.Fatalf("auto trigger after pause on strict continuity PR = %v, want ErrConflict", err)
	}
	_ = fmt.Sprintf("verified hold inspection: %+v", listed.Reviews[0].StrictReview)
}
