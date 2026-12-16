package review

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestVerifyPinnedSpanRejectsOversizedSourceFile(t *testing.T) {
	root := t.TempDir()
	content := make([]byte, maxQualificationSourceFileBytes+1)
	if err := os.WriteFile(filepath.Join(root, "large.go"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	ref := reviewcontract.EvidenceReference{
		ID: "large", Kind: reviewcontract.EvidenceSourceSpan, HeadSHA: strings.Repeat("a", 40),
		Path: "large.go", BlobSHA: strings.Repeat("b", 40), StartLine: 1, EndLine: 1,
		ContentSHA256: reviewcontract.TextDigest(string(content)),
	}
	if verifyPinnedSpan(root, ref.HeadSHA, ref) {
		t.Fatal("oversized source file was read and qualified")
	}
}

func TestQualifyCoverageRequiresEveryEvidenceReference(t *testing.T) {
	in := FullQualificationInput{}
	unit := reviewcontract.CoverageUnit{
		ID: "acceptance:AC-1", Status: reviewcontract.CoverageChecked,
		EvidenceIDs: []string{"receipt-one", "receipt-two"},
	}
	digest := coverageSubjectDigest(in, unit)
	refs := map[string]reviewcontract.EvidenceReference{
		"receipt-one": {ID: "receipt-one", SubjectSHA256: digest},
		"receipt-two": {ID: "receipt-two", SubjectSHA256: digest},
	}
	receipt := func() TrustedReceipt {
		return TrustedReceipt{SubjectSHA256: digest, CoverageUnitIDs: []string{unit.ID}}
	}
	receipts := map[string]TrustedReceipt{"receipt-one": receipt(), "receipt-two": receipt()}
	verified := map[string]bool{"receipt-one": true, "receipt-two": true}
	in.Assessment.Coverage = []reviewcontract.CoverageUnit{unit}

	if got := qualifyCoverage(in, refs, verified, receipts); !reflect.DeepEqual(got, []string{unit.ID}) {
		t.Fatalf("fully attested coverage = %v, want %q", got, unit.ID)
	}
	verified["receipt-two"] = false
	if got := qualifyCoverage(in, refs, verified, receipts); len(got) != 0 {
		t.Fatalf("partially attested coverage was qualified: %v", got)
	}
}

func TestImpactScopeUnavailableHoldRecordsOutOfScopeEvidence(t *testing.T) {
	baselineSHA, targetSHA := strings.Repeat("b", 40), strings.Repeat("a", 40)
	in := FullQualificationInput{
		Run: domain.ReviewRun{TargetSHA: targetSHA, ReviewPlan: &domain.ReviewPlan{
			Mode: domain.ReviewPlanModeIncremental, TargetSHA: targetSHA,
			Impact: &domain.ReviewImpactPlan{BaselineSHA: baselineSHA, SelectedPaths: []string{"pkg/selected.go"}},
		}},
	}
	in.Assessment.Evidence = []reviewcontract.EvidenceReference{{
		Kind: reviewcontract.EvidenceSourceSpan, Path: "pkg/outside.go", HeadSHA: targetSHA,
	}}
	if got := impactScopeHoldReasons(in, "impact_scope_unavailable"); !reflect.DeepEqual(got, []string{"impact_scope_unavailable", "impact_scope_violation"}) {
		t.Fatalf("out-of-scope hold reasons = %v", got)
	}
	in.Assessment.Evidence[0].Path, in.Assessment.Evidence[0].HeadSHA = "pkg/selected.go", baselineSHA
	if got := impactScopeHoldReasons(in, "impact_scope_unavailable"); !reflect.DeepEqual(got, []string{"impact_scope_unavailable"}) {
		t.Fatalf("allowed baseline hold reasons = %v", got)
	}
}

func TestPathTargetsGitlinkMatchesRootAndNestedPaths(t *testing.T) {
	links := []domain.ReviewEvidenceGitlink{{Path: "private/ao-cloud", Mode: "160000", ObjectType: "commit", ContentCaptured: false}}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"private/ao-cloud", true},
		{"./private/ao-cloud", true},
		{"private/ao-cloud/sub/file.go", true},
		{"private/ao-cloud-other/file.go", false},
		{"src/main.go", false},
	} {
		if got := pathTargetsGitlink(tc.path, links); got != tc.want {
			t.Fatalf("pathTargetsGitlink(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
