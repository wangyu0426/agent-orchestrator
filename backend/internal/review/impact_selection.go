package review

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

const (
	maxImpactChangedPaths = 32
	maxImpactSelected     = 64
	maxImpactSymbols      = 256
	maxImpactFindings     = 256
	maxImpactTreeFiles    = 20000
	maxImpactTreeBytes    = 64 << 20
	maxImpactSelectedSize = 8 << 20
	maxImpactPatchSize    = 512 << 10
)

type impactTree struct {
	root  string
	files map[string][]byte
	goAST map[string]*ast.File
	pkgs  map[string]string
	decls map[string]map[string]string
	refs  map[string]map[string]struct{}
	calls map[string]map[string]struct{}
}

type impactSelection struct {
	changedPaths   []string
	changedSymbols []string
	impactedPaths  []string
	contractPaths  []string
	testPaths      []string
	invariantPaths []string
	selectedPaths  []string
	activeIDs      []string
	resolvedIDs    []string
}

type impactScopeFile struct {
	Path     string `json:"path"`
	Baseline string `json:"baseline"`
	Target   string `json:"target"`
}

type impactScopeIdentity struct {
	Version            int               `json:"version"`
	Algorithm          string            `json:"algorithm"`
	BaselineEvidenceID string            `json:"baselineEvidenceId"`
	CurrentEvidenceID  string            `json:"currentEvidenceId"`
	BaselineSHA        string            `json:"baselineSha"`
	TargetSHA          string            `json:"targetSha"`
	Paths              []impactScopeFile `json:"paths"`
	DeltaPatchSHA256   string            `json:"deltaPatchSha256"`
}

func readImpactTree(root string) (*impactTree, string) {
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, "impact_tree_unavailable"
	}
	defer func() { _ = rootFS.Close() }()
	tree := &impactTree{
		root: root, files: map[string][]byte{}, goAST: map[string]*ast.File{}, pkgs: map[string]string{},
		decls: map[string]map[string]string{}, refs: map[string]map[string]struct{}{}, calls: map[string]map[string]struct{}{},
	}
	count, totalBytes := 0, int64(0)
	err = filepath.WalkDir(root, func(fullPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		count++
		if count > maxImpactTreeFiles {
			return errImpactTreeOverflow
		}
		rel, err := filepath.Rel(root, fullPath)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !safeImpactPath(rel) {
			return errImpactStaleMapping
		}
		opened, err := rootFS.Open(filepath.FromSlash(rel))
		if err != nil {
			return err
		}
		info, err := opened.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = opened.Close()
			return errImpactStaleMapping
		}
		remaining := maxImpactTreeBytes - totalBytes
		if info.Size() > remaining {
			_ = opened.Close()
			return errImpactTreeOverflow
		}
		content, readErr := io.ReadAll(io.LimitReader(opened, remaining+1))
		closeErr := opened.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if int64(len(content)) > remaining {
			return errImpactTreeOverflow
		}
		totalBytes += int64(len(content))
		tree.files[rel] = content
		if strings.HasSuffix(rel, ".go") {
			parsed, parseErr := parser.ParseFile(token.NewFileSet(), fullPath, content, parser.ParseComments|parser.AllErrors)
			if parseErr != nil || parsed == nil {
				return errImpactStaleMapping
			}
			tree.goAST[rel] = parsed
			tree.pkgs[rel] = parsed.Name.Name
			tree.decls[rel] = goDeclarationDigests(parsed)
			tree.refs[rel], tree.calls[rel] = goReferences(parsed)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errImpactTreeOverflow) {
			return nil, "impact_tree_overflow"
		}
		if errors.Is(err, errImpactStaleMapping) {
			return nil, "impact_mapping_stale"
		}
		return nil, "impact_tree_unavailable"
	}
	return tree, ""
}

var (
	errImpactTreeOverflow = errors.New("impact tree bound exceeded")
	errImpactStaleMapping = errors.New("impact source mapping is stale")
)

// selectImpactScope computes a conservative, deterministic source set from
// pinned target trees. Unsupported or ambiguous reach returns a fallback
// reason instead of a partial plan.
func selectImpactScope(currentRoot, baselineRoot string, changedPaths []string, ledger reviewledger.Ledger,
) (impactSelection, string) {
	if len(changedPaths) == 0 || len(changedPaths) > maxImpactChangedPaths {
		return impactSelection{}, "impact_delta_overflow"
	}
	currentTree, reason := readImpactTree(currentRoot)
	if reason != "" {
		return impactSelection{}, reason
	}
	baselineTree, reason := readImpactTree(baselineRoot)
	if reason != "" {
		return impactSelection{}, reason
	}
	changed := uniqueSortedPaths(changedPaths)
	for _, file := range changed {
		_, currentExists := currentTree.files[file]
		_, baselineExists := baselineTree.files[file]
		if !safeImpactPath(file) || (!currentExists && !baselineExists) {
			return impactSelection{}, "impact_mapping_stale"
		}
		if isCrossCuttingImpactPath(file) {
			return impactSelection{}, "cross_cutting_change"
		}
		if isImpactFixturePath(file) {
			return impactSelection{}, "fixture_consumer_reach_unknown"
		}
		if !supportedImpactPath(file) {
			return impactSelection{}, "impact_reach_unknown"
		}
	}
	if len(changed) > maxImpactChangedPaths {
		return impactSelection{}, "impact_delta_overflow"
	}
	changedSet := toStringSet(changed)
	symbols := map[string]struct{}{}
	for _, file := range changed {
		if !strings.HasSuffix(file, ".go") {
			continue
		}
		before, after := baselineTree.decls[file], currentTree.decls[file]
		all := map[string]struct{}{}
		for name := range before {
			all[name] = struct{}{}
		}
		for name := range after {
			all[name] = struct{}{}
		}
		for name := range all {
			if before[name] != after[name] {
				symbols[name] = struct{}{}
			}
		}
	}
	changedSymbols := mapKeys(symbols)
	if len(changedSymbols) > maxImpactSymbols {
		return impactSelection{}, "impact_symbol_overflow"
	}
	if len(changedSymbols) == 0 {
		for _, file := range changed {
			if strings.HasSuffix(file, ".go") && !strings.HasSuffix(file, "_test.go") {
				// A changed implementation with no parseable declaration mapping is
				// ambiguous; a test-only edit can remain scoped to its package.
				return impactSelection{}, "impact_mapping_stale"
			}
		}
	}

	selected := map[string]struct{}{}
	impacted, contractPaths, testPaths, invariantPaths := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	for _, file := range changed {
		selected[file] = struct{}{}
		if isImpactTestPath(file) {
			testPaths[file] = struct{}{}
		}
	}
	for file, refs := range currentTree.refs {
		for _, symbol := range changedSymbols {
			if _, found := refs[symbol]; !found {
				continue
			}
			if _, changedFile := changedSet[file]; !changedFile {
				selected[file] = struct{}{}
				impacted[file] = struct{}{}
				if isImpactTestPath(file) {
					testPaths[file] = struct{}{}
				}
				if isExportedSymbol(symbol) {
					contractPaths[file] = struct{}{}
				}
			}
		}
	}
	// Include repository-local callees referenced by changed functions. This
	// catches unchanged helpers called by a changed entry point.
	called := map[string]struct{}{}
	for file, parsed := range currentTree.goAST {
		if _, changedFile := changedSet[file]; !changedFile {
			continue
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			fn, ok := node.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				return true
			}
			if _, changedFunction := symbols[fn.Name.Name]; !changedFunction {
				return true
			}
			ast.Inspect(fn.Body, func(inner ast.Node) bool {
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					called[fun.Name] = struct{}{}
				case *ast.SelectorExpr:
					called[fun.Sel.Name] = struct{}{}
				}
				return true
			})
			return false
		})
	}
	for file, refs := range currentTree.refs {
		for symbol := range called {
			if _, found := refs[symbol]; found {
				selected[file] = struct{}{}
				impacted[file] = struct{}{}
				if isImpactTestPath(file) {
					testPaths[file] = struct{}{}
				}
			}
		}
	}
	// Package-local tests are the deterministic place to check invariants that
	// span declarations in one Go package.
	changedPackages := map[string]struct{}{}
	for _, file := range changed {
		if pkg := currentTree.pkgs[file]; pkg != "" && !strings.HasSuffix(file, "_test.go") {
			changedPackages[filepath.ToSlash(filepath.Dir(file))+"/"+pkg] = struct{}{}
		}
	}
	for file, pkg := range currentTree.pkgs {
		if !strings.HasSuffix(file, "_test.go") {
			continue
		}
		key := filepath.ToSlash(filepath.Dir(file)) + "/" + pkg
		if _, affected := changedPackages[key]; affected {
			selected[file] = struct{}{}
			testPaths[file] = struct{}{}
			invariantPaths[file] = struct{}{}
		}
	}
	// Data fixtures are selected only when they mention one of the exact
	// changed symbol tokens. Unknown fixture formats still widen to full if
	// they were changed in the delta above.
	for file, content := range currentTree.files {
		if !isImpactFixturePath(file) {
			continue
		}
		for _, symbol := range changedSymbols {
			if containsIdentifierToken(content, symbol) {
				selected[file] = struct{}{}
				testPaths[file] = struct{}{}
				break
			}
		}
	}
	for _, file := range changed {
		if strings.Contains(strings.ToLower(file), "invariant") {
			selected[file] = struct{}{}
			invariantPaths[file] = struct{}{}
		}
	}

	// Every active obligation is retained. Its pinned source paths become part
	// of the selected scope so a reviewer can verify it explicitly.
	activeIDs := make([]string, 0)
	for id, finding := range ledger.Findings {
		if !isOutstandingImpactFinding(finding.State) {
			continue
		}
		activeIDs = append(activeIDs, id)
		paths, ok := findingEvidencePaths(finding)
		if !ok || len(paths) == 0 {
			return impactSelection{}, "active_finding_scope_unknown"
		}
		for _, file := range paths {
			_, currentExists := currentTree.files[file]
			_, baselineExists := baselineTree.files[file]
			if !safeImpactPath(file) || (!currentExists && !baselineExists) {
				return impactSelection{}, "active_finding_scope_unknown"
			}
			selected[file] = struct{}{}
			impacted[file] = struct{}{}
		}
	}
	sort.Strings(activeIDs)
	if len(activeIDs) > maxImpactFindings {
		return impactSelection{}, "impact_finding_overflow"
	}

	resolvedIDs := make([]string, 0)
	for id, finding := range ledger.Findings {
		if finding.State != reviewledger.StateResolved {
			continue
		}
		paths, ok := findingEvidencePaths(finding)
		if !ok {
			return impactSelection{}, "resolved_finding_mapping_unknown"
		}
		for _, file := range paths {
			_, currentExists := currentTree.files[file]
			_, baselineExists := baselineTree.files[file]
			if !safeImpactPath(file) || (!currentExists && !baselineExists) {
				return impactSelection{}, "resolved_finding_mapping_unknown"
			}
		}
		relevant := false
		for _, file := range paths {
			if _, found := selected[file]; found {
				relevant = true
				break
			}
		}
		if !relevant && len(changedSymbols) > 0 {
			text := []byte(finding.FindingJSON)
			for _, symbol := range changedSymbols {
				if containsIdentifierToken(text, symbol) {
					relevant = true
					break
				}
			}
		}
		if !relevant {
			continue
		}
		resolvedIDs = append(resolvedIDs, id)
		for _, file := range paths {
			_, currentExists := currentTree.files[file]
			_, baselineExists := baselineTree.files[file]
			if safeImpactPath(file) && (currentExists || baselineExists) {
				selected[file] = struct{}{}
				impacted[file] = struct{}{}
			}
		}
	}
	sort.Strings(resolvedIDs)
	if len(resolvedIDs) > maxImpactFindings {
		return impactSelection{}, "impact_finding_overflow"
	}

	selectedPaths := mapKeys(selected)
	if len(selectedPaths) > maxImpactSelected {
		return impactSelection{}, "impact_scope_overflow"
	}
	bytesSelected := int64(0)
	for _, file := range selectedPaths {
		for _, tree := range []*impactTree{baselineTree, currentTree} {
			if content, found := tree.files[file]; found {
				bytesSelected += int64(len(content))
			}
		}
	}
	if bytesSelected > maxImpactSelectedSize {
		return impactSelection{}, "impact_scope_overflow"
	}
	return impactSelection{
		changedPaths: changed, changedSymbols: changedSymbols, impactedPaths: mapKeys(impacted),
		contractPaths: mapKeys(contractPaths), testPaths: mapKeys(testPaths), invariantPaths: mapKeys(invariantPaths),
		selectedPaths: selectedPaths, activeIDs: activeIDs, resolvedIDs: resolvedIDs,
	}, ""
}

func sealImpactPlan(selection impactSelection, currentRun, baseline domain.ReviewRun,
	currentPlan, baselinePlan domain.ReviewEvidencePlan, currentRoot, baselineRoot string, patch []byte,
) (domain.ReviewImpactPlan, string) {
	if len(patch) == 0 || len(patch) > maxImpactPatchSize {
		return domain.ReviewImpactPlan{}, "impact_patch_overflow"
	}
	currentTree, reason := readImpactTree(currentRoot)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason
	}
	baselineTree, reason := readImpactTree(baselineRoot)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason
	}
	paths := make([]impactScopeFile, 0, len(selection.selectedPaths))
	selectedBytes := int64(0)
	for _, file := range selection.selectedPaths {
		item := impactScopeFile{Path: file, Baseline: "missing", Target: "missing"}
		if content, ok := baselineTree.files[file]; ok {
			item.Baseline = digestImpactBytes(content)
			selectedBytes += int64(len(content))
		}
		if content, ok := currentTree.files[file]; ok {
			item.Target = digestImpactBytes(content)
			selectedBytes += int64(len(content))
		}
		paths = append(paths, item)
	}
	patchSHA := "sha256:" + digestImpactBytes(patch)
	scopePayload, err := json.Marshal(impactScopeIdentity{
		Version: 1, Algorithm: "go-impact-v1", BaselineEvidenceID: baselinePlan.EvidenceID,
		CurrentEvidenceID: currentPlan.EvidenceID, BaselineSHA: baseline.TargetSHA, TargetSHA: currentRun.TargetSHA,
		Paths: paths, DeltaPatchSHA256: patchSHA,
	})
	if err != nil {
		return domain.ReviewImpactPlan{}, "impact_plan_unavailable"
	}
	plan := domain.ReviewImpactPlan{
		Version: 1, Algorithm: "go-impact-v1", BaselineRunID: baseline.ID,
		BaselineEvidenceID: baselinePlan.EvidenceID, BaselineSHA: baseline.TargetSHA, TargetSHA: currentRun.TargetSHA,
		CurrentEvidenceID: currentPlan.EvidenceID, ChangedPaths: selection.changedPaths,
		ChangedSymbols: selection.changedSymbols, ImpactedPaths: selection.impactedPaths,
		ContractPaths: selection.contractPaths, TestPaths: selection.testPaths,
		InvariantPaths: selection.invariantPaths, SelectedPaths: selection.selectedPaths,
		OutstandingFindingIDs: selection.activeIDs, RelevantResolvedIDs: selection.resolvedIDs,
		SelectedFileCount: len(selection.selectedPaths), SelectedBytes: selectedBytes,
		DeltaPatchSHA256: patchSHA, ScopeDigest: "sha256:" + digestImpactBytes(scopePayload),
	}
	plan.Digest, err = domain.ReviewImpactPlanDigest(plan)
	if err != nil || !domain.ValidReviewImpactPlan(plan) {
		return domain.ReviewImpactPlan{}, "impact_plan_invalid"
	}
	return plan, ""
}

func impactScopeFingerprint(plan domain.ReviewImpactPlan, currentRoot, baselineRoot string, patch []byte) (string, string) {
	currentTree, reason := readImpactTree(currentRoot)
	if reason != "" {
		return "", reason
	}
	baselineTree, reason := readImpactTree(baselineRoot)
	if reason != "" {
		return "", reason
	}
	paths := make([]impactScopeFile, 0, len(plan.SelectedPaths))
	selectedBytes := int64(0)
	for _, file := range plan.SelectedPaths {
		item := impactScopeFile{Path: file, Baseline: "missing", Target: "missing"}
		if content, ok := baselineTree.files[file]; ok {
			item.Baseline = digestImpactBytes(content)
			selectedBytes += int64(len(content))
		}
		if content, ok := currentTree.files[file]; ok {
			item.Target = digestImpactBytes(content)
			selectedBytes += int64(len(content))
		}
		if item.Baseline == "missing" && item.Target == "missing" {
			return "", "impact_mapping_stale"
		}
		paths = append(paths, item)
	}
	if selectedBytes != plan.SelectedBytes || selectedBytes > maxImpactSelectedSize {
		return "", "impact_scope_size_mismatch"
	}
	payload, err := json.Marshal(impactScopeIdentity{
		Version: plan.Version, Algorithm: plan.Algorithm, BaselineEvidenceID: plan.BaselineEvidenceID,
		CurrentEvidenceID: plan.CurrentEvidenceID, BaselineSHA: plan.BaselineSHA, TargetSHA: plan.TargetSHA,
		Paths: paths, DeltaPatchSHA256: "sha256:" + digestImpactBytes(patch),
	})
	if err != nil {
		return "", "impact_plan_unavailable"
	}
	return "sha256:" + digestImpactBytes(payload), ""
}

func goDeclarationDigests(file *ast.File) map[string]string {
	result := map[string]string{}
	add := func(name string, node ast.Node) {
		var out bytes.Buffer
		if err := format.Node(&out, token.NewFileSet(), node); err == nil {
			result[name] = digestImpactBytes(out.Bytes())
		}
	}
	for _, declaration := range file.Decls {
		switch decl := declaration.(type) {
		case *ast.FuncDecl:
			add(decl.Name.Name, decl)
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch item := spec.(type) {
				case *ast.TypeSpec:
					add(item.Name.Name, item)
				case *ast.ValueSpec:
					for _, name := range item.Names {
						add(name.Name, item)
					}
				}
			}
		}
	}
	return result
}

func goReferences(file *ast.File) (map[string]struct{}, map[string]struct{}) {
	refs, calls := map[string]struct{}{}, map[string]struct{}{}
	ast.Inspect(file, func(node ast.Node) bool {
		if ident, ok := node.(*ast.Ident); ok {
			refs[ident.Name] = struct{}{}
		}
		if call, ok := node.(*ast.CallExpr); ok {
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				calls[fun.Name] = struct{}{}
			case *ast.SelectorExpr:
				calls[fun.Sel.Name] = struct{}{}
			}
		}
		return true
	})
	return refs, calls
}

func findingEvidencePaths(finding reviewledger.Finding) ([]string, bool) {
	var refs []reviewcontract.EvidenceReference
	if finding.EvidenceJSON != "" {
		if err := json.Unmarshal([]byte(finding.EvidenceJSON), &refs); err != nil {
			return nil, false
		}
	}
	if finding.ResolutionEvidenceJSON != "" && finding.ResolutionEvidenceJSON != "[]" {
		var resolution []reviewcontract.EvidenceReference
		if err := json.Unmarshal([]byte(finding.ResolutionEvidenceJSON), &resolution); err != nil {
			return nil, false
		}
		refs = append(refs, resolution...)
	}
	set := map[string]struct{}{}
	for _, ref := range refs {
		if ref.Kind == reviewcontract.EvidenceSourceSpan {
			if ref.Path == "" || !safeImpactPath(ref.Path) {
				return nil, false
			}
			set[ref.Path] = struct{}{}
		}
	}
	return mapKeys(set), true
}

func isOutstandingImpactFinding(state reviewledger.FindingState) bool {
	switch state {
	case reviewledger.StateOpen, reviewledger.StateHeld, reviewledger.StateConfirmed, reviewledger.StateDeferred:
		return true
	default:
		return false
	}
}

func isCrossCuttingImpactPath(file string) bool {
	lower := strings.ToLower(filepath.ToSlash(file))
	base := filepath.Base(lower)
	path := "/" + strings.Trim(lower, "/") + "/"
	return base == "go.mod" || base == "go.sum" || base == "go.work" || base == "agents.md" || base == ".gitmodules" ||
		strings.HasPrefix(lower, ".github/") || strings.Contains(path, "/migrations/") ||
		strings.Contains(path, "/schema/") || strings.Contains(lower, "openapi") ||
		strings.Contains(path, "/reviewcontract/") || strings.Contains(path, "/policy/") ||
		strings.Contains(path, "/auth/") || strings.Contains(path, "/lifecycle/") ||
		strings.Contains(path, "/contracts/")
}

func supportedImpactPath(file string) bool {
	return strings.HasSuffix(file, ".go") || isImpactFixturePath(file)
}

func isImpactTestPath(file string) bool {
	lower := strings.ToLower(file)
	return strings.HasSuffix(lower, "_test.go") || strings.Contains(lower, "/testdata/") || strings.Contains(lower, "/fixtures/")
}

func isImpactFixturePath(file string) bool {
	lower := strings.ToLower(filepath.ToSlash(file))
	return strings.Contains(lower, "/testdata/") || strings.Contains(lower, "/fixtures/") ||
		strings.Contains(filepath.Base(lower), "fixture")
}

func isExportedSymbol(value string) bool {
	return value != "" && value[0] >= 'A' && value[0] <= 'Z'
}

func containsIdentifierToken(content []byte, identifier string) bool {
	if identifier == "" {
		return false
	}
	for offset := 0; ; {
		index := bytes.Index(content[offset:], []byte(identifier))
		if index < 0 {
			return false
		}
		start, end := offset+index, offset+index+len(identifier)
		leftOK := start == 0 || !isImpactIdentifierByte(content[start-1])
		rightOK := end == len(content) || !isImpactIdentifierByte(content[end])
		if leftOK && rightOK {
			return true
		}
		offset = end
		if offset >= len(content) {
			return false
		}
	}
}

func isImpactIdentifierByte(value byte) bool {
	return value == '_' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}

func safeImpactPath(value string) bool {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") ||
		(len(value) >= 2 && value[1] == ':' && ((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z'))) ||
		filepath.ToSlash(filepath.Clean(filepath.FromSlash(value))) != value {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func uniqueSortedPaths(values []string) []string {
	set := map[string]struct{}{}
	for _, value := range values {
		set[value] = struct{}{}
	}
	return mapKeys(set)
}

func toStringSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	return set
}

func mapKeys(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func digestImpactBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}
