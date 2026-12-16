package reviewauthority

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

type memoryPilotControlStore struct {
	control StrictPilotControl
	events  []StrictPilotControl
}

func (m *memoryPilotControlStore) GetStrictPilotControl(context.Context) (StrictPilotControl, error) {
	return m.control, nil
}

func (m *memoryPilotControlStore) SetStrictPilotEnrollmentPaused(_ context.Context, paused bool, actor, reason string, now time.Time) (StrictPilotControl, error) {
	ts := now.UTC()
	m.control = StrictPilotControl{
		EnrollmentPaused: paused,
		Actor:            actor,
		Reason:           reason,
		UpdatedAt:        &ts,
	}
	m.events = append(m.events, m.control)
	return m.control, nil
}

type memoryAuthorityRepo struct {
	revisions map[string]Revision
}

func (r *memoryAuthorityRepo) RegisterOwnerReviewPolicy(_ context.Context, reg Registration) (Revision, error) {
	if r.revisions == nil {
		r.revisions = make(map[string]Revision)
	}
	pin, err := reg.Policy.Pin()
	if err != nil {
		return Revision{}, err
	}
	acc, err := reviewcontract.SnapshotDigest(reg.Policy.Acceptance)
	if err != nil {
		return Revision{}, err
	}
	rev := Revision{
		ProjectID:        reg.ProjectID,
		SourceID:         reg.SourceID,
		Sequence:         reg.Sequence,
		Policy:           reg.Policy,
		PolicyPin:        pin,
		AcceptanceDigest: acc,
		PreviousDigest:   reg.PreviousDigest,
		LineageDigest:    NewRevisionDigest(reg.ProjectID, reg.SourceID, reg.Sequence, reg.PreviousDigest, pin.Digest, acc, reg.Authorization),
		Authorization:    reg.Authorization,
		CreatedAt:        reg.Authorization.AuthorizedAt,
		Active:           true,
	}
	r.revisions[reg.ProjectID+"\x00"+reg.SourceID] = rev
	return rev, nil
}

func (r *memoryAuthorityRepo) GetCurrentOwnerReviewPolicy(_ context.Context, projectID, sourceID string) (Revision, error) {
	rev, ok := r.revisions[projectID+"\x00"+sourceID]
	if !ok {
		return Revision{}, ErrMissing
	}
	return rev, nil
}

func (r *memoryAuthorityRepo) RevokeOwnerReviewPolicy(_ context.Context, projectID, sourceID, _ string, auth Authorization) (Revision, error) {
	key := projectID + "\x00" + sourceID
	rev, ok := r.revisions[key]
	if !ok {
		return Revision{}, ErrMissing
	}
	rev.Active = false
	rev.Authorization = auth
	r.revisions[key] = rev
	return rev, nil
}

func (r *memoryAuthorityRepo) PinOwnerReviewAuthorityRun(context.Context, string, Revision) (RunPin, error) {
	return RunPin{}, nil
}

func (r *memoryAuthorityRepo) GetOwnerReviewAuthorityRunPin(context.Context, string) (RunPin, error) {
	return RunPin{}, ErrMissing
}

func pilotTestPolicy(sourceID string) reviewcontract.Policy {
	acceptance := "An owner-authorized policy pins exact mandatory acceptance text."
	packetObligations, lateRepairFindingIDs := 2, 3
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
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-selected category " + string(id)})
	}
	return reviewcontract.Policy{
		Version:    reviewcontract.Version,
		OwnerID:    "project-owner",
		Revision:   "rev-1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig,
		SourceID:   sourceID,
		TaskClass:  "backend",
		Rules:      rules,
		Acceptance: []reviewcontract.AcceptanceClause{{
			ID:         "AC-1",
			Text:       acceptance,
			TextSHA256: reviewcontract.TextDigest(acceptance),
		}},
		SupportedInputs: []reviewcontract.PolicyEntry{{ID: "backend", Text: "Backend implementation."}},
		ExcludedInputs:  []reviewcontract.PolicyEntry{{ID: "release", Text: "Release and deployment behavior."}},
		ProtectedInvariants: []reviewcontract.PolicyEntry{{
			ID:         "legacy",
			Text:       "Preserve legacy review behavior.",
			TextSHA256: reviewcontract.TextDigest("Preserve legacy review behavior."),
			RuleIDs:    []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity},
		}},
		MandatoryRules: []reviewcontract.PolicyEntry{{
			ID:         "daemon-boundary",
			Text:       "Configuration remains daemon-owned.",
			TextSHA256: reviewcontract.TextDigest("Configuration remains daemon-owned."),
			RuleIDs:    []reviewcontract.RuleID{reviewcontract.RuleMandatoryProject},
		}},
		EvidenceProducers: []reviewcontract.EvidenceProducer{{
			ID:          "go-test-receipt",
			Kind:        "go-test",
			Description: "Owner-approved Go test receipt.",
		}},
		RepairBoundaries: []reviewcontract.RepairBoundary{{
			ID:              "bounded-backend-repair",
			RuleIDs:         []reviewcontract.RuleID{reviewcontract.RuleCorrectness},
			PathPatterns:    []string{"backend/internal/reviewauthority/*"},
			MaxFiles:        2,
			MaxChangedLines: 40,
			Verification:    "go test ./internal/reviewauthority",
			ForbiddenScopes: []string{"backend/internal/storage/*"},
		}},
		Deferrals: []reviewcontract.DeferralPolicy{{
			ID:              "bounded-disabled-feature",
			RuleIDs:         []reviewcontract.RuleID{reviewcontract.RuleCorrectness},
			Predicate:       "The owner-disabled feature remains disabled.",
			Containment:     "Keep the feature disabled.",
			ExpiryEvent:     "Reassess when the feature is enabled.",
			AccountableRole: "project-owner",
		}},
		AttentionRules: []reviewcontract.AttentionRule{{
			ID:               "urgent-integrity",
			RuleIDs:          []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity},
			Trigger:          "Credible active integrity exposure without containment.",
			RequiredEvidence: []string{reviewcontract.AttentionEvidenceReceipt},
			AccountableRole:  "security-owner",
			Level:            reviewcontract.AttentionUrgent,
		}},
		PerPRAllowances: reviewcontract.Allowances{
			PacketObligations:    &packetObligations,
			LateRepairFindingIDs: &lateRepairFindingIDs,
		},
	}
}

func TestStrictPilotCohortMatchPrecedenceAndSelectorPause(t *testing.T) {
	ctx := context.Background()
	cohort, err := ParseStrictCohort("proj-1=proj-default, proj-1@https://github.com/acme/app/pull/10=pr-specific")
	if err != nil {
		t.Fatalf("ParseStrictCohort: %v", err)
	}

	disabledCfg := StrictPilotConfig{Enabled: false, Cohort: cohort}
	if _, matched, err := disabledCfg.Match("proj-1", "https://github.com/acme/app/pull/10"); err != nil || matched {
		t.Fatalf("disabled config matched=%v err=%v, want false/nil", matched, err)
	}

	enabledCfg := StrictPilotConfig{Enabled: true, Cohort: cohort}
	entry, matched, err := enabledCfg.Match("proj-1", "https://github.com/acme/app/pull/10")
	if err != nil || !matched || entry.SourceID != "pr-specific" {
		t.Fatalf("PR-specific match = (%+v, %v, %v), want source pr-specific", entry, matched, err)
	}
	entry, matched, err = enabledCfg.Match("proj-1", "https://github.com/acme/app/pull/11")
	if err != nil || !matched || entry.SourceID != "proj-default" {
		t.Fatalf("project-level match = (%+v, %v, %v), want source proj-default", entry, matched, err)
	}
	if _, matched, err := enabledCfg.Match("proj-other", "https://github.com/acme/app/pull/10"); err != nil || matched {
		t.Fatalf("unrelated project matched=%v err=%v", matched, err)
	}
	if _, matched, err := enabledCfg.Match("proj-1", "https://gitlab.com/acme/app/-/merge_requests/1"); !errors.Is(err, ErrInvalid) || !matched {
		t.Fatalf("non-github PR under project cohort = matched=%v err=%v, want ErrInvalid", matched, err)
	}

	repo := &memoryAuthorityRepo{}
	owner := NewProvider(repo, func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) })
	if _, err := owner.RegisterOwnerPolicy(ctx, "proj-1", "pr-specific", pilotTestPolicy("pr-specific"), "", "enable strict pilot"); err != nil {
		t.Fatalf("RegisterOwnerPolicy: %v", err)
	}
	ctrlStore := &memoryPilotControlStore{}
	pilot := NewPilot(owner, enabledCfg, ctrlStore, true, false)

	sel := pilot.Selector()
	if sel == nil {
		t.Fatal("Selector() returned nil for enabled pilot")
	}
	selection, ok, err := sel(ctx, "proj-1", "https://github.com/acme/app/pull/10")
	if err != nil || !ok || selection.SourceID != "pr-specific" || selection.QualificationProfile != reviewcontract.QualificationProfileReceiptQualified {
		t.Fatalf("Selector active = (%+v, %v, %v)", selection, ok, err)
	}

	if _, err := pilot.Stop(ctx, "pause for operator review"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if selection, ok, err := sel(ctx, "proj-1", "https://github.com/acme/app/pull/10"); err != nil || ok || selection.SourceID != "" {
		t.Fatalf("Selector while paused = (%+v, %v, %v), want unselected", selection, ok, err)
	}

	status := pilot.InspectPR(ctx, "proj-1", "https://github.com/acme/app/pull/10", false, "", true, nil)
	if status.EnrollmentState != "continuity_locked" || status.EffectiveMode != "blocked" || status.IncrementalEnabled {
		t.Fatalf("paused continuity status = %+v", status)
	}

	if _, err := pilot.Resume(ctx, "resume bounded pilot"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	status = pilot.InspectPR(ctx, "proj-1", "https://github.com/acme/app/pull/10", false, "", true, nil)
	if !status.Enrolled || status.EnrollmentState != "enrolled" || status.EffectiveMode != "strict_full" || status.TrustedReceiptSourceReady || status.IncrementalEnabled {
		t.Fatalf("resumed enrolled status = %+v", status)
	}

	heldStatus := pilot.InspectPR(ctx, "proj-1", "https://github.com/acme/app/pull/10", true, "trusted_receipt_unavailable", true, nil)
	if heldStatus.EnrollmentState != "blocked" || heldStatus.EffectiveMode != "blocked" || !heldStatus.HoldActive || heldStatus.HoldReason != "trusted_receipt_unavailable" {
		t.Fatalf("held status = %+v", heldStatus)
	}

	summary, err := pilot.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if !summary.Enabled || summary.EnrollmentPaused || summary.IncrementalEnabled || !summary.NativeTransportReady || summary.TrustedReceiptReady || len(summary.Cohort) != 2 {
		t.Fatalf("Summary = %+v", summary)
	}
	if summary.Cohort[0].AuthorityState != "missing" || summary.Cohort[1].AuthorityState != "active" {
		t.Fatalf("cohort states = %+v", summary.Cohort)
	}
}

func TestStructuralOnlyPilotPinsDeterministicGitHubReceiptRequirements(t *testing.T) {
	ctx := context.Background()
	prURL := "https://github.com/acme/app/pull/11"
	cohort, err := ParseStrictCohort("proj-1@" + prURL + "=structural-policy")
	if err != nil {
		t.Fatal(err)
	}
	owner := NewProvider(&memoryAuthorityRepo{}, nil)
	policy := pilotTestPolicy("structural-policy")
	if _, err := owner.RegisterOwnerPolicy(ctx, "proj-1", policy.SourceID, policy, "", "owner selected structural-only pilot"); err != nil {
		t.Fatal(err)
	}
	producer := domain.StrictReceiptProducerStatus{
		ID: "go-test-receipt", Kind: "go-test", Mode: "github_checks", Ready: true,
		RequiredChecks: []string{"ci/test"}, CoverageUnits: []string{"acceptance:AC-1"},
	}
	pilot := NewPilot(owner, StrictPilotConfig{Enabled: true, Cohort: cohort,
		QualificationProfile: reviewcontract.QualificationProfileStructuralOnly, IncrementalEnabled: true}, &memoryPilotControlStore{}, true, false).
		WithReceiptReadiness(true, "", []domain.StrictReceiptProducerStatus{producer})
	if err := pilot.ValidateLaunchReadiness(); err != nil {
		t.Fatalf("ValidateLaunchReadiness() = %v", err)
	}
	selection, selected, err := pilot.Selector()(ctx, "proj-1", prURL)
	if err != nil || !selected || selection.SourceID != policy.SourceID ||
		selection.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly {
		t.Fatalf("structural selection = (%+v, %v, %v)", selection, selected, err)
	}
	if len(selection.RequiredReceiptRequirements) != 0 {
		t.Fatalf("structural-only selection must pin no CI receipt requirement: %+v", selection.RequiredReceiptRequirements)
	}
	status := pilot.InspectPR(ctx, "proj-1", prURL, false, "", false, nil)
	if status.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly || !strings.Contains(status.QualificationNote, "declared") ||
		!status.IncrementalConfigured || !status.IncrementalEnabled {
		t.Fatalf("structural-only PR status = %+v", status)
	}
	summary, err := pilot.Summary(ctx)
	if err != nil || !summary.IncrementalConfigured || !summary.IncrementalEnabled {
		t.Fatalf("structural-only pilot incremental status = %+v err=%v", summary, err)
	}

	// With no github_checks producer at all (or a broken one), structural-only
	// review stays launchable and incremental stays effective: CI is not a
	// review prerequisite.
	for name, p := range map[string]*Pilot{
		"snapshot-only": NewPilot(owner, StrictPilotConfig{Enabled: true, Cohort: cohort,
			QualificationProfile: reviewcontract.QualificationProfileStructuralOnly, IncrementalEnabled: true}, &memoryPilotControlStore{}, true, true).
			WithReceiptReadiness(true, "", []domain.StrictReceiptProducerStatus{{ID: "snapshot", Kind: "snapshot-verifier", Mode: "snapshot_verifier", Ready: true}}),
		"no-producers": NewPilot(owner, StrictPilotConfig{Enabled: true, Cohort: cohort,
			QualificationProfile: reviewcontract.QualificationProfileStructuralOnly, IncrementalEnabled: true}, &memoryPilotControlStore{}, true, false),
		"broken-ci-producer": NewPilot(owner, StrictPilotConfig{Enabled: true, Cohort: cohort,
			QualificationProfile: reviewcontract.QualificationProfileStructuralOnly, IncrementalEnabled: true}, &memoryPilotControlStore{}, true, false).
			WithReceiptReadiness(false, "github unavailable", []domain.StrictReceiptProducerStatus{producer}),
	} {
		if err := p.ValidateLaunchReadiness(); err != nil {
			t.Fatalf("%s: ValidateLaunchReadiness() = %v, want nil", name, err)
		}
		st := p.InspectPR(ctx, "proj-1", prURL, false, "", false, nil)
		if st.EnrollmentState != "enrolled" || !st.IncrementalEnabled {
			t.Fatalf("%s: PR status = %+v, want enrolled with incremental effective", name, st)
		}
		sel, selected, err := p.Selector()(ctx, "proj-1", prURL)
		if err != nil || !selected || len(sel.RequiredReceiptRequirements) != 0 {
			t.Fatalf("%s: selection = (%+v, %v, %v)", name, sel, selected, err)
		}
	}
	// receipt_qualified keeps requiring a ready receipt source.
	rq := NewPilot(owner, StrictPilotConfig{Enabled: true, Cohort: cohort}, &memoryPilotControlStore{}, true, false).
		WithReceiptReadiness(false, "github unavailable", nil)
	if err := rq.ValidateLaunchReadiness(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("receipt_qualified readiness = %v, want ErrInvalid", err)
	}
}
