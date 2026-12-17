package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

const (
	reviewEvidenceVersion          = 1
	gitlinkNestedContentDisclosure = "unchanged_gitlink_nested_content_unavailable"
)

type gitlinkEvidenceManifest struct {
	Version  int                            `json:"version"`
	Gitlinks []domain.ReviewEvidenceGitlink `json:"gitlinks"`
}

// EvidenceCaptureError classifies an immutable evidence capture failure so
// callers can distinguish deterministic blockers from transient failures.
type EvidenceCaptureError struct {
	Classification domain.EvidenceCaptureClassification
	Code           string
	Message        string
	Err            error
}

func (e *EvidenceCaptureError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "review evidence capture failed"
}

func (e *EvidenceCaptureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func deterministicEvidenceError(code, format string, args ...any) error {
	return &EvidenceCaptureError{
		Classification: domain.EvidenceCaptureDeterministic,
		Code:           code,
		Message:        fmt.Sprintf(format, args...),
	}
}

func transientEvidenceError(code string, err error, format string, args ...any) error {
	return &EvidenceCaptureError{
		Classification: domain.EvidenceCaptureTransient,
		Code:           code,
		Message:        fmt.Sprintf(format, args...),
		Err:            err,
	}
}

// ClassifyEvidenceCaptureError returns the durable classification, reason code,
// and user-facing message for an evidence capture failure.
func ClassifyEvidenceCaptureError(err error) (domain.EvidenceCaptureClassification, string, string) {
	if err == nil {
		return "", "", ""
	}
	var captureErr *EvidenceCaptureError
	if errors.As(err, &captureErr) && captureErr != nil {
		classification := captureErr.Classification
		if classification != domain.EvidenceCaptureDeterministic && classification != domain.EvidenceCaptureTransient {
			classification = domain.EvidenceCaptureTransient
		}
		code := captureErr.Code
		if code == "" {
			code = "evidence_capture_failed"
		}
		return classification, code, err.Error()
	}
	return domain.EvidenceCaptureTransient, "evidence_capture_failed", err.Error()
}

var errReviewEvidenceObjectUnavailable = errors.New("review evidence: ancestry commit object unavailable")

// GitReviewEvidenceStore pins review input by exact Git object ids. Git is the
// only source of source bytes: nothing is copied, archived, extracted or
// checked out. AO persists identity (repository, base/merge-base/head/tree OIDs
// and the scope digests carried by the plan); reviewers and verifiers read
// content from those OIDs with read-only Git commands. The worker's checkout
// files, index, HEAD, branch refs and replacement objects are never evidence.
type GitReviewEvidenceStore struct{}

// NewGitReviewEvidenceStore creates the stateless Git-object evidence pinner.
func NewGitReviewEvidenceStore() *GitReviewEvidenceStore { return &GitReviewEvidenceStore{} }

// pinnedSource is the exact Git identity of one review input.
type pinnedSource struct {
	repoRoot                         string
	baseSHA, targetSHA, mergeBaseSHA string
	targetTreeSHA                    string
	unchangedGitlinks                []domain.ReviewEvidenceGitlink
}

// pinSource verifies that the exact commits, trees and gitlink shape exist in
// repoRoot. It performs only Git object reads.
func pinSource(ctx context.Context, repoRoot, repository, baseOID, targetOID string) (pinnedSource, error) {
	baseSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", baseOID+"^{commit}")
	if err != nil || !strings.EqualFold(baseSHA, baseOID) {
		return pinnedSource{}, transientEvidenceError("pinned_object_unavailable", err, "review evidence: pinned base object %q is unavailable in repository %s", baseOID, repository)
	}
	targetSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", targetOID+"^{commit}")
	if err != nil || !strings.EqualFold(targetSHA, targetOID) {
		return pinnedSource{}, transientEvidenceError("pinned_object_unavailable", err, "review evidence: pinned target object %q is unavailable in repository %s", targetOID, repository)
	}
	targetTreeSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", targetSHA+"^{tree}")
	if err != nil || !validGitOID(targetTreeSHA) {
		return pinnedSource{}, transientEvidenceError("pinned_object_unavailable", err, "review evidence: target tree for %q is unavailable", targetOID)
	}
	mergeBaseSHA, err := gitText(ctx, repoRoot, "merge-base", baseSHA, targetSHA)
	if err != nil || !validGitOID(mergeBaseSHA) {
		return pinnedSource{}, classifyMergeBaseError(ctx, repoRoot, baseOID, targetOID, err)
	}
	mergeBaseTreeSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", mergeBaseSHA+"^{tree}")
	if err != nil || !validGitOID(mergeBaseTreeSHA) {
		return pinnedSource{}, transientEvidenceError("pinned_object_unavailable", err, "review evidence: merge-base tree for %q is unavailable", mergeBaseSHA)
	}
	baseTreeMeta, err := inspectGitTreeGitlinks(ctx, repoRoot, mergeBaseTreeSHA)
	if err != nil {
		return pinnedSource{}, err
	}
	targetTreeMeta, err := inspectGitTreeGitlinks(ctx, repoRoot, targetTreeSHA)
	if err != nil {
		return pinnedSource{}, err
	}
	unchanged, err := comparePinnedGitlinksAndModules(baseTreeMeta, targetTreeMeta)
	if err != nil {
		return pinnedSource{}, err
	}
	return pinnedSource{
		repoRoot: repoRoot, baseSHA: strings.ToLower(baseSHA), targetSHA: strings.ToLower(targetSHA),
		mergeBaseSHA: strings.ToLower(mergeBaseSHA), targetTreeSHA: strings.ToLower(targetTreeSHA),
		unchangedGitlinks: unchanged,
	}, nil
}

func gitlinksDigest(gitlinks []domain.ReviewEvidenceGitlink) (string, error) {
	if len(gitlinks) == 0 {
		return "", nil
	}
	encoded, err := json.Marshal(gitlinkEvidenceManifest{Version: reviewEvidenceVersion, Gitlinks: gitlinks})
	if err != nil {
		return "", err
	}
	return digestHex(encoded), nil
}

// pinnedDiffDigest streams the merge-base-to-head diff through a hash; the diff
// is never stored.
func pinnedDiffDigest(ctx context.Context, src pinnedSource) (string, error) {
	cmd := aoprocess.CommandContext(ctx, "git", "-C", src.repoRoot, "--literal-pathspecs", "diff", "--binary", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--find-renames", src.mergeBaseSHA, src.targetSHA)
	hash := sha256.New()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Env = hash, &stderr, reviewGitEnv()
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("review evidence: read pinned diff: %w", errors.Join(err, gitStderr(stderr)))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Capture pins the provider-observed PR identity and the exact Git objects
// before reviewer launch and returns the metadata plan. It reads Git objects
// only and writes nothing.
func (s *GitReviewEvidenceStore) Capture(ctx context.Context, request EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	if strings.TrimSpace(request.RunID) == "" || strings.TrimSpace(request.RunPRURL) == "" || strings.TrimSpace(request.WorkspaceRoot) == "" {
		return domain.ReviewEvidencePlan{}, deterministicEvidenceError("invalid_request", "review evidence: run id, run PR URL and workspace root are required")
	}
	pr, err := reviewPRIdentity(request)
	if err != nil {
		return domain.ReviewEvidencePlan{}, deterministicEvidenceError("invalid_pr_identity", "%s", err.Error())
	}
	if !validGitOID(request.BaseSHA) || !validGitOID(request.TargetSHA) {
		return domain.ReviewEvidencePlan{}, deterministicEvidenceError("invalid_git_oid", "review evidence: base and target must be full Git object ids")
	}
	repoRoot, workspaceRepositoryPath, err := resolveReviewRepository(ctx, request, pr)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	src, err := pinSource(ctx, repoRoot, pr.Repository, request.BaseSHA, request.TargetSHA)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	patchDigest, err := pinnedDiffDigest(ctx, src)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	gitlinks, err := gitlinksDigest(src.unchangedGitlinks)
	if err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("encode review gitlink manifest: %w", err)
	}
	plan := domain.ReviewEvidencePlan{
		Version: reviewEvidenceVersion, RunID: request.RunID, RunPRURL: request.RunPRURL,
		PRURL: pr.URL, Provider: pr.Provider, Host: pr.Host, Repository: pr.Repository,
		HeadRepository: request.HeadRepository, WorkspaceRepositoryPath: workspaceRepositoryPath,
		PRNumber: pr.Number, BaseSHA: src.baseSHA, MergeBaseSHA: src.mergeBaseSHA,
		TargetSHA: src.targetSHA, TargetTreeSHA: src.targetTreeSHA, PatchSHA256: patchDigest,
		GitlinksSHA256: gitlinks, SourceRepositoryRoot: repoRoot,
	}
	if plan.EvidenceID, err = reviewEvidenceID(plan); err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	return plan, nil
}

func validateEvidencePlan(plan domain.ReviewEvidencePlan) error {
	if plan.Version != reviewEvidenceVersion || plan.EvidenceID == "" || plan.RunID == "" || plan.TargetSHA == "" || plan.TargetTreeSHA == "" {
		return errors.New("review evidence: persisted evidence plan is incomplete or unsupported")
	}
	expectedID, err := reviewEvidenceID(plan)
	if err != nil || expectedID != plan.EvidenceID {
		return errors.New("review evidence: persisted identity does not match its content address")
	}
	return nil
}

// planRepository verifies that the plan's recorded repository still is the
// registered repository for the pinned source and returns its root.
func planRepository(ctx context.Context, plan domain.ReviewEvidencePlan) (string, error) {
	root := plan.SourceRepositoryRoot
	if root == "" {
		return "", transientEvidenceError("source_repository_unknown", nil,
			"review evidence: run %s was captured before Git-object-only review inputs and records no source repository; its legacy payload is not used, so it needs a fresh review", plan.RunID)
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", deterministicEvidenceError("repository_mismatch", "review evidence: recorded source repository path is not a clean absolute path")
	}
	top, err := gitText(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", transientEvidenceError("repository_unavailable", err, "review evidence: source repository %s is unavailable: %v", root, err)
	}
	actual, expected := top, root
	if resolved, e := filepath.EvalSymlinks(actual); e == nil {
		actual = resolved
	}
	if resolved, e := filepath.EvalSymlinks(expected); e == nil {
		expected = resolved
	}
	if !sameReviewPath(actual, expected) {
		return "", deterministicEvidenceError("repository_mismatch", "review evidence: recorded source repository %s is no longer a repository root", root)
	}
	remotes, err := gitRepositoryIdentities(ctx, root)
	if err != nil {
		return "", transientEvidenceError("repository_unavailable", err, "review evidence: read source repository remotes: %v", err)
	}
	if !hasRepositoryIdentity(remotes, domain.RepositoryIdentity{Provider: plan.Provider, Host: plan.Host, Namespace: namespaceOf(plan.Repository), Name: nameOf(plan.Repository)}) {
		return "", deterministicEvidenceError("repository_mismatch", "review evidence: source repository no longer matches %s", plan.Repository)
	}
	return root, nil
}

// pinnedForPlan re-derives the Git identity from the plan's OIDs and refuses
// any difference from what was pinned.
func pinnedForPlan(ctx context.Context, plan domain.ReviewEvidencePlan) (pinnedSource, error) {
	root, err := planRepository(ctx, plan)
	if err != nil {
		return pinnedSource{}, err
	}
	src, err := pinSource(ctx, root, plan.Repository, plan.BaseSHA, plan.TargetSHA)
	if err != nil {
		return pinnedSource{}, err
	}
	if src.mergeBaseSHA != plan.MergeBaseSHA || src.targetTreeSHA != plan.TargetTreeSHA || src.targetSHA != plan.TargetSHA {
		return pinnedSource{}, deterministicEvidenceError("pinned_object_mismatch", "review evidence: Git objects no longer match the pinned plan for run %s", plan.RunID)
	}
	return src, nil
}

// Resolve verifies that the exact Git objects behind a plan are still present
// and unchanged, returning the unchanged-gitlink facts. It reads no source.
func (s *GitReviewEvidenceStore) Resolve(ctx context.Context, plan domain.ReviewEvidencePlan) (EvidenceView, error) {
	if err := ctx.Err(); err != nil {
		return EvidenceView{}, err
	}
	if err := validateEvidencePlan(plan); err != nil {
		return EvidenceView{}, err
	}
	src, err := pinnedForPlan(ctx, plan)
	if err != nil {
		return EvidenceView{}, err
	}
	gitlinks, err := gitlinksDigest(src.unchangedGitlinks)
	if err != nil || gitlinks != plan.GitlinksSHA256 {
		return EvidenceView{}, errors.New("review evidence: gitlink facts no longer match the pinned plan")
	}
	return EvidenceView{Gitlinks: src.unchangedGitlinks}, nil
}

// maxPinnedBlobBytes bounds one pinned file read.
const maxPinnedBlobBytes = 2 << 20

// ReadPinnedFile returns one regular file's bytes at the plan's pinned head
// commit, read straight from Git (bounded). Absent or non-regular paths fail.
func (s *GitReviewEvidenceStore) ReadPinnedFile(ctx context.Context, plan domain.ReviewEvidencePlan, name string) ([]byte, error) {
	if !SafeQualificationPath(name) {
		return nil, errors.New("review evidence: unsafe pinned path")
	}
	root, err := planRepository(ctx, plan)
	if err != nil {
		return nil, err
	}
	entry, err := gitOutputBounded(ctx, root, 4<<10, "--literal-pathspecs", "ls-tree", "-z", plan.TargetSHA, "--", name)
	if err != nil {
		return nil, fmt.Errorf("review evidence: inspect %s at %s: %w", name, plan.TargetSHA, err)
	}
	record := strings.TrimSuffix(string(entry), "\x00")
	tab := strings.IndexByte(record, '\t')
	if tab < 0 || record[tab+1:] != name {
		return nil, fmt.Errorf("review evidence: %s is not present at %s", name, plan.TargetSHA)
	}
	meta := strings.Fields(record[:tab])
	if len(meta) != 3 || meta[1] != "blob" || (meta[0] != "100644" && meta[0] != "100755") || !validGitOID(meta[2]) {
		return nil, fmt.Errorf("review evidence: %s is not a regular file at %s", name, plan.TargetSHA)
	}
	return gitOutputBounded(ctx, root, maxPinnedBlobBytes, "cat-file", "blob", meta[2])
}

// VerifySpan checks a source-span reference against the pinned head commit's
// blob. Anything unavailable is false.
func (s *GitReviewEvidenceStore) VerifySpan(ctx context.Context, plan domain.ReviewEvidencePlan, ref reviewcontract.EvidenceReference) bool {
	if ref.HeadSHA != plan.TargetSHA {
		return false
	}
	content, err := s.ReadPinnedFile(ctx, plan, ref.Path)
	return err == nil && VerifySourceSpanContent(content, plan.TargetSHA, ref)
}

// IsAncestor checks commit reachability in the registered repository that
// produced the current evidence plan. Unknown paths or unavailable objects are
// errors so callers can choose a full review.
func (s *GitReviewEvidenceStore) IsAncestor(ctx context.Context, workspaceRoot string, plan domain.ReviewEvidencePlan, ancestorSHA string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.TrimSpace(workspaceRoot) == "" || !validGitOID(ancestorSHA) || !validGitOID(plan.TargetSHA) {
		return false, errors.New("review evidence: ancestry check requires a workspace and full commit ids")
	}
	relative := filepath.Clean(filepath.FromSlash(plan.WorkspaceRepositoryPath))
	if relative != "." && (filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return false, errors.New("review evidence: ancestry repository path escapes the workspace")
	}
	workspace, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve ancestry workspace: %w", err)
	}
	repository := workspace
	if relative != "." {
		repository = filepath.Join(workspace, relative)
	}
	actualRoot, err := gitText(ctx, repository, "rev-parse", "--show-toplevel")
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve ancestry repository: %w", err)
	}
	actualRoot, err = filepath.Abs(actualRoot)
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve ancestry repository path: %w", err)
	}
	expectedRoot, err := filepath.Abs(repository)
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve expected ancestry repository path: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(actualRoot); resolveErr == nil {
		actualRoot = resolved
	}
	if resolved, resolveErr := filepath.EvalSymlinks(expectedRoot); resolveErr == nil {
		expectedRoot = resolved
	}
	if !sameReviewPath(actualRoot, expectedRoot) {
		return false, errors.New("review evidence: ancestry repository does not match the pinned workspace path")
	}
	for _, oid := range []string{ancestorSHA, plan.TargetSHA} {
		if _, err := gitText(ctx, actualRoot, "cat-file", "-e", oid+"^{commit}"); err != nil {
			return false, fmt.Errorf("%w: %s: %w", errReviewEvidenceObjectUnavailable, oid, err)
		}
	}
	cmd := aoprocess.CommandContext(ctx, "git", "-C", actualRoot, "merge-base", "--is-ancestor", ancestorSHA, plan.TargetSHA)
	cmd.Env = reviewGitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("review evidence: verify baseline ancestry: %w", errors.Join(err, gitStderr(stderr)))
	}
	return true, nil
}

// BuildImpactPlan derives a bounded selection only from the pinned target
// snapshots, the exact baseline-to-target Git delta, and the durable finding
// ledger. Any unsupported or ambiguous source shape returns a fallback reason.
func (s *GitReviewEvidenceStore) BuildImpactPlan(ctx context.Context, workspaceRoot string, current, baseline domain.ReviewRun, ledger reviewledger.Ledger) (domain.ReviewImpactPlan, string, error) {
	if err := ctx.Err(); err != nil {
		return domain.ReviewImpactPlan{}, "", err
	}
	if current.EvidencePlan == nil || baseline.EvidencePlan == nil || !current.EvidencePlan.MatchesRun(current) || !baseline.EvidencePlan.MatchesRun(baseline) {
		return domain.ReviewImpactPlan{}, "baseline_coverage_untrusted", nil
	}
	currentPlan, baselinePlan := *current.EvidencePlan, *baseline.EvidencePlan
	if currentPlan.WorkspaceRepositoryPath != baselinePlan.WorkspaceRepositoryPath ||
		!strings.EqualFold(currentPlan.Repository, baselinePlan.Repository) || !strings.EqualFold(currentPlan.HeadRepository, baselinePlan.HeadRepository) {
		return domain.ReviewImpactPlan{}, "source_repository_changed", nil
	}
	if currentPlan.GitlinksSHA256 != baselinePlan.GitlinksSHA256 {
		return domain.ReviewImpactPlan{}, "gitlinks_changed", nil
	}
	repository, err := reviewRepositoryRoot(ctx, workspaceRoot, currentPlan)
	if err != nil {
		//nolint:nilerr // The caller records this reason and uses the existing full-input path.
		return domain.ReviewImpactPlan{}, "impact_repository_unavailable", nil
	}
	for _, oid := range []string{baseline.TargetSHA, current.TargetSHA} {
		if _, err := gitText(ctx, repository, "cat-file", "-e", oid+"^{commit}"); err != nil {
			//nolint:nilerr // Missing Git objects make incremental reach untrustworthy; full input remains available.
			return domain.ReviewImpactPlan{}, "missing_objects", nil
		}
	}
	changedRaw, err := gitOutputBounded(ctx, repository, 128<<10, "diff", "--name-only", "-z", "--no-renames", baseline.TargetSHA, current.TargetSHA)
	if err != nil {
		if ctx.Err() != nil {
			return domain.ReviewImpactPlan{}, "", ctx.Err()
		}
		return domain.ReviewImpactPlan{}, "missing_objects", nil
	}
	changedPaths := parseNULPaths(changedRaw)
	currentView, err := s.Resolve(ctx, currentPlan)
	if err != nil {
		//nolint:nilerr // The caller records this reason and uses the existing full-input path.
		return domain.ReviewImpactPlan{}, "current_evidence_untrusted", nil
	}
	baselineView, err := s.Resolve(ctx, baselinePlan)
	if err != nil {
		//nolint:nilerr // The caller records this reason and uses the existing full-input path.
		return domain.ReviewImpactPlan{}, "baseline_coverage_untrusted", nil
	}
	for _, changedPath := range changedPaths {
		if pathTargetsGitlink(changedPath, currentView.Gitlinks) || pathTargetsGitlink(changedPath, baselineView.Gitlinks) {
			return domain.ReviewImpactPlan{}, "gitlink_change", nil
		}
	}
	currentFiles, reason := readGitImpactFiles(ctx, repository, current.TargetSHA)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	baselineFiles, reason := readGitImpactFiles(ctx, repository, baseline.TargetSHA)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	currentTree, reason := parseImpactTree(currentFiles)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	baselineTree, reason := parseImpactTree(baselineFiles)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	selection, reason := selectImpactScope(currentTree, baselineTree, changedPaths, ledger)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	args := make([]string, 0, 11+len(selection.selectedPaths))
	args = append(args, "--literal-pathspecs", "diff", "--binary", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", baseline.TargetSHA, current.TargetSHA, "--")
	args = append(args, selection.selectedPaths...)
	patch, err := gitOutputBounded(ctx, repository, maxImpactPatchSize, args...)
	if err != nil {
		if ctx.Err() != nil {
			return domain.ReviewImpactPlan{}, "", ctx.Err()
		}
		return domain.ReviewImpactPlan{}, "impact_patch_overflow", nil
	}
	plan, reason := sealImpactPlan(selection, current, baseline, currentPlan, baselinePlan, currentTree, baselineTree, patch)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	return plan, "", nil
}

// ResolveImpactScope re-verifies a durable incremental plan against Git: the
// current pins must still hold, and the selected paths' blobs on both sides and
// the selected delta, read from the exact baseline and target commits, must
// reproduce the stored digests. The reviewer reads only those commits.
func (s *GitReviewEvidenceStore) ResolveImpactScope(ctx context.Context, current domain.ReviewEvidencePlan, impact domain.ReviewImpactPlan) (EvidenceView, error) {
	if err := ctx.Err(); err != nil {
		return EvidenceView{}, err
	}
	if !domain.ValidReviewImpactPlan(impact) || impact.CurrentEvidenceID != current.EvidenceID || impact.TargetSHA != current.TargetSHA {
		return EvidenceView{}, errors.New("review impact scope: persisted impact plan is invalid or mismatched")
	}
	if err := validateEvidencePlan(current); err != nil {
		return EvidenceView{}, err
	}
	src, err := pinnedForPlan(ctx, current)
	if err != nil {
		return EvidenceView{}, fmt.Errorf("resolve current impact evidence: %w", err)
	}
	if _, err := gitText(ctx, src.repoRoot, "cat-file", "-e", impact.BaselineSHA+"^{commit}"); err != nil {
		return EvidenceView{}, transientEvidenceError("pinned_object_unavailable", err, "review impact scope: baseline commit %s is unavailable", impact.BaselineSHA)
	}
	for _, path := range impact.SelectedPaths {
		if !safeImpactPath(path) {
			return EvidenceView{}, errors.New("review impact scope: unsafe selected path")
		}
	}
	targetFiles, reason := readGitImpactSelected(ctx, src.repoRoot, impact.TargetSHA, impact.SelectedPaths)
	if reason != "" {
		return EvidenceView{}, fmt.Errorf("review impact scope: read target files: %s", reason)
	}
	baselineFiles, reason := readGitImpactSelected(ctx, src.repoRoot, impact.BaselineSHA, impact.SelectedPaths)
	if reason != "" {
		return EvidenceView{}, fmt.Errorf("review impact scope: read baseline files: %s", reason)
	}
	args := make([]string, 0, 11+len(impact.SelectedPaths))
	args = append(args, "--literal-pathspecs", "diff", "--binary", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", impact.BaselineSHA, impact.TargetSHA, "--")
	args = append(args, impact.SelectedPaths...)
	patch, err := gitOutputBounded(ctx, src.repoRoot, maxImpactPatchSize, args...)
	if err != nil || "sha256:"+digestHex(patch) != impact.DeltaPatchSHA256 {
		return EvidenceView{}, deterministicEvidenceError("pinned_content_mismatch", "review impact scope: pinned delta does not match the durable plan")
	}
	scopeDigest, reason := impactScopeFingerprint(impact, &impactTree{files: targetFiles}, &impactTree{files: baselineFiles}, patch)
	if reason != "" || scopeDigest != impact.ScopeDigest {
		return EvidenceView{}, deterministicEvidenceError("pinned_content_mismatch", "review impact scope: pinned files do not match the durable digest")
	}
	return EvidenceView{Gitlinks: nil}, nil
}

func reviewRepositoryRoot(ctx context.Context, workspaceRoot string, plan domain.ReviewEvidencePlan) (string, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return "", errors.New("review evidence: workspace root is required")
	}
	relative := filepath.Clean(filepath.FromSlash(plan.WorkspaceRepositoryPath))
	if relative != "." && (filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return "", errors.New("review evidence: repository path escapes the workspace")
	}
	workspace, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", err
	}
	repository := workspace
	if relative != "." {
		repository = filepath.Join(workspace, relative)
	}
	actual, err := gitText(ctx, repository, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	actual, err = filepath.Abs(actual)
	if err != nil {
		return "", err
	}
	expected, err := filepath.Abs(repository)
	if err != nil {
		return "", err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(actual); resolveErr == nil {
		actual = resolved
	}
	if resolved, resolveErr := filepath.EvalSymlinks(expected); resolveErr == nil {
		expected = resolved
	}
	if !sameReviewPath(actual, expected) {
		return "", errors.New("review evidence: repository does not match the pinned workspace path")
	}
	return actual, nil
}

func gitOutputBounded(ctx context.Context, repoRoot string, limit int, args ...string) ([]byte, error) {
	if limit <= 0 {
		return nil, errors.New("review evidence: bounded Git output requires a positive limit")
	}
	cmd := aoprocess.CommandContext(ctx, "git", append([]string{"-C", repoRoot}, args...)...)
	cmd.Env = reviewGitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	var output bytes.Buffer
	cmd.Stdout = &boundedReviewWriter{buffer: &output, limit: limit}
	if err := cmd.Run(); err != nil {
		return nil, errors.Join(err, gitStderr(stderr))
	}
	return output.Bytes(), nil
}

type boundedReviewWriter struct {
	buffer *bytes.Buffer
	limit  int
}

func (w *boundedReviewWriter) Write(value []byte) (int, error) {
	if w.buffer.Len()+len(value) > w.limit {
		return 0, errors.New("review evidence: Git output exceeded configured bound")
	}
	return w.buffer.Write(value)
}

func parseNULPaths(raw []byte) []string {
	paths := make([]string, 0)
	for _, path := range bytes.Split(raw, []byte{0}) {
		if len(path) > 0 {
			paths = append(paths, string(path))
		}
	}
	return uniqueSortedPaths(paths)
}

func reviewPRIdentity(request EvidenceRequest) (domain.ChangeRequestReference, error) {
	ref, err := domain.ParseChangeRequestURL(request.PRURL)
	if err != nil {
		return domain.ChangeRequestReference{}, fmt.Errorf("review evidence: invalid pull request identity: %w", err)
	}
	repository, err := domain.ParseRepositoryIdentity("https://" + request.Host + "/" + request.Repository)
	if err != nil || !strings.EqualFold(repository.Provider, request.Provider) || !strings.EqualFold(repository.Host, request.Host) ||
		!strings.EqualFold(repository.Namespace+"/"+repository.Name, ref.Repository) || request.PRNumber != ref.Number ||
		!strings.EqualFold(request.Provider, ref.Provider) || !strings.EqualFold(request.Host, ref.Host) {
		return domain.ChangeRequestReference{}, errors.New("review evidence: PR URL does not match the tracked provider, repository and number")
	}
	headRepository, err := domain.ParseRepositoryIdentity("https://" + request.Host + "/" + request.HeadRepository)
	if err != nil || !strings.EqualFold(headRepository.Provider, request.Provider) || !strings.EqualFold(headRepository.Host, request.Host) {
		return domain.ChangeRequestReference{}, errors.New("review evidence: provider-observed PR head repository is missing or does not match the tracked provider and host")
	}
	return ref, nil
}

func classifyMergeBaseError(ctx context.Context, repoRoot, baseSHA, targetSHA string, err error) error {
	if ctx.Err() != nil {
		return transientEvidenceError("context_cancelled", ctx.Err(), "review evidence: merge-base check interrupted for base %s and target %s: %v", baseSHA, targetSHA, ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		shallow, shallowErr := gitText(ctx, repoRoot, "rev-parse", "--is-shallow-repository")
		if shallowErr != nil || strings.EqualFold(strings.TrimSpace(shallow), "true") {
			return transientEvidenceError("merge_base_unavailable", err, "review evidence: merge base for base %s and target %s is unavailable in incomplete or shallow history", baseSHA, targetSHA)
		}
		return deterministicEvidenceError("merge_base_unavailable", "review evidence: no immutable merge base is available for base %s and target %s", baseSHA, targetSHA)
	}
	return transientEvidenceError("merge_base_unavailable", err, "review evidence: merge base for base %s and target %s is temporarily unavailable", baseSHA, targetSHA)
}

func resolveReviewRepository(ctx context.Context, request EvidenceRequest, pr domain.ChangeRequestReference) (string, string, error) {
	if len(request.Repositories) == 0 {
		return "", "", deterministicEvidenceError("repository_mismatch", "review evidence: no registered repository candidates are available")
	}
	root, err := filepath.Abs(request.WorkspaceRoot)
	if err != nil {
		return "", "", transientEvidenceError("repository_unavailable", err, "review evidence: resolve workspace root: %v", err)
	}
	var matches []struct{ root, relativePath string }
	var unavailableErr error
	for _, candidate := range request.Repositories {
		if err := ctx.Err(); err != nil {
			return "", "", transientEvidenceError("context_cancelled", err, "%s", err.Error())
		}
		relativePath := strings.ReplaceAll(filepath.Clean(filepath.FromSlash(candidate.RelativePath)), string(filepath.Separator), "/")
		if candidate.RelativePath == "" || relativePath == "." {
			relativePath = "."
		}
		candidatePath := root
		if relativePath != "." {
			rel := filepath.FromSlash(relativePath)
			if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			candidatePath = filepath.Join(root, rel)
		}
		actualRoot, rootErr := gitText(ctx, candidatePath, "rev-parse", "--show-toplevel")
		if rootErr != nil {
			if ctx.Err() != nil {
				return "", "", transientEvidenceError("context_cancelled", ctx.Err(), "%s", ctx.Err().Error())
			}
			// Unavailable worktrees or temporary Git failures do not prove an identity mismatch.
			if unavailableErr == nil {
				unavailableErr = rootErr
			}
			continue
		}
		actualRoot, rootErr = filepath.Abs(actualRoot)
		if rootErr != nil {
			if unavailableErr == nil {
				unavailableErr = rootErr
			}
			continue
		}
		if resolved, resolveErr := filepath.EvalSymlinks(actualRoot); resolveErr == nil {
			actualRoot = resolved
		}
		expectedRoot := candidatePath
		if resolved, resolveErr := filepath.EvalSymlinks(candidatePath); resolveErr == nil {
			expectedRoot = resolved
		}
		if !sameReviewPath(actualRoot, expectedRoot) {
			if unavailableErr == nil {
				unavailableErr = fmt.Errorf("repository root %q does not match expected %q", actualRoot, expectedRoot)
			}
			continue
		}
		remotes, remoteErr := gitRepositoryIdentities(ctx, actualRoot)
		if remoteErr != nil {
			if ctx.Err() != nil {
				return "", "", transientEvidenceError("context_cancelled", ctx.Err(), "%s", ctx.Err().Error())
			}
			if unavailableErr == nil {
				unavailableErr = remoteErr
			}
			continue
		}
		if candidate.OriginURL != "" {
			origin, parseErr := domain.ParseRepositoryIdentity(candidate.OriginURL)
			if parseErr != nil || !hasRepositoryIdentity(remotes, origin) {
				continue
			}
		}
		if !hasRepositoryIdentity(remotes, domain.RepositoryIdentity{Provider: pr.Provider, Host: pr.Host, Namespace: namespaceOf(pr.Repository), Name: nameOf(pr.Repository)}) {
			continue
		}
		matches = append(matches, struct{ root, relativePath string }{root: actualRoot, relativePath: relativePath})
	}
	switch len(matches) {
	case 0:
		if unavailableErr != nil {
			return "", "", transientEvidenceError("repository_unavailable", unavailableErr, "review evidence: tracked repository %s is unavailable (%v)", pr.Repository, unavailableErr)
		}
		return "", "", deterministicEvidenceError("repository_mismatch", "review evidence: tracked repository %s does not match registered workspace remotes", pr.Repository)
	case 1:
		return matches[0].root, matches[0].relativePath, nil
	default:
		return "", "", deterministicEvidenceError("repository_mismatch", "review evidence: repository %s matches multiple workspace repositories", pr.Repository)
	}
}

func gitRepositoryIdentities(ctx context.Context, repoRoot string) ([]domain.RepositoryIdentity, error) {
	remoteConfig, err := gitOutput(ctx, repoRoot, "config", "--local", "--no-includes", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil, err
	}
	var identities []domain.RepositoryIdentity
	for _, line := range strings.Split(strings.TrimSpace(string(remoteConfig)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		_, raw, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		identity, err := domain.ParseRepositoryIdentity(strings.TrimSpace(raw))
		if err == nil {
			identities = append(identities, identity)
		}
	}
	return identities, nil
}

func hasRepositoryIdentity(candidates []domain.RepositoryIdentity, expected domain.RepositoryIdentity) bool {
	for _, candidate := range candidates {
		if strings.EqualFold(candidate.Provider, expected.Provider) && strings.EqualFold(candidate.Host, expected.Host) &&
			strings.EqualFold(candidate.Namespace, expected.Namespace) && strings.EqualFold(candidate.Name, expected.Name) {
			return true
		}
	}
	return false
}

func namespaceOf(repository string) string {
	parts := strings.Split(repository, "/")
	if len(parts) < 2 {
		return ""
	}
	return strings.Join(parts[:len(parts)-1], "/")
}

func nameOf(repository string) string {
	parts := strings.Split(repository, "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

func gitText(ctx context.Context, repoRoot string, args ...string) (string, error) {
	output, err := gitOutput(ctx, repoRoot, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func gitOutput(ctx context.Context, repoRoot string, args ...string) ([]byte, error) {
	cmd := aoprocess.CommandContext(ctx, "git", append([]string{"-C", repoRoot}, args...)...)
	cmd.Env = reviewGitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, errors.Join(err, gitStderr(stderr))
	}
	return output, nil
}

func reviewGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+5)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "GIT_") {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_PAGER=cat")
}

func gitStderr(stderr bytes.Buffer) error {
	message := strings.TrimSpace(stderr.String())
	if message == "" {
		return nil
	}
	return errors.New(message)
}

func validGitOID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded)*2 == len(value)
}

type treeBlobEntry struct {
	Mode string
	OID  string
}

type inspectedGitTree struct {
	gitlinks   map[string]domain.ReviewEvidenceGitlink
	gitmodules *treeBlobEntry
}

func inspectGitTreeGitlinks(ctx context.Context, repoRoot, treeOID string) (inspectedGitTree, error) {
	entries, err := gitOutput(ctx, repoRoot, "ls-tree", "-r", "-z", "--full-tree", treeOID)
	if err != nil {
		return inspectedGitTree{}, transientEvidenceError("pinned_object_unavailable", err, "review evidence: inspect Git tree %s: %v", treeOID, err)
	}
	out := inspectedGitTree{
		gitlinks: make(map[string]domain.ReviewEvidenceGitlink),
	}
	nonGitlinks := make([]string, 0)
	for _, record := range bytes.Split(entries, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return inspectedGitTree{}, err
		}
		separator := bytes.IndexByte(record, '\t')
		if separator < 0 {
			return inspectedGitTree{}, deterministicEvidenceError("unsafe_tree_entry", "invalid git tree entry")
		}
		metadata := strings.Fields(string(record[:separator]))
		if len(metadata) != 3 {
			return inspectedGitTree{}, deterministicEvidenceError("unsafe_tree_entry", "invalid git tree entry metadata")
		}
		mode, objectType, oid := metadata[0], metadata[1], metadata[2]
		name := string(record[separator+1:])
		if !safeReviewTreePath(name) {
			return inspectedGitTree{}, deterministicEvidenceError("unsafe_tree_entry", "unsafe path in Git tree: %q", name)
		}
		if !validGitOID(oid) {
			return inspectedGitTree{}, deterministicEvidenceError("unsafe_tree_entry", "invalid object id in Git tree entry %q", name)
		}
		normalizedOID := strings.ToLower(oid)
		if mode == "160000" || objectType == "commit" {
			if mode != "160000" || objectType != "commit" {
				return inspectedGitTree{}, deterministicEvidenceError("gitlink_malformed", "git tree entry %q has mismatched gitlink mode %s and type %s", name, mode, objectType)
			}
			if _, exists := out.gitlinks[name]; exists {
				return inspectedGitTree{}, deterministicEvidenceError("gitlink_malformed", "duplicate gitlink entry %q in Git tree", name)
			}
			out.gitlinks[name] = domain.ReviewEvidenceGitlink{
				Path:            name,
				Mode:            "160000",
				ObjectType:      "commit",
				OID:             normalizedOID,
				ContentCaptured: false,
				Disclosure:      gitlinkNestedContentDisclosure,
			}
			continue
		}
		if objectType != "blob" || (mode != "100644" && mode != "100755" && mode != "120000") {
			return inspectedGitTree{}, deterministicEvidenceError("unsafe_tree_entry", "unsupported Git tree entry mode %s type %s for %q", mode, objectType, name)
		}
		if name == ".gitmodules" {
			if mode == "120000" {
				return inspectedGitTree{}, deterministicEvidenceError("gitmodules_invalid", "%q cannot be a symlink in pinned review evidence", name)
			}
			out.gitmodules = &treeBlobEntry{Mode: mode, OID: normalizedOID}
		}
		nonGitlinks = append(nonGitlinks, name)
	}
	if len(out.gitlinks) > 0 {
		gitlinkPaths := make([]string, 0, len(out.gitlinks))
		for path := range out.gitlinks {
			gitlinkPaths = append(gitlinkPaths, path)
		}
		sort.Strings(gitlinkPaths)
		for i := 1; i < len(gitlinkPaths); i++ {
			if strings.HasPrefix(gitlinkPaths[i], gitlinkPaths[i-1]+"/") {
				return inspectedGitTree{}, deterministicEvidenceError("gitlink_malformed", "nested gitlink %q inside %q is unsupported", gitlinkPaths[i], gitlinkPaths[i-1])
			}
		}
		for _, candidate := range nonGitlinks {
			for _, gitlinkPath := range gitlinkPaths {
				if candidate == gitlinkPath || strings.HasPrefix(candidate, gitlinkPath+"/") {
					return inspectedGitTree{}, deterministicEvidenceError("gitlink_malformed", "tree entry %q conflicts with gitlink %q", candidate, gitlinkPath)
				}
			}
		}
	}
	return out, nil
}

func comparePinnedGitlinksAndModules(baseTree, targetTree inspectedGitTree) ([]domain.ReviewEvidenceGitlink, error) {
	switch {
	case baseTree.gitmodules == nil && targetTree.gitmodules != nil:
		return nil, deterministicEvidenceError("gitmodules_modified", "\".gitmodules\" was added between pinned base and head trees; submodule configuration changes cannot be verified without authorized submodule evidence")
	case baseTree.gitmodules != nil && targetTree.gitmodules == nil:
		return nil, deterministicEvidenceError("gitmodules_modified", "\".gitmodules\" was removed between pinned base and head trees; submodule configuration changes cannot be verified without authorized submodule evidence")
	case baseTree.gitmodules != nil && targetTree.gitmodules != nil:
		if baseTree.gitmodules.Mode != targetTree.gitmodules.Mode || baseTree.gitmodules.OID != targetTree.gitmodules.OID {
			return nil, deterministicEvidenceError("gitmodules_modified", "\".gitmodules\" was modified between pinned base and head trees; submodule configuration changes cannot be verified without authorized submodule evidence")
		}
	}

	allPaths := make(map[string]struct{}, len(baseTree.gitlinks)+len(targetTree.gitlinks))
	for name := range baseTree.gitlinks {
		allPaths[name] = struct{}{}
	}
	for name := range targetTree.gitlinks {
		allPaths[name] = struct{}{}
	}
	sortedPaths := make([]string, 0, len(allPaths))
	for name := range allPaths {
		sortedPaths = append(sortedPaths, name)
	}
	sort.Strings(sortedPaths)

	unchanged := make([]domain.ReviewEvidenceGitlink, 0, len(sortedPaths))
	for _, name := range sortedPaths {
		baseEntry, inBase := baseTree.gitlinks[name]
		targetEntry, inTarget := targetTree.gitlinks[name]
		switch {
		case !inBase && inTarget:
			return nil, deterministicEvidenceError("gitlink_added", "git submodule %q (%s) was added between pinned base and head trees; nested submodule contents cannot be captured or verified without authorized submodule evidence", name, targetEntry.OID)
		case inBase && !inTarget:
			return nil, deterministicEvidenceError("gitlink_deleted", "git submodule %q (%s) was removed or moved between pinned base and head trees; submodule changes cannot be verified as opaque unchanged gitlinks", name, baseEntry.OID)
		case baseEntry.OID != targetEntry.OID:
			return nil, deterministicEvidenceError("gitlink_changed", "git submodule %q changed from %s to %s; nested submodule contents cannot be captured or verified without authorized submodule evidence", name, baseEntry.OID, targetEntry.OID)
		default:
			unchanged = append(unchanged, targetEntry)
		}
	}
	return unchanged, nil
}

func pathTargetsGitlink(candidate string, gitlinks []domain.ReviewEvidenceGitlink) bool {
	if candidate == "" || len(gitlinks) == 0 {
		return false
	}
	cleaned := path.Clean(strings.TrimPrefix(filepath.ToSlash(candidate), "/"))
	for _, g := range gitlinks {
		if cleaned == g.Path || strings.HasPrefix(cleaned, g.Path+"/") {
			return true
		}
	}
	return false
}

func validSHA256Hex(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func safeReviewTreePath(name string) bool {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return false
	}
	for _, component := range strings.Split(name, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

func digestHex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func reviewEvidenceID(plan domain.ReviewEvidencePlan) (string, error) {
	plan.EvidenceID = ""
	plan.SourceRepositoryRoot = ""
	encoded, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	return digestHex(encoded), nil
}

func sameReviewPath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}
