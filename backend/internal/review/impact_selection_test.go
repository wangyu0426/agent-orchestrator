package review

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

func TestSelectImpactScopeIncludesDeltaReachContractsTestsAndFindingHistory(t *testing.T) {
	baselineRoot := t.TempDir()
	currentRoot := t.TempDir()
	writeImpactFixture(t, baselineRoot, map[string]string{
		"pkg/helper.go":             "package pkg\nfunc Adjust(value int) int { return value + 1 }\n",
		"pkg/clamp.go":              "package pkg\nfunc Clamp(value int) int { return value }\n",
		"pkg/types.go":              "package pkg\ntype Request struct { Value int }\n",
		"pkg/consumer.go":           "package pkg\nfunc Consume(request Request) int { return request.Value }\n",
		"pkg/service_test.go":       "package pkg\nfunc TestAdjust() { _ = Adjust(1) }\n",
		"pkg/testdata/request.json": `{"subject":"Request"}`,
		"pkg/unrelated.go":          "package pkg\nfunc Unrelated() int { return 7 }\n",
	})
	writeImpactFixture(t, currentRoot, map[string]string{
		"pkg/helper.go":             "package pkg\nfunc Adjust(value int) int { return Clamp(value + 2) }\n",
		"pkg/clamp.go":              "package pkg\nfunc Clamp(value int) int { return value }\n",
		"pkg/types.go":              "package pkg\ntype Request struct { Value int; Name string }\n",
		"pkg/consumer.go":           "package pkg\nfunc Consume(request Request) int { return request.Value }\n",
		"pkg/service_test.go":       "package pkg\nfunc TestAdjust() { _ = Adjust(1) }\n",
		"pkg/testdata/request.json": `{"subject":"Request"}`,
		"pkg/unrelated.go":          "package pkg\nfunc Unrelated() int { return 7 }\n",
	})
	current := plannedRun("current-run", "head-2", "base", "merge-base", "policy-1")
	baseline := plannedRun("baseline-run", "head-1", "base", "merge-base", "policy-1")
	ledger := impactLedger(
		impactFinding("F-open", reviewledger.StateOpen, "pkg/helper.go"),
		impactFinding("F-held", reviewledger.StateHeld, "pkg/clamp.go"),
		impactFinding("F-resolved-relevant", reviewledger.StateResolved, "pkg/consumer.go"),
		impactFinding("F-resolved-unrelated", reviewledger.StateResolved, "pkg/unrelated.go"),
	)
	selection, reason := selectImpactScope(treeOf(t, currentRoot), treeOf(t, baselineRoot), []string{"pkg/helper.go", "pkg/types.go"}, ledger)
	if reason != "" {
		t.Fatalf("selection fallback = %q", reason)
	}
	for _, path := range []string{"pkg/helper.go", "pkg/types.go", "pkg/clamp.go", "pkg/consumer.go", "pkg/service_test.go", "pkg/testdata/request.json"} {
		if !slices.Contains(selection.selectedPaths, path) {
			t.Fatalf("selected paths omitted %q: %#v", path, selection.selectedPaths)
		}
	}
	if slices.Contains(selection.selectedPaths, "pkg/unrelated.go") {
		t.Fatalf("unrelated file was selected: %#v", selection.selectedPaths)
	}
	if !slices.Contains(selection.contractPaths, "pkg/consumer.go") || !slices.Contains(selection.invariantPaths, "pkg/service_test.go") {
		t.Fatalf("contract or invariant paths missing: contract=%#v invariant=%#v", selection.contractPaths, selection.invariantPaths)
	}
	if !slices.Equal(selection.activeIDs, []string{"F-held", "F-open"}) || !slices.Equal(selection.resolvedIDs, []string{"F-resolved-relevant"}) {
		t.Fatalf("finding history selection active=%#v resolved=%#v", selection.activeIDs, selection.resolvedIDs)
	}

	plan, reason := sealImpactPlan(selection, current, baseline, *current.EvidencePlan, *baseline.EvidencePlan,
		treeOf(t, currentRoot), treeOf(t, baselineRoot), []byte("bounded delta"))
	if reason != "" || !domain.ValidReviewImpactPlan(plan) {
		t.Fatalf("sealed plan valid=%v fallback=%q: %+v", domain.ValidReviewImpactPlan(plan), reason, plan)
	}
	repeated, reason := sealImpactPlan(selection, current, baseline, *current.EvidencePlan, *baseline.EvidencePlan,
		treeOf(t, currentRoot), treeOf(t, baselineRoot), []byte("bounded delta"))
	if reason != "" || !reflect.DeepEqual(repeated, plan) {
		t.Fatalf("impact plan was not deterministic: first=%+v repeated=%+v fallback=%q", plan, repeated, reason)
	}
}

func TestSelectImpactScopeFallsBackForStaleCrossCuttingUnknownAndOverflowInputs(t *testing.T) {
	baselineRoot := t.TempDir()
	currentRoot := t.TempDir()
	baseFiles := map[string]string{
		"pkg/change.go": "package pkg\nfunc Changed() int { return 1 }\n",
	}
	currentFiles := map[string]string{
		"pkg/change.go": "package pkg\nfunc Changed() int { return 2 }\n",
	}
	writeImpactFixture(t, baselineRoot, baseFiles)
	writeImpactFixture(t, currentRoot, currentFiles)
	for _, tt := range []struct {
		name  string
		paths []string
		base  map[string]string
		head  map[string]string
		want  string
	}{
		{name: "stale mapping", paths: []string{"pkg/missing.go"}, base: baseFiles, head: currentFiles, want: "impact_mapping_stale"},
		{name: "cross cutting", paths: []string{"go.mod"}, base: map[string]string{"go.mod": "module fixture\n"}, head: map[string]string{"go.mod": "module fixture\n"}, want: "cross_cutting_change"},
		{name: "root cross cutting package", paths: []string{"auth/login.go"}, base: map[string]string{"auth/login.go": "package auth\nfunc Login() {}\n"}, head: map[string]string{"auth/login.go": "package auth\nfunc Login() { panic(\"changed\") }\n"}, want: "cross_cutting_change"},
		{name: "unsupported reach", paths: []string{"README.txt"}, base: map[string]string{"README.txt": "before\n"}, head: map[string]string{"README.txt": "after\n"}, want: "impact_reach_unknown"},
		{name: "application config is not a fixture", paths: []string{"config/default.yaml"}, base: map[string]string{"config/default.yaml": "before: true\n"}, head: map[string]string{"config/default.yaml": "before: false\n"}, want: "impact_reach_unknown"},
		{name: "changed fixture has unknown consumers", paths: []string{"pkg/testdata/request.json"}, base: map[string]string{"pkg/testdata/request.json": `{"subject":"Old"}`}, head: map[string]string{"pkg/testdata/request.json": `{"subject":"New"}`}, want: "fixture_consumer_reach_unknown"},
		{name: "delta overflow", paths: manyImpactPaths(maxImpactChangedPaths + 1), base: map[string]string{}, head: map[string]string{}, want: "impact_delta_overflow"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			baseRoot, headRoot := t.TempDir(), t.TempDir()
			writeImpactFixture(t, baseRoot, tt.base)
			writeImpactFixture(t, headRoot, tt.head)
			_, got := selectImpactScope(treeOf(t, headRoot), treeOf(t, baseRoot), tt.paths, reviewledger.Ledger{})
			if got != tt.want {
				t.Fatalf("fallback = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSelectImpactScopeFallsBackWhenReachOverflowsOrObligationCannotBeMapped(t *testing.T) {
	baselineRoot, currentRoot := t.TempDir(), t.TempDir()
	baseFiles := map[string]string{"pkg/change.go": "package pkg\nfunc Changed() int { return 1 }\n"}
	headFiles := map[string]string{"pkg/change.go": "package pkg\nfunc Changed() int { return 2 }\n"}
	for index := 0; index < maxImpactSelected; index++ {
		name := fmt.Sprintf("pkg/caller_%02d.go", index)
		baseFiles[name] = "package pkg\nfunc Caller" + fmt.Sprint(index) + "() int { return Changed() }\n"
		headFiles[name] = baseFiles[name]
	}
	writeImpactFixture(t, baselineRoot, baseFiles)
	writeImpactFixture(t, currentRoot, headFiles)
	if _, reason := selectImpactScope(treeOf(t, currentRoot), treeOf(t, baselineRoot),
		[]string{"pkg/change.go"}, reviewledger.Ledger{}); reason != "impact_scope_overflow" {
		t.Fatalf("reach overflow fallback = %q", reason)
	}
	ledger := impactLedger(impactFinding("F-unknown", reviewledger.StateOpen, ""))
	if _, reason := selectImpactScope(treeOf(t, currentRoot), treeOf(t, baselineRoot),
		[]string{"pkg/change.go"}, ledger); reason != "active_finding_scope_unknown" {
		t.Fatalf("unmapped obligation fallback = %q", reason)
	}
	ledger = impactLedger(impactFinding("F-resolved-stale", reviewledger.StateResolved, "pkg/removed.go"))
	if _, reason := selectImpactScope(treeOf(t, currentRoot), treeOf(t, baselineRoot),
		[]string{"pkg/change.go"}, ledger); reason != "resolved_finding_mapping_unknown" {
		t.Fatalf("unmapped resolved finding fallback = %q", reason)
	}
}

func TestImpactPlanRejectsTamperingAndPatchOverflow(t *testing.T) {
	current := plannedRun("current-run", "head-2", "base", "merge-base", "policy-1")
	baseline := plannedRun("baseline-run", "head-1", "base", "merge-base", "policy-1")
	selection := impactSelection{
		changedPaths: []string{"pkg/change.go"}, changedSymbols: []string{"Changed"}, selectedPaths: []string{"pkg/change.go"},
	}
	rootA, rootB := t.TempDir(), t.TempDir()
	writeImpactFixture(t, rootA, map[string]string{"pkg/change.go": "package pkg\nfunc Changed() int { return 1 }\n"})
	writeImpactFixture(t, rootB, map[string]string{"pkg/change.go": "package pkg\nfunc Changed() int { return 2 }\n"})
	if _, reason := sealImpactPlan(selection, current, baseline, *current.EvidencePlan, *baseline.EvidencePlan,
		treeOf(t, rootB), treeOf(t, rootA), []byte(strings.Repeat("x", maxImpactPatchSize+1))); reason != "impact_patch_overflow" {
		t.Fatalf("patch overflow fallback = %q", reason)
	}
	plan, reason := sealImpactPlan(selection, current, baseline, *current.EvidencePlan, *baseline.EvidencePlan, treeOf(t, rootB), treeOf(t, rootA), []byte("delta"))
	if reason != "" {
		t.Fatalf("seal plan fallback = %q", reason)
	}
	plan.SelectedPaths = []string{"pkg/elsewhere.go"}
	if domain.ValidReviewImpactPlan(plan) {
		t.Fatal("tampered selected path retained a valid digest")
	}
	plan.ChangedPaths, plan.SelectedPaths = []string{"C:/outside.go"}, []string{"C:/outside.go"}
	plan.Digest, _ = domain.ReviewImpactPlanDigest(plan)
	if domain.ValidReviewImpactPlan(plan) {
		t.Fatal("drive-qualified path passed impact-plan validation")
	}
}

func writeImpactFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func impactLedger(findings ...reviewledger.Finding) reviewledger.Ledger {
	ledger := reviewledger.Ledger{Findings: make(map[string]reviewledger.Finding, len(findings))}
	for _, finding := range findings {
		ledger.Findings[finding.ID] = finding
	}
	return ledger
}

func impactFinding(id string, state reviewledger.FindingState, path string) reviewledger.Finding {
	var evidence string
	if path == "" {
		evidence = "[]"
	} else {
		encoded, _ := json.Marshal([]map[string]string{{"kind": "pinned_source_span", "path": path}})
		evidence = string(encoded)
	}
	return reviewledger.Finding{ID: id, State: state, EvidenceJSON: evidence}
}

func manyImpactPaths(count int) []string {
	paths := make([]string, 0, count)
	for index := 0; index < count; index++ {
		paths = append(paths, fmt.Sprintf("pkg/path_%02d.go", index))
	}
	return paths
}

// treeOf indexes a fixture directory the way production indexes pinned Git blobs.
func treeOf(t *testing.T, root string) *impactTree {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, name)
		content, readErr := os.ReadFile(name)
		files[filepath.ToSlash(rel)] = content
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	tree, reason := parseImpactTree(files)
	if reason != "" {
		t.Fatalf("parse fixture tree: %s", reason)
	}
	return tree
}
