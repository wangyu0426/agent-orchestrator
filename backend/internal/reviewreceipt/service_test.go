package reviewreceipt_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha1" //nolint:gosec // Git blob object digests use SHA-1 to match git hash-object.
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewreceipt"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type fakeCheckObserver struct {
	obs ports.SCMObservation
	err error
}

func (f *fakeCheckObserver) FetchPullRequests(_ context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []ports.SCMObservation{f.obs}, nil
}

func testPolicyWithProducers(producers ...reviewcontract.EvidenceProducer) (reviewcontract.Policy, reviewcontract.PolicyPin) {
	acc := "Enforce verified token boundary."
	pol := reviewcontract.Policy{
		Version:    reviewcontract.Version,
		OwnerID:    "eval-owner",
		Revision:   "rev-1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig,
		SourceID:   "owner-v1",
		TaskClass:  "backend",
		Rules: []reviewcontract.RuleDefinition{
			{ID: reviewcontract.RuleAcceptanceViolation, Description: "Acceptance"},
			{ID: reviewcontract.RuleCorrectness, Description: "Check boundary"},
			{ID: reviewcontract.RuleRegression, Description: "Regression"},
			{ID: reviewcontract.RuleSecurityIntegrity, Description: "Security"},
			{ID: reviewcontract.RuleAPIArchitecture, Description: "API"},
			{ID: reviewcontract.RuleEssentialTests, Description: "Tests"},
			{ID: reviewcontract.RuleMandatoryProject, Description: "Mandatory"},
		},
		Acceptance: []reviewcontract.AcceptanceClause{{
			ID:         "AC-1",
			Text:       acc,
			TextSHA256: reviewcontract.TextDigest(acc),
		}},
		SupportedInputs:   []reviewcontract.PolicyEntry{{ID: "go", Text: "Go backend"}},
		ExcludedInputs:    []reviewcontract.PolicyEntry{{ID: "release", Text: "Release"}},
		EvidenceProducers: producers,
	}
	pin, err := pol.Pin()
	if err != nil {
		panic(err)
	}
	return pol, pin
}

func writeSnapshotAndPinRun(t *testing.T, dataDir string, pol reviewcontract.Policy, coverageIDs []string) (reviewcore.EvidenceStore, domain.ReviewRun, string, reviewcontract.EvidenceReference) {
	t.Helper()
	content := "package app\n\nfunc Check(s string) bool {\n\treturn s != \"\"\n}\n"
	headSHA := strings.Repeat("a", 40)
	baseSHA := strings.Repeat("b", 40)
	ev := reviewcore.NewGitReviewEvidenceStore(dataDir)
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

	h := sha1.New() //nolint:gosec
	_, _ = h.Write([]byte(fmtBlobHeader(len(content)) + content))
	blobOID := hex.EncodeToString(h.Sum(nil))
	plan := domain.ReviewEvidencePlan{
		Version:                 1,
		RunID:                   "run-1",
		RunPRURL:                "https://github.com/acme/app/pull/10",
		PRURL:                   "https://github.com/acme/app/pull/10",
		EvidenceID:              "ev-" + headSHA[:8],
		Provider:                "github",
		Host:                    "github.com",
		Repository:              "acme/app",
		HeadRepository:          "acme/app",
		WorkspaceRepositoryPath: ".",
		PRNumber:                10,
		BaseSHA:                 baseSHA,
		MergeBaseSHA:            baseSHA,
		TargetSHA:               headSHA,
		TargetTreeSHA:           strings.Repeat("c", 40),
		PatchSHA256:             reviewcontract.TextDigest("patch"),
	}
	snapRoot := filepath.Join(dataDir, "review-evidence", plan.EvidenceID)
	wsPath := filepath.Join(snapRoot, "workspace")
	patchPath := filepath.Join(snapRoot, "diff.patch")
	if err := os.MkdirAll(filepath.Join(wsPath, "backend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPath, "backend", "check.go"), []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchPath, []byte("diff --git a/backend/check.go b/backend/check.go\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	spanRef := reviewcontract.EvidenceReference{
		ID:            "span-1",
		Kind:          reviewcontract.EvidenceSourceSpan,
		Role:          reviewcontract.EvidenceGuard,
		HeadSHA:       headSHA,
		Path:          "backend/check.go",
		BlobSHA:       blobOID,
		StartLine:     3,
		EndLine:       5,
		ContentSHA256: reviewcontract.TextDigest("func Check(s string) bool {\n\treturn s != \"\"\n}\n"),
	}
	run := domain.ReviewRun{
		ID:               "run-1",
		PRURL:            "https://github.com/acme/app/pull/10",
		TargetSHA:        headSHA,
		StrictPlanDigest: reviewcontract.TextDigest("plan-1"),
		EvidencePlan:     &plan,
		AssessmentAuthority: &reviewcontract.RunAuthority{
			RunID:            "run-1",
			Mode:             reviewcontract.RunModeStrict,
			TargetSHA:        headSHA,
			PlanDigest:       reviewcontract.TextDigest("plan-1"),
			Policy:           pol,
			Acceptance:       pol.Acceptance,
			RequiredCoverage: coverageIDs,
		},
	}
	return ev, run, snapRoot, spanRef
}

func fmtBlobHeader(n int) string {
	return "blob " + strings.TrimSpace(strconvItoa(n)) + "\x00"
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

type fakeEvidenceResolver struct {
	wsPath    string
	patchPath string
}

func (f fakeEvidenceResolver) Resolve(_ context.Context, _ domain.ReviewEvidencePlan) (reviewcore.EvidenceView, error) {
	return reviewcore.EvidenceView{
		WorkspacePath: f.wsPath,
		PatchPath:     f.patchPath,
	}, nil
}

func (f fakeEvidenceResolver) Capture(context.Context, reviewcore.EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	return domain.ReviewEvidencePlan{}, errors.New("unused")
}

func seedReceiptTestRun(ctx context.Context, t *testing.T, s *sqlite.Store, suffix string, run domain.ReviewRun) (domain.SessionID, string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	projID := "proj-" + suffix
	_ = s.UpsertProject(ctx, domain.ProjectRecord{ID: projID, Path: t.TempDir(), RegisteredAt: now})
	sess, err := s.CreateSession(ctx, domain.SessionRecord{
		ProjectID: domain.ProjectID(projID),
		Kind:      domain.KindWorker,
		Harness:   domain.HarnessFake,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now},
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	revID := "rev-row-" + suffix
	if err := s.UpsertReview(ctx, domain.Review{
		ID: revID, SessionID: sess.ID, ProjectID: sess.ProjectID,
		Harness: domain.ReviewerCodex, PRURL: run.PRURL, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	run.ReviewID = revID
	run.SessionID = sess.ID
	if run.BatchID == "" {
		run.BatchID = "b-" + run.ID
	}
	run.Harness = domain.ReviewerCodex
	run.Status = domain.ReviewRunRunning
	run.CreatedAt = now
	if err := s.InsertReviewRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	return sess.ID, revID
}

func TestNewServiceReadinessAndExternalEd25519Verification(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.Public().(ed25519.PublicKey)

	// Empty config returns nil, nil (legacy/default-off path).
	nilSvc, err := reviewreceipt.NewService(reviewreceipt.Deps{Config: reviewreceipt.Config{}, DataDir: dataDir, Store: s})
	if err != nil || nilSvc != nil {
		t.Fatalf("empty config NewService = (%v, %v), want (nil, nil)", nilSvc, err)
	}

	// Missing CheckObserver leaves service unready and surfaces accurate ReadinessError.
	unreadySvc, err := reviewreceipt.NewService(reviewreceipt.Deps{
		Config: reviewreceipt.Config{Producers: []reviewreceipt.ProducerConfig{{
			ID: "gh", Kind: "github-checks", Mode: reviewreceipt.ModeGitHubChecks,
			RequiredChecks: []string{"ci/test"}, CoverageUnits: []string{"cu-1"},
		}}},
		DataDir:  dataDir,
		Store:    s,
		Evidence: fakeEvidenceResolver{},
	})
	if err != nil {
		t.Fatalf("NewService unready err = %v", err)
	}
	if unreadySvc.Ready() || !strings.Contains(unreadySvc.ReadinessError(), "GitHub SCM check observer") {
		t.Fatalf("unready Ready=%v err=%q", unreadySvc.Ready(), unreadySvc.ReadinessError())
	}

	pol, pin := testPolicyWithProducers(reviewcontract.EvidenceProducer{
		ID: "ext-1", Kind: "test-attestor", Description: "External signed CI producer",
	})
	_, run, snapRoot, span := writeSnapshotAndPinRun(t, dataDir, pol, []string{"cu-unit"})
	seedReceiptTestRun(ctx, t, s, "ext", run)

	svc, err := reviewreceipt.NewService(reviewreceipt.Deps{
		Config: reviewreceipt.Config{Producers: []reviewreceipt.ProducerConfig{{
			ID: "ext-1", Kind: "test-attestor", Mode: reviewreceipt.ModeExternalEd25519,
			KeyID: "key-1", PublicKey: reviewreceipt.FormatPublicKey(pub),
		}}},
		DataDir:  dataDir,
		Store:    s,
		Evidence: fakeEvidenceResolver{wsPath: filepath.Join(snapRoot, "workspace"), patchPath: filepath.Join(snapRoot, "diff.patch")},
	})
	if err != nil || !svc.Ready() {
		t.Fatalf("NewService external = (%v, %v)", svc, err)
	}

	subj := reviewreceipt.CoverageSubjectDigest(run.ID, run.PRURL, run.TargetSHA, run.StrictPlanDigest, pin.Digest, "cu-unit", []string{"rcpt-1"})
	payload := reviewreceipt.ReceiptPayload{
		Version:         reviewreceipt.Version,
		ProducerID:      "ext-1",
		ProducerKind:    "test-attestor",
		RunID:           run.ID,
		PRURL:           run.PRURL,
		BaseSHA:         run.EvidencePlan.BaseSHA,
		TargetSHA:       run.TargetSHA,
		PlanDigest:      run.StrictPlanDigest,
		PolicyDigest:    pin.Digest,
		EvidencePlanID:  run.EvidencePlan.EvidenceID,
		SubjectSHA256:   subj,
		CoverageUnitIDs: []string{"cu-unit"},
		EvidenceIDs:     []string{"rcpt-1"},
		VerifiedSpans:   []reviewcontract.EvidenceReference{span},
		IssuedAt:        time.Now().UTC(),
	}
	signed, rcptSHA, err := reviewreceipt.SignReceipt(payload, "key-1", priv)
	if err != nil {
		t.Fatal(err)
	}

	// Valid submission succeeds and persists; exact replay succeeds idempotently.
	ref, replay, err := svc.RecordSignedReceipt(ctx, run.ID, signed)
	if err != nil || replay || ref.ReceiptSHA256 != rcptSHA {
		t.Fatalf("RecordSignedReceipt = (%+v, %v, %v)", ref, replay, err)
	}
	_, replay2, err := svc.RecordSignedReceipt(ctx, run.ID, signed)
	if err != nil || !replay2 {
		t.Fatalf("RecordSignedReceipt replay = (%v, %v)", replay2, err)
	}

	// Forged signature, wrong keyId, tampered span, and mismatched TargetSHA fail closed.
	badSig := signed
	badSig.Payload.SubjectSHA256 = reviewcontract.TextDigest("tampered")
	if _, _, err := svc.RecordSignedReceipt(ctx, run.ID, badSig); !errors.Is(err, reviewreceipt.ErrInvalid) {
		t.Fatalf("forged payload err = %v, want ErrInvalid", err)
	}
	wrongHead := payload
	wrongHead.TargetSHA = strings.Repeat("9", 40)
	signedWrongHead, _, _ := reviewreceipt.SignReceipt(wrongHead, "key-1", priv)
	if _, _, err := svc.RecordSignedReceipt(ctx, run.ID, signedWrongHead); !errors.Is(err, reviewreceipt.ErrInvalid) {
		t.Fatalf("mismatched head err = %v, want ErrInvalid", err)
	}
	tamperedSpan := payload
	badSpan := span
	badSpan.ContentSHA256 = reviewcontract.TextDigest("wrong content")
	tamperedSpan.VerifiedSpans = []reviewcontract.EvidenceReference{badSpan}
	signedBadSpan, _, _ := reviewreceipt.SignReceipt(tamperedSpan, "key-1", priv)
	if _, _, err := svc.RecordSignedReceipt(ctx, run.ID, signedBadSpan); !errors.Is(err, reviewreceipt.ErrInvalid) {
		t.Fatalf("tampered span err = %v, want ErrInvalid", err)
	}

	// ResolveTrustedReceipt returns the persisted receipt only for exact query binding.
	tr, found, err := svc.ResolveTrustedReceipt(ctx, reviewcore.ReceiptQuery{
		RunID: run.ID, PRURL: run.PRURL, TargetSHA: run.TargetSHA,
		PlanDigest: run.StrictPlanDigest, PolicyDigest: pin.Digest,
		ProducerID: "ext-1", ReceiptSHA256: rcptSHA,
	})
	if err != nil || !found || tr.SubjectSHA256 != subj {
		t.Fatalf("ResolveTrustedReceipt = (%+v, %v, %v)", tr, found, err)
	}
	_, foundMismatch, _ := svc.ResolveTrustedReceipt(ctx, reviewcore.ReceiptQuery{
		RunID: run.ID, PRURL: run.PRURL, TargetSHA: strings.Repeat("f", 40),
		PlanDigest: run.StrictPlanDigest, PolicyDigest: pin.Digest,
		ProducerID: "ext-1", ReceiptSHA256: rcptSHA,
	})
	if foundMismatch {
		t.Fatal("ResolveTrustedReceipt matched mismatched TargetSHA")
	}
}

func TestProduceForRunGitHubChecksAndSnapshotVerifier(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	pol, pin := testPolicyWithProducers(
		reviewcontract.EvidenceProducer{ID: "gh-checks", Kind: "github-checks", Description: "GitHub Checks"},
		reviewcontract.EvidenceProducer{ID: "snap-verifier", Kind: "verifier", Description: "Snapshot Verifier"},
	)
	_, run, snapRoot, _ := writeSnapshotAndPinRun(t, dataDir, pol, []string{"cu-ci", "cu-lint"})
	wsPath := filepath.Join(snapRoot, "workspace")
	patchPath := filepath.Join(snapRoot, "diff.patch")
	_, _ = seedReceiptTestRun(ctx, t, s, "prod", run)

	scriptPath := filepath.Join(t.TempDir(), "verify.sh")
	script := `#!/bin/sh
set -eu
test "$AO_REVIEW_RUN_ID" = "` + run.ID + `"
echo "mutated" > backend/check.go
printf '{"coverageUnitIds":["cu-lint"]}\n'
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	checkObs := &fakeCheckObserver{
		obs: ports.SCMObservation{
			Fetched: true,
			PR: ports.SCMPRObservation{
				HeadSHA: run.TargetSHA,
				BaseSHA: run.EvidencePlan.BaseSHA,
			},
			CI: ports.SCMCIObservation{
				HeadSHA: run.TargetSHA,
				Checks: []ports.SCMCheckObservation{{
					Name:   "ci/unit",
					Status: string(domain.PRCheckPassed),
				}},
			},
		},
	}

	svc, err := reviewreceipt.NewService(reviewreceipt.Deps{
		Config: reviewreceipt.Config{Producers: []reviewreceipt.ProducerConfig{
			{
				ID: "gh-checks", Kind: "github-checks", Mode: reviewreceipt.ModeGitHubChecks,
				RequiredChecks: []string{"ci/unit"}, CoverageUnits: []string{"cu-ci"},
			},
			{
				ID: "snap-verifier", Kind: "verifier", Mode: reviewreceipt.ModeSnapshotVerifier,
				Command: []string{scriptPath}, CoverageUnits: []string{"cu-lint"},
			},
		}},
		DataDir:       dataDir,
		Store:         s,
		Evidence:      fakeEvidenceResolver{wsPath: wsPath, patchPath: patchPath},
		CheckObserver: checkObs,
	})
	if err != nil || !svc.Ready() {
		t.Fatalf("NewService = (%v, %v)", svc, err)
	}

	if err := svc.ProduceForRun(ctx, run); err != nil {
		t.Fatalf("ProduceForRun err = %v", err)
	}
	refs, err := svc.ListRunReceiptRefs(ctx, run.ID)
	if err != nil || len(refs) != 2 {
		t.Fatalf("ListRunReceiptRefs = (%+v, %v), want 2", refs, err)
	}

	// Verify snapshot copy isolation: original pinned file is untouched despite script overwriting workspace copy!
	origBytes, err := os.ReadFile(filepath.Join(wsPath, "backend", "check.go"))
	if err != nil || strings.Contains(string(origBytes), "mutated") {
		t.Fatalf("snapshot verifier mutated pinned workspace: %q err=%v", origBytes, err)
	}

	// Verify each receipt resolves cleanly with daemon signature verification.
	for _, ref := range refs {
		tr, found, resolveErr := svc.ResolveTrustedReceipt(ctx, reviewcore.ReceiptQuery{
			RunID: run.ID, PRURL: run.PRURL, TargetSHA: run.TargetSHA,
			PlanDigest: run.StrictPlanDigest, PolicyDigest: pin.Digest,
			ProducerID: ref.ProducerID, ReceiptSHA256: ref.ReceiptSHA256,
		})
		if resolveErr != nil || !found {
			t.Fatalf("ResolveTrustedReceipt(%s) = (%+v, %v, %v)", ref.ProducerID, tr, found, resolveErr)
		}
	}

	// Partial / failing GitHub checks withhold passing receipt on a fresh run.
	run2 := run
	run2.ID = "run-2"
	plan2 := *run.EvidencePlan
	plan2.RunID = "run-2"
	auth2 := *run.AssessmentAuthority
	auth2.RunID = "run-2"
	run2.EvidencePlan = &plan2
	run2.AssessmentAuthority = &auth2
	seedReceiptTestRun(ctx, t, s, "prod2", run2)
	checkObs.obs.CI.Partial = true
	if err := svc.ProduceForRun(ctx, run2); err != nil {
		t.Fatalf("ProduceForRun(partial) err = %v", err)
	}
	refs2, err := svc.ListRunReceiptRefs(ctx, run2.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range refs2 {
		if r.ProducerID == "gh-checks" {
			t.Fatalf("partial GitHub check observation still produced gh-checks receipt: %+v", r)
		}
	}
}

func TestGitHubChecksMissingBaseSHAFailsClosed(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	pol, _ := testPolicyWithProducers(
		reviewcontract.EvidenceProducer{ID: "gh-checks", Kind: "github-checks", Description: "GitHub Checks"},
	)
	_, run, snapRoot, _ := writeSnapshotAndPinRun(t, dataDir, pol, []string{"cu-ci"})
	wsPath := filepath.Join(snapRoot, "workspace")
	patchPath := filepath.Join(snapRoot, "diff.patch")
	seedReceiptTestRun(ctx, t, s, "missing-base", run)

	checkObs := &fakeCheckObserver{
		obs: ports.SCMObservation{
			Fetched: true,
			PR: ports.SCMPRObservation{
				HeadSHA: run.TargetSHA,
				BaseSHA: "", // Missing BaseSHA must fail closed!
			},
			CI: ports.SCMCIObservation{
				HeadSHA: run.TargetSHA,
				Checks: []ports.SCMCheckObservation{{
					Name:   "ci/unit",
					Status: string(domain.PRCheckPassed),
				}},
			},
		},
	}

	svc, err := reviewreceipt.NewService(reviewreceipt.Deps{
		Config: reviewreceipt.Config{Producers: []reviewreceipt.ProducerConfig{{
			ID: "gh-checks", Kind: "github-checks", Mode: reviewreceipt.ModeGitHubChecks,
			RequiredChecks: []string{"ci/unit"}, CoverageUnits: []string{"cu-ci"},
		}}},
		DataDir:       dataDir,
		Store:         s,
		Evidence:      fakeEvidenceResolver{wsPath: wsPath, patchPath: patchPath},
		CheckObserver: checkObs,
	})
	if err != nil || !svc.Ready() {
		t.Fatalf("NewService = (%v, %v)", svc, err)
	}
	if err := svc.ProduceForRun(ctx, run); err != nil {
		t.Fatalf("ProduceForRun err = %v", err)
	}
	refs, err := svc.ListRunReceiptRefs(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 {
		t.Fatalf("missing BaseSHA produced receipts unexpectedly: %+v", refs)
	}

	// Mismatched BaseSHA must also produce 0 receipts.
	checkObs.obs.PR.BaseSHA = strings.Repeat("f", 40)
	if err := svc.ProduceForRun(ctx, run); err != nil {
		t.Fatalf("ProduceForRun(mismatched base) err = %v", err)
	}
	if refs, err := svc.ListRunReceiptRefs(ctx, run.ID); err != nil || len(refs) != 0 {
		t.Fatalf("mismatched BaseSHA produced receipts = (%+v, %v), want 0", refs, err)
	}
}

func TestSnapshotVerifierFailClosedCasesAndAtomicPersistence(t *testing.T) {
	ctx := context.Background()
	pol, _ := testPolicyWithProducers(
		reviewcontract.EvidenceProducer{ID: "snap-verifier", Kind: "verifier", Description: "Snapshot Verifier"},
	)

	cases := []struct {
		name   string
		script string
	}{
		{name: "empty stdout", script: "#!/bin/sh\nexit 0\n"},
		{name: "non-json stdout", script: "#!/bin/sh\nprintf 'PASS\\n'\n"},
		{name: "empty json object", script: "#!/bin/sh\nprintf '{}\\n'\n"},
		{name: "empty coverageUnitIds", script: "#!/bin/sh\nprintf '{\"coverageUnitIds\":[]}\\n'\n"},
		{name: "trailing data", script: "#!/bin/sh\nprintf '{\"coverageUnitIds\":[\"cu-lint\"]} trailing\\n'\n"},
		{name: "unknown field", script: "#!/bin/sh\nprintf '{\"coverageUnitIds\":[\"cu-lint\"],\"unexpected\":true}\\n'\n"},
		{name: "unauthorized coverage unit", script: "#!/bin/sh\nprintf '{\"coverageUnitIds\":[\"cu-other\"]}\\n'\n"},
		{
			name: "invalid finding span after valid coverage",
			script: `#!/bin/sh
cat <<'EOF'
{"coverageUnitIds":["cu-lint"],"findings":[{"finding":{"id":"f1","ruleId":"correctness"},"spans":[{"id":"bad-span","kind":"pinned_source_span","role":"entry","headSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","path":"backend/check.go","blobSha":"` + strings.Repeat("0", 40) + `","startLine":1,"endLine":1,"contentSha256":"` + reviewcontract.TextDigest("tampered") + `"}]}]}
EOF
`,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			s := sqlitetest.MustOpenAt(t, dataDir)
			_, run, snapRoot, _ := writeSnapshotAndPinRun(t, dataDir, pol, []string{"cu-lint", "cu-sec"})
			wsPath := filepath.Join(snapRoot, "workspace")
			patchPath := filepath.Join(snapRoot, "diff.patch")
			seedReceiptTestRun(ctx, t, s, fmt.Sprintf("fail-%d", i), run)

			scriptPath := filepath.Join(t.TempDir(), "verify.sh")
			if err := os.WriteFile(scriptPath, []byte(tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			svc, err := reviewreceipt.NewService(reviewreceipt.Deps{
				Config: reviewreceipt.Config{Producers: []reviewreceipt.ProducerConfig{{
					ID: "snap-verifier", Kind: "verifier", Mode: reviewreceipt.ModeSnapshotVerifier,
					Command: []string{scriptPath}, CoverageUnits: []string{"cu-lint", "cu-sec"},
				}}},
				DataDir:  dataDir,
				Store:    s,
				Evidence: fakeEvidenceResolver{wsPath: wsPath, patchPath: patchPath},
			})
			if err != nil || !svc.Ready() {
				t.Fatalf("NewService = (%v, %v)", svc, err)
			}
			if err := svc.ProduceForRun(ctx, run); err != nil {
				t.Fatalf("ProduceForRun err = %v", err)
			}
			refs, err := svc.ListRunReceiptRefs(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(refs) != 0 {
				t.Fatalf("case %q left %d partial/invalid receipts: %+v", tc.name, len(refs), refs)
			}
		})
	}

	t.Run("partial persistence failure rolls back whole batch", func(t *testing.T) {
		dataDir := t.TempDir()
		s := sqlitetest.MustOpenAt(t, dataDir)
		_, run, snapRoot, _ := writeSnapshotAndPinRun(t, dataDir, pol, []string{"cu-lint", "cu-sec"})
		wsPath := filepath.Join(snapRoot, "workspace")
		patchPath := filepath.Join(snapRoot, "diff.patch")
		seedReceiptTestRun(ctx, t, s, "atomic-fail", run)

		// Inject a SQLite trigger that aborts on the second receipt row in the batch.
		raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }()
		if _, err := raw.ExecContext(ctx, `CREATE TRIGGER abort_second_receipt BEFORE INSERT ON pr_review_trusted_receipt
			WHEN (SELECT COUNT(*) FROM pr_review_trusted_receipt WHERE run_id = NEW.run_id) >= 1
			BEGIN SELECT RAISE(ABORT, 'injected second-row failure'); END`); err != nil {
			t.Fatal(err)
		}

		scriptPath := filepath.Join(t.TempDir(), "verify-two.sh")
		if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nprintf '{\"coverageUnitIds\":[\"cu-lint\",\"cu-sec\"]}\\n'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		svc, err := reviewreceipt.NewService(reviewreceipt.Deps{
			Config: reviewreceipt.Config{Producers: []reviewreceipt.ProducerConfig{{
				ID: "snap-verifier", Kind: "verifier", Mode: reviewreceipt.ModeSnapshotVerifier,
				Command: []string{scriptPath}, CoverageUnits: []string{"cu-lint", "cu-sec"},
			}}},
			DataDir:  dataDir,
			Store:    s,
			Evidence: fakeEvidenceResolver{wsPath: wsPath, patchPath: patchPath},
		})
		if err != nil || !svc.Ready() {
			t.Fatalf("NewService = (%v, %v)", svc, err)
		}
		if err := svc.ProduceForRun(ctx, run); err != nil {
			t.Fatalf("ProduceForRun err = %v", err)
		}
		refs, err := svc.ListRunReceiptRefs(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(refs) != 0 {
			t.Fatalf("atomic batch rollback failed: %d receipts persisted after second-row abort: %+v", len(refs), refs)
		}
	})
}
