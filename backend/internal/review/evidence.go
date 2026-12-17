package review

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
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

type impactEvidenceManifest struct {
	ImpactDigest       string `json:"impactDigest"`
	ScopeDigest        string `json:"scopeDigest"`
	CurrentEvidenceID  string `json:"currentEvidenceId"`
	BaselineEvidenceID string `json:"baselineEvidenceId"`
	CurrentTreeSHA256  string `json:"currentTreeSha256"`
	BaselineTreeSHA256 string `json:"baselineTreeSha256"`
	DeltaPatchSHA256   string `json:"deltaPatchSha256"`
}

var errReviewEvidenceObjectUnavailable = errors.New("review evidence: ancestry commit object unavailable")

// GitReviewEvidenceStore pins review input by exact Git object ids and exposes
// a read-only, run-scoped directory to each reviewer. Git remains the only
// source of truth for source bytes: nothing here is a durable archive. The
// directories below root are ephemeral caches that Resolve rebuilds on demand
// from the pinned OIDs (verifying every digest the persisted plan carries) and
// that ReconcileEphemeral removes once no running review needs them. It never
// reads the checkout's worktree or index and never checks out a moving ref.
// File modes and hashes detect changes to a materialization, but they are not a
// process sandbox: whether a reviewer can read other host paths remains
// adapter- and prompt-dependent.
type GitReviewEvidenceStore struct{ root string }

// maxConcurrentMaterializations bounds transient disk and IO from rebuilding
// source trees, regardless of how many runs or scans ask at once.
const maxConcurrentMaterializations = 2

var (
	materializeSlots = make(chan struct{}, maxConcurrentMaterializations)
	materializeLocks sync.Map // evidence/scope key -> *sync.Mutex
)

func acquireMaterializeSlot(ctx context.Context) (func(), error) {
	select {
	case materializeSlots <- struct{}{}:
		return func() { <-materializeSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func lockMaterialization(key string) func() {
	value, _ := materializeLocks.LoadOrStore(key, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// NewGitReviewEvidenceStore creates the ephemeral materialization root below
// AO's data dir. The legacy review-evidence/sha256 tree is never read or
// written by the runtime; operators reclaim it with the documented migration.
func NewGitReviewEvidenceStore(dataDir string) *GitReviewEvidenceStore {
	return &GitReviewEvidenceStore{root: filepath.Join(dataDir, "review-evidence", "ephemeral")}
}

// pinnedSource is the exact Git identity of one review input.
type pinnedSource struct {
	repoRoot                         string
	baseSHA, targetSHA, mergeBaseSHA string
	targetTreeSHA                    string
	targetTree                       inspectedGitTree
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
		targetTree: targetTreeMeta, unchangedGitlinks: unchanged,
	}, nil
}

type sourceDigests struct {
	archive, snapshot, patch, gitlinks string
}

// stageSource materializes the pinned tree, diff and gitlink manifest into a
// fresh staging directory below root and computes the digests the persisted
// plan carries. The tar digest is streamed, so no archive is written.
func (s *GitReviewEvidenceStore) stageSource(ctx context.Context, src pinnedSource) (string, sourceDigests, error) {
	var digests sourceDigests
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return "", digests, fmt.Errorf("create review evidence root: %w", err)
	}
	stage, err := os.MkdirTemp(s.root, ".capture-")
	if err != nil {
		return "", digests, fmt.Errorf("create review evidence staging directory: %w", err)
	}
	fail := func(err error) (string, sourceDigests, error) {
		removeReviewTree(stage)
		return "", sourceDigests{}, err
	}
	snapshotPath := filepath.Join(stage, "snapshot")
	if err := materializeGitTree(ctx, src.repoRoot, src.targetTreeSHA, snapshotPath, src.targetTree.gitlinks); err != nil {
		return fail(fmt.Errorf("materialize pinned review tree: %w", err))
	}
	patchCmd := aoprocess.CommandContext(ctx, "git", "-C", src.repoRoot, "diff", "--binary", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--find-renames", src.mergeBaseSHA, src.targetSHA)
	patchFile, err := os.OpenFile(filepath.Join(stage, "patch.diff"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(fmt.Errorf("write pinned review diff: %w", err))
	}
	patchHash := sha256.New()
	var patchStderr bytes.Buffer
	patchCmd.Stdout = io.MultiWriter(patchFile, patchHash)
	patchCmd.Stderr = &patchStderr
	patchCmd.Env = reviewGitEnv()
	runErr := patchCmd.Run()
	if err := errors.Join(runErr, patchFile.Close()); err != nil {
		return fail(fmt.Errorf("review evidence: create pinned diff: %w", errors.Join(err, gitStderr(patchStderr))))
	}
	digests.patch = hex.EncodeToString(patchHash.Sum(nil))
	if len(src.unchangedGitlinks) > 0 {
		encoded, err := json.Marshal(gitlinkEvidenceManifest{Version: reviewEvidenceVersion, Gitlinks: src.unchangedGitlinks})
		if err != nil {
			return fail(fmt.Errorf("encode review gitlink manifest: %w", err))
		}
		if err := os.WriteFile(filepath.Join(stage, "gitlinks.json"), encoded, 0o600); err != nil {
			return fail(fmt.Errorf("write review gitlink manifest: %w", err))
		}
		digests.gitlinks = digestHex(encoded)
	}
	if digests.snapshot, err = hashReviewTree(snapshotPath); err != nil {
		return fail(fmt.Errorf("hash pinned review tree: %w", err))
	}
	archiveHash := sha256.New()
	if err := writeReviewTreeArchive(snapshotPath, archiveHash); err != nil {
		return fail(fmt.Errorf("digest pinned review tree: %w", err))
	}
	digests.archive = hex.EncodeToString(archiveHash.Sum(nil))
	return stage, digests, nil
}

// publish atomically makes a verified staging directory the run's read-only
// ephemeral materialization. A concurrent winner that verifies is accepted.
func (s *GitReviewEvidenceStore) publish(ctx context.Context, stage string, plan domain.ReviewEvidencePlan) error {
	if err := makeReviewEvidenceReadOnly(stage); err != nil {
		removeReviewTree(stage)
		return fmt.Errorf("make review evidence read-only: %w", err)
	}
	destination := s.evidenceDir(plan.EvidenceID)
	if err := os.Rename(stage, destination); err != nil {
		removeReviewTree(stage)
		if _, statErr := os.Stat(destination); statErr == nil {
			if _, verifyErr := s.verifyMaterialized(ctx, plan); verifyErr == nil {
				return nil
			}
		}
		return fmt.Errorf("publish review evidence %s: %w", plan.EvidenceID, err)
	}
	return nil
}

// Capture pins the provider-observed PR identity and exact Git objects before
// reviewer launch and returns the metadata plan. The pinned tree is
// materialized once as the run's ephemeral, read-only input and is rebuilt
// from the same OIDs if it is later swept; it is not a durable copy.
func (s *GitReviewEvidenceStore) Capture(ctx context.Context, request EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	if strings.TrimSpace(s.root) == "" || strings.TrimSpace(request.RunID) == "" || strings.TrimSpace(request.RunPRURL) == "" || strings.TrimSpace(request.WorkspaceRoot) == "" {
		return domain.ReviewEvidencePlan{}, deterministicEvidenceError("invalid_request", "review evidence: store, run id, run PR URL and workspace root are required")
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
	release, err := acquireMaterializeSlot(ctx)
	if err != nil {
		return domain.ReviewEvidencePlan{}, transientEvidenceError("context_cancelled", err, "%s", err.Error())
	}
	defer release()
	stage, digests, err := s.stageSource(ctx, src)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	plan := domain.ReviewEvidencePlan{
		Version: reviewEvidenceVersion, RunID: request.RunID, RunPRURL: request.RunPRURL,
		PRURL: pr.URL, Provider: pr.Provider, Host: pr.Host, Repository: pr.Repository,
		HeadRepository: request.HeadRepository, WorkspaceRepositoryPath: workspaceRepositoryPath,
		PRNumber: pr.Number, BaseSHA: src.baseSHA, MergeBaseSHA: src.mergeBaseSHA,
		TargetSHA: src.targetSHA, TargetTreeSHA: src.targetTreeSHA,
		ArchiveSHA256: digests.archive, SnapshotSHA256: digests.snapshot, PatchSHA256: digests.patch,
		GitlinksSHA256: digests.gitlinks, SourceRepositoryRoot: repoRoot,
	}
	if plan.EvidenceID, err = reviewEvidenceID(plan); err != nil {
		removeReviewTree(stage)
		return domain.ReviewEvidencePlan{}, err
	}
	if err := s.publish(ctx, stage, plan); err != nil {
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
			"review evidence: run %s was captured before ephemeral inputs and records no source repository; its legacy payload is not used, so it needs a fresh review", plan.RunID)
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

// ResolvePinned verifies the exact Git objects behind a plan, and returns its
// unchanged gitlink facts, without materializing any source.
func (s *GitReviewEvidenceStore) ResolvePinned(ctx context.Context, plan domain.ReviewEvidencePlan) (EvidenceView, error) {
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
	if len(src.unchangedGitlinks) > 0 {
		encoded, err := json.Marshal(gitlinkEvidenceManifest{Version: reviewEvidenceVersion, Gitlinks: src.unchangedGitlinks})
		if err != nil || digestHex(encoded) != plan.GitlinksSHA256 {
			return EvidenceView{}, errors.New("review evidence: gitlink facts no longer match the pinned plan")
		}
	} else if plan.GitlinksSHA256 != "" {
		return EvidenceView{}, errors.New("review evidence: gitlink facts no longer match the pinned plan")
	}
	return EvidenceView{Gitlinks: src.unchangedGitlinks}, nil
}

// Resolve returns a verified, read-only materialization for the run, rebuilding
// it from the pinned Git objects when it is absent (for example after a sweep,
// restart or crash). Missing objects or any digest mismatch is an explicit
// error; it never substitutes different source.
func (s *GitReviewEvidenceStore) Resolve(ctx context.Context, plan domain.ReviewEvidencePlan) (EvidenceView, error) {
	if err := ctx.Err(); err != nil {
		return EvidenceView{}, err
	}
	if err := validateEvidencePlan(plan); err != nil {
		return EvidenceView{}, err
	}
	if view, err := s.verifyMaterialized(ctx, plan); err == nil {
		s.touch(s.evidenceDir(plan.EvidenceID))
		return view, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return EvidenceView{}, err
	}
	unlock := lockMaterialization(plan.EvidenceID)
	defer unlock()
	if view, err := s.verifyMaterialized(ctx, plan); err == nil {
		return view, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return EvidenceView{}, err
	}
	src, err := pinnedForPlan(ctx, plan)
	if err != nil {
		return EvidenceView{}, err
	}
	release, err := acquireMaterializeSlot(ctx)
	if err != nil {
		return EvidenceView{}, err
	}
	defer release()
	stage, digests, err := s.stageSource(ctx, src)
	if err != nil {
		return EvidenceView{}, err
	}
	if digests.snapshot != plan.SnapshotSHA256 || digests.patch != plan.PatchSHA256 ||
		digests.gitlinks != plan.GitlinksSHA256 || digests.archive != plan.ArchiveSHA256 {
		removeReviewTree(stage)
		return EvidenceView{}, deterministicEvidenceError("pinned_content_mismatch", "review evidence: rebuilt source for run %s does not match the pinned digests", plan.RunID)
	}
	if err := s.publish(ctx, stage, plan); err != nil {
		return EvidenceView{}, err
	}
	return s.verifyMaterialized(ctx, plan)
}

// verifyMaterialized checks an existing ephemeral directory against the plan.
// A missing directory wraps os.ErrNotExist so Resolve can rebuild it; a present
// but changed one is an error and is never silently replaced.
func (s *GitReviewEvidenceStore) verifyMaterialized(ctx context.Context, plan domain.ReviewEvidencePlan) (EvidenceView, error) {
	if err := ctx.Err(); err != nil {
		return EvidenceView{}, err
	}
	directory := s.evidenceDir(plan.EvidenceID)
	if _, err := os.Lstat(directory); err != nil {
		return EvidenceView{}, fmt.Errorf("review evidence: ephemeral input not materialized: %w", err)
	}
	patchPath := filepath.Join(directory, "patch.diff")
	patchSHA256, err := hashFile(patchPath)
	if err != nil || patchSHA256 != plan.PatchSHA256 {
		return EvidenceView{}, errors.New("review evidence: pinned diff is missing or has changed")
	}
	snapshotPath := filepath.Join(directory, "snapshot")
	snapshotSHA256, err := hashReviewTree(snapshotPath)
	if err != nil || snapshotSHA256 != plan.SnapshotSHA256 {
		return EvidenceView{}, errors.New("review evidence: isolated source tree is missing or has changed")
	}
	gitlinks, err := verifyGitlinkManifest(directory, snapshotPath, plan.GitlinksSHA256)
	if err != nil {
		return EvidenceView{}, err
	}
	if err := checkReviewEvidenceReadOnly(directory); err != nil {
		return EvidenceView{}, err
	}
	return EvidenceView{WorkspacePath: snapshotPath, PatchPath: patchPath, Gitlinks: gitlinks}, nil
}

// touch refreshes the directory's lease so reconciliation treats a recently
// used materialization as in use by a concurrent reader.
func (s *GitReviewEvidenceStore) touch(directory string) {
	now := time.Now()
	_ = os.Chtimes(directory, now, now)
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
	selection, reason := selectImpactScope(currentView.WorkspacePath, baselineView.WorkspacePath, changedPaths, ledger)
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
	plan, reason := sealImpactPlan(selection, current, baseline, currentPlan, baselinePlan,
		currentView.WorkspacePath, baselineView.WorkspacePath, patch)
	if reason != "" {
		return domain.ReviewImpactPlan{}, reason, nil
	}
	if _, err := s.ResolveImpactScope(ctx, currentPlan, plan); err != nil {
		if ctx.Err() != nil {
			return domain.ReviewImpactPlan{}, "", ctx.Err()
		}
		return domain.ReviewImpactPlan{}, "impact_scope_unavailable", nil
	}
	return plan, "", nil
}

// ResolveImpactScope returns the read-only packet that a selected incremental
// plan sends to its reviewer. The packet holds only the selected files and
// delta, is rebuilt on demand from the exact baseline and target commits, and
// must reproduce the durable scope digest byte for byte. The sandbox receives
// this directory, never a full source tree.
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
	root := s.impactScopeDir(impact.Digest)
	if view, err := s.verifyImpactScope(current, impact, root); err == nil {
		s.touch(root)
		return view, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return EvidenceView{}, err
	}
	unlock := lockMaterialization("scope:" + impact.Digest)
	defer unlock()
	if view, err := s.verifyImpactScope(current, impact, root); err == nil {
		return view, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return EvidenceView{}, err
	}
	src, err := pinnedForPlan(ctx, current)
	if err != nil {
		return EvidenceView{}, fmt.Errorf("resolve current impact evidence: %w", err)
	}
	if _, err := gitText(ctx, src.repoRoot, "cat-file", "-e", impact.BaselineSHA+"^{commit}"); err != nil {
		return EvidenceView{}, transientEvidenceError("pinned_object_unavailable", err, "review impact scope: baseline commit %s is unavailable", impact.BaselineSHA)
	}
	release, err := acquireMaterializeSlot(ctx)
	if err != nil {
		return EvidenceView{}, err
	}
	defer release()
	if err := s.buildImpactScope(ctx, src.repoRoot, impact, root); err != nil {
		return EvidenceView{}, err
	}
	return s.verifyImpactScope(current, impact, root)
}

func (s *GitReviewEvidenceStore) buildImpactScope(ctx context.Context, repository string, impact domain.ReviewImpactPlan, destination string) error {
	parent := filepath.Join(s.root, "impact-scopes")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".scope-")
	if err != nil {
		return err
	}
	targetRoot, baselineRoot := filepath.Join(stage, "target"), filepath.Join(stage, "baseline")
	for _, dir := range []string{targetRoot, baselineRoot} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			removeReviewTree(stage)
			return err
		}
	}
	fail := func(err error) error {
		removeReviewTree(stage)
		return err
	}
	for _, file := range impact.SelectedPaths {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if !safeImpactPath(file) {
			return fail(errors.New("review impact scope: unsafe selected path"))
		}
		if err := writeImpactBlob(ctx, repository, impact.TargetSHA, targetRoot, file); err != nil {
			return fail(err)
		}
		if err := writeImpactBlob(ctx, repository, impact.BaselineSHA, baselineRoot, file); err != nil {
			return fail(err)
		}
	}
	args := make([]string, 0, 11+len(impact.SelectedPaths))
	args = append(args, "--literal-pathspecs", "diff", "--binary", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", impact.BaselineSHA, impact.TargetSHA, "--")
	args = append(args, impact.SelectedPaths...)
	patch, err := gitOutputBounded(ctx, repository, maxImpactPatchSize, args...)
	if err != nil {
		return fail(fmt.Errorf("review impact scope: rebuild delta: %w", err))
	}
	if "sha256:"+digestHex(patch) != impact.DeltaPatchSHA256 {
		return fail(deterministicEvidenceError("pinned_content_mismatch", "review impact scope: rebuilt delta does not match the durable plan"))
	}
	if err := os.WriteFile(filepath.Join(stage, "delta.patch"), patch, 0o600); err != nil {
		return fail(err)
	}
	scopeDigest, reason := impactScopeFingerprint(impact, targetRoot, baselineRoot, patch)
	if reason != "" || scopeDigest != impact.ScopeDigest {
		return fail(deterministicEvidenceError("pinned_content_mismatch", "review impact scope: rebuilt files do not match the durable digest"))
	}
	if err := makeReviewEvidenceReadOnly(stage); err != nil {
		return fail(err)
	}
	if err := os.Rename(stage, destination); err != nil {
		removeReviewTree(stage)
		if _, statErr := os.Stat(destination); statErr == nil {
			return nil // a concurrent builder won; the caller verifies it
		}
		return err
	}
	return nil
}

// writeImpactBlob copies one regular file at commit:path into root. An absent
// path is a legitimate "missing" side of the delta; anything that is not a
// plain file fails the scope.
func writeImpactBlob(ctx context.Context, repository, commit, root, file string) error {
	entry, err := gitOutputBounded(ctx, repository, 4<<10, "--literal-pathspecs", "ls-tree", "-z", commit, "--", file)
	if err != nil {
		return fmt.Errorf("review impact scope: inspect %s at %s: %w", file, commit, err)
	}
	if len(entry) == 0 {
		return nil
	}
	record := strings.TrimSuffix(string(entry), "\x00")
	separator := strings.IndexByte(record, '\t')
	if separator < 0 || record[separator+1:] != file {
		return errors.New("review impact scope: selected source is missing or is not a regular file")
	}
	meta := strings.Fields(record[:separator])
	if len(meta) != 3 || meta[1] != "blob" || (meta[0] != "100644" && meta[0] != "100755") || !validGitOID(meta[2]) {
		return errors.New("review impact scope: selected source is missing or is not a regular file")
	}
	content, err := gitOutputBounded(ctx, repository, maxImpactSelectedSize, "cat-file", "blob", meta[2])
	if err != nil {
		return fmt.Errorf("review impact scope: read %s at %s: %w", file, commit, err)
	}
	destination := filepath.Join(root, filepath.FromSlash(file))
	if !pathWithin(root, destination) {
		return errors.New("review impact scope: selected path escapes its snapshot")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	return os.WriteFile(destination, content, 0o600)
}

// verifyImpactScope checks an existing scope packet against the durable plan.
// A missing packet wraps os.ErrNotExist so the caller can rebuild it.
func (s *GitReviewEvidenceStore) verifyImpactScope(current domain.ReviewEvidencePlan, impact domain.ReviewImpactPlan, root string) (EvidenceView, error) {
	if _, err := os.Lstat(root); err != nil {
		return EvidenceView{}, fmt.Errorf("review impact scope: not materialized: %w", err)
	}
	currentPath, baselinePath, patchPath := filepath.Join(root, "target"), filepath.Join(root, "baseline"), filepath.Join(root, "delta.patch")
	patchHash, err := hashFile(patchPath)
	if err != nil || "sha256:"+patchHash != impact.DeltaPatchSHA256 {
		return EvidenceView{}, errors.New("review impact scope: selected delta is missing or changed")
	}
	patch, err := os.ReadFile(patchPath)
	if err != nil {
		return EvidenceView{}, errors.New("review impact scope: selected delta is unavailable")
	}
	scopeDigest, reason := impactScopeFingerprint(impact, currentPath, baselinePath, patch)
	if reason != "" || scopeDigest != impact.ScopeDigest {
		return EvidenceView{}, errors.New("review impact scope: selected files do not match the durable digest")
	}
	if err := verifyImpactTreePaths(currentPath, impact.SelectedPaths); err != nil {
		return EvidenceView{}, err
	}
	if err := verifyImpactTreePaths(baselinePath, impact.SelectedPaths); err != nil {
		return EvidenceView{}, err
	}
	if err := checkReviewEvidenceReadOnly(root); err != nil {
		return EvidenceView{}, err
	}
	_ = current
	return EvidenceView{WorkspacePath: currentPath, PatchPath: patchPath, BaselineWorkspacePath: baselinePath, ScopeRoot: root}, nil
}

func (s *GitReviewEvidenceStore) impactScopeDir(digest string) string {
	return filepath.Join(s.root, "impact-scopes", strings.TrimPrefix(digest, "sha256:"))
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

func verifyImpactTreePaths(root string, allowed []string) error {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, path := range allowed {
		allowedSet[path] = struct{}{}
	}
	return filepath.WalkDir(root, func(full string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return errors.New("review impact scope: selected tree contains an unsupported file")
		}
		relative, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		if _, ok := allowedSet[filepath.ToSlash(relative)]; !ok {
			return errors.New("review impact scope: selected tree contains a path outside the durable plan")
		}
		return nil
	})
}

func (s *GitReviewEvidenceStore) evidenceDir(id string) string {
	return filepath.Join(s.root, id)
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

func verifyGitlinkManifest(directory, snapshotPath, expectedSHA256 string) ([]domain.ReviewEvidenceGitlink, error) {
	manifestPath := filepath.Join(directory, "gitlinks.json")
	if expectedSHA256 == "" {
		if _, err := os.Lstat(manifestPath); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("review evidence: unexpected gitlinks manifest")
		}
		return nil, nil
	}
	if !validSHA256Hex(expectedSHA256) {
		return nil, errors.New("review evidence: persisted gitlinks digest is invalid")
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("review evidence: read gitlinks manifest: %w", err)
	}
	if digestHex(raw) != expectedSHA256 {
		return nil, errors.New("review evidence: gitlinks manifest is missing or has changed")
	}
	var manifest gitlinkEvidenceManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, errors.New("review evidence: gitlinks manifest is invalid")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("review evidence: gitlinks manifest contains trailing data")
	}
	if manifest.Version != reviewEvidenceVersion || len(manifest.Gitlinks) == 0 {
		return nil, errors.New("review evidence: gitlinks manifest is incomplete or unsupported")
	}
	for i, g := range manifest.Gitlinks {
		if !safeReviewTreePath(g.Path) || (i > 0 && manifest.Gitlinks[i-1].Path >= g.Path) {
			return nil, errors.New("review evidence: gitlinks manifest paths are invalid or unsorted")
		}
		if g.Mode != "160000" || g.ObjectType != "commit" || !validGitOID(g.OID) || g.OID != strings.ToLower(g.OID) {
			return nil, errors.New("review evidence: gitlinks manifest contains an invalid entry")
		}
		if g.ContentCaptured || g.Disclosure != gitlinkNestedContentDisclosure {
			return nil, errors.New("review evidence: gitlinks manifest disclosure is invalid")
		}
		if i > 0 && strings.HasPrefix(g.Path, manifest.Gitlinks[i-1].Path+"/") {
			return nil, errors.New("review evidence: gitlinks manifest contains nested gitlinks")
		}
		if _, err := os.Lstat(filepath.Join(snapshotPath, filepath.FromSlash(g.Path))); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("review evidence: isolated source tree unexpectedly contains gitlink path %q", g.Path)
		}
	}
	if err := filepath.WalkDir(snapshotPath, func(full string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || full == snapshotPath {
			return walkErr
		}
		rel, err := filepath.Rel(snapshotPath, full)
		if err != nil {
			return err
		}
		if pathTargetsGitlink(filepath.ToSlash(rel), manifest.Gitlinks) {
			return fmt.Errorf("review evidence: isolated source tree contains unverified path inside gitlink %q", filepath.ToSlash(rel))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return manifest.Gitlinks, nil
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

func materializeGitTree(ctx context.Context, repoRoot, treeOID, destination string, allowedGitlinks map[string]domain.ReviewEvidenceGitlink) error {
	if err := os.Mkdir(destination, 0o700); err != nil {
		return err
	}
	entries, err := gitOutput(ctx, repoRoot, "ls-tree", "-r", "-z", "--full-tree", treeOID)
	if err != nil {
		return err
	}
	for _, record := range bytes.Split(entries, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		separator := bytes.IndexByte(record, '\t')
		if separator < 0 {
			return deterministicEvidenceError("unsafe_tree_entry", "invalid git tree entry")
		}
		metadata := strings.Fields(string(record[:separator]))
		if len(metadata) != 3 {
			return deterministicEvidenceError("unsafe_tree_entry", "invalid git tree entry metadata")
		}
		mode, objectType, oid := metadata[0], metadata[1], metadata[2]
		name := string(record[separator+1:])
		if !safeReviewTreePath(name) {
			return deterministicEvidenceError("unsafe_tree_entry", "unsafe path in Git tree: %q", name)
		}
		if !validGitOID(oid) {
			return deterministicEvidenceError("unsafe_tree_entry", "invalid object id in Git tree entry %q", name)
		}
		if mode == "160000" || objectType == "commit" {
			expected, ok := allowedGitlinks[name]
			if mode != "160000" || objectType != "commit" || !ok || !strings.EqualFold(oid, expected.OID) {
				return deterministicEvidenceError("gitlink_unverified", "git submodule %q cannot be materialized from this repository; review evidence is unavailable", name)
			}
			continue
		}
		if objectType != "blob" || (mode != "100644" && mode != "100755" && mode != "120000") {
			return deterministicEvidenceError("unsafe_tree_entry", "unsupported Git tree entry mode %s type %s for %q", mode, objectType, name)
		}
		blob, err := gitOutput(ctx, repoRoot, "cat-file", "blob", oid)
		if err != nil {
			return fmt.Errorf("read pinned Git blob %s for %q: %w", oid, name, err)
		}
		full := filepath.Join(destination, filepath.FromSlash(name))
		if !pathWithin(destination, full) {
			return deterministicEvidenceError("unsafe_tree_entry", "unsafe path in Git tree: %q", name)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if mode == "120000" {
			linkTarget := string(blob)
			if !safeReviewSymlinkTarget(name, linkTarget) {
				return deterministicEvidenceError("unsafe_tree_entry", "unsafe symlink target in Git tree entry %q", name)
			}
			if err := os.Symlink(linkTarget, full); err != nil {
				return err
			}
			continue
		}
		fileMode := fs.FileMode(0o644)
		if mode == "100755" {
			fileMode = 0o755
		}
		file, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileMode)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(blob)
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
	}
	return makeReviewEvidenceReadOnly(destination)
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

func safeReviewSymlinkTarget(name, target string) bool {
	if target == "" || strings.ContainsRune(target, '\x00') || strings.Contains(target, "\\") || path.IsAbs(target) {
		return false
	}
	resolved := path.Clean(path.Join(path.Dir(name), target))
	return resolved != ".." && !strings.HasPrefix(resolved, "../") && !strings.HasPrefix(resolved, "/")
}

func writeReviewTreeArchive(root string, out io.Writer) error {
	var entries []string
	if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name != root && !entry.IsDir() {
			entries = append(entries, name)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool {
		left, _ := filepath.Rel(root, entries[i])
		right, _ := filepath.Rel(root, entries[j])
		return filepath.ToSlash(left) < filepath.ToSlash(right)
	})
	writer := tar.NewWriter(out)
	for _, name := range entries {
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return errors.Join(err, writer.Close())
		}
		info, err := os.Lstat(name)
		if err != nil {
			return errors.Join(err, writer.Close())
		}
		header := &tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode().Perm()), ModTime: time.Time{}, Format: tar.FormatPAX}
		if info.Mode()&os.ModeSymlink != 0 {
			header.Typeflag = tar.TypeSymlink
			header.Linkname, err = os.Readlink(name)
		} else if info.Mode().IsRegular() {
			header.Typeflag = tar.TypeReg
			header.Size = info.Size()
		} else {
			err = fmt.Errorf("invalid file in isolated review evidence: %s", name)
		}
		if err != nil {
			return errors.Join(err, writer.Close())
		}
		if err := writer.WriteHeader(header); err != nil {
			return errors.Join(err, writer.Close())
		}
		if header.Typeflag == tar.TypeReg {
			content, err := os.Open(name)
			if err != nil {
				return errors.Join(err, writer.Close())
			}
			_, copyErr := io.Copy(writer, content)
			closeErr := content.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return errors.Join(err, writer.Close())
			}
		}
	}
	return writer.Close()
}

func pathWithin(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func hashReviewTree(root string) (string, error) {
	var files []string
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == root {
			return nil
		}
		if !entry.IsDir() {
			files = append(files, name)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	hash := sha256.New()
	for _, name := range files {
		info, err := os.Lstat(name)
		if err != nil {
			return "", fmt.Errorf("invalid file in isolated review evidence: %s", name)
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return "", err
		}
		gitMode := "100644"
		if info.Mode()&os.ModeSymlink != 0 {
			gitMode = "120000"
		} else if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			gitMode = "100755"
		} else if !info.Mode().IsRegular() {
			return "", fmt.Errorf("unsupported file type in isolated review evidence: %s", name)
		}
		if _, err := io.WriteString(hash, filepath.ToSlash(rel)+"\x00"+gitMode+"\x00"); err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(name)
			if err != nil {
				return "", err
			}
			if _, err := io.WriteString(hash, target); err != nil {
				return "", err
			}
			_, _ = hash.Write([]byte{0})
			continue
		}
		file, err := os.Open(name)
		if err != nil {
			return "", err
		}
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return "", err
		}
		_, _ = hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func makeReviewEvidenceReadOnly(rootPath string) (retErr error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	var directories []string
	err = filepath.WalkDir(rootPath, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			directories = append(directories, name)
			return nil
		}
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		mode := fs.FileMode(0o444)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o555
		}
		rel, err := filepath.Rel(rootPath, name)
		if err != nil {
			return err
		}
		return root.Chmod(rel, mode)
	})
	if err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		rel, err := filepath.Rel(rootPath, directories[i])
		if err != nil {
			return err
		}
		if err := root.Chmod(rel, 0o555); err != nil { //nolint:gosec // Evidence directories must be read-only to reviewers.
			return err
		}
	}
	return nil
}

func checkReviewEvidenceReadOnly(root string) error {
	return filepath.WalkDir(root, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.Mode().Perm()&0o222 != 0 {
			return fmt.Errorf("review evidence: writable path detected: %s", name)
		}
		return nil
	})
}

func hashFile(filename string) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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

// removeReviewTree deletes a read-only ephemeral tree. Directories are made
// writable first (evidence is chmod 0555), and symlinks are removed, never
// followed. It is best effort; reconciliation retries on the next pass.
func removeReviewTree(root string) {
	_ = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
			_ = os.Chmod(name, 0o700) //nolint:gosec // Directories must be writable to be removed.
		}
		return nil
	})
	_ = os.RemoveAll(root)
}

// EphemeralReconcileReport summarizes one reconciliation pass.
type EphemeralReconcileReport struct {
	Removed        int
	BytesReclaimed int64
	Protected      int
}

// ReconcileEphemeral removes ephemeral materializations that no running review
// needs. Entries named by activeEvidenceIDs/activeScopeDigests, and any entry
// touched within grace (a concurrent reader, a launch whose run row is not yet
// visible, or a restart with unknown liveness), are kept. Crash leftovers in
// staging directories are removed after the same grace. It only ever deletes
// direct children of its own root and never follows symlinks.
func (s *GitReviewEvidenceStore) ReconcileEphemeral(ctx context.Context, activeEvidenceIDs, activeScopeDigests map[string]struct{}, grace time.Duration, now time.Time) (EphemeralReconcileReport, error) {
	var report EphemeralReconcileReport
	sweep := func(dir string, active map[string]struct{}) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || name == "impact-scopes" {
				continue
			}
			if _, ok := active[strings.TrimPrefix(name, "sha256:")]; ok {
				report.Protected++
				continue
			}
			info, err := entry.Info()
			if err != nil || now.Sub(info.ModTime()) < grace {
				report.Protected++
				continue
			}
			full := filepath.Join(dir, name)
			size := reviewTreeSize(full)
			removeReviewTree(full)
			if _, statErr := os.Lstat(full); statErr == nil {
				continue
			}
			report.Removed++
			report.BytesReclaimed += size
		}
		return nil
	}
	if err := sweep(s.root, activeEvidenceIDs); err != nil {
		return report, err
	}
	return report, sweep(filepath.Join(s.root, "impact-scopes"), activeScopeDigests)
}

func reviewTreeSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// RunningEvidenceRefs lists the evidence the daemon must keep for running reviews.
type RunningEvidenceRefs interface {
	ListRunningReviewEvidenceRefs(ctx context.Context) (evidenceIDs, scopeDigests []string, err error)
}

const (
	// EphemeralReconcileInterval and EphemeralGrace bound how long a finished
	// run's rebuildable input can linger on disk.
	EphemeralReconcileInterval = 5 * time.Minute
	EphemeralGrace             = 15 * time.Minute
)

// ReconcileOnce protects running reviews and recently used inputs, then removes
// every other ephemeral materialization.
func (s *GitReviewEvidenceStore) ReconcileOnce(ctx context.Context, refs RunningEvidenceRefs, now time.Time) (EphemeralReconcileReport, error) {
	ids, digests, err := refs.ListRunningReviewEvidenceRefs(ctx)
	if err != nil {
		// Unknown liveness: delete nothing.
		return EphemeralReconcileReport{}, err
	}
	activeIDs := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		activeIDs[id] = struct{}{}
	}
	activeDigests := make(map[string]struct{}, len(digests))
	for _, digest := range digests {
		activeDigests[digest] = struct{}{}
	}
	return s.ReconcileEphemeral(ctx, activeIDs, activeDigests, EphemeralGrace, now)
}

// RunEphemeralReconciler reconciles at startup (crash recovery) and then on an
// interval until ctx ends.
func (s *GitReviewEvidenceStore) RunEphemeralReconciler(ctx context.Context, refs RunningEvidenceRefs, logf func(msg string, args ...any)) {
	pass := func() {
		report, err := s.ReconcileOnce(ctx, refs, time.Now())
		if err != nil && ctx.Err() == nil {
			logf("review ephemeral input reconciliation failed", "error", err)
			return
		}
		if report.Removed > 0 {
			logf("review ephemeral inputs reclaimed", "removed", report.Removed, "bytes", report.BytesReclaimed)
		}
	}
	pass()
	ticker := time.NewTicker(EphemeralReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}
