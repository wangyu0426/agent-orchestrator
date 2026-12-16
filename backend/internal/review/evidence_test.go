package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

func TestGitReviewEvidencePinsObjectsAcrossWorkerAndBaseMovement(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	store := newTestGitReviewEvidenceStore(t)
	request := evidenceRequest(repo, "run-pinned", "https://github.com/acme/widget/pull/41", "acme/widget")
	plan, err := store.Capture(context.Background(), request)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if plan.BaseSHA != repo.base || plan.MergeBaseSHA != repo.base || plan.TargetSHA != repo.target {
		t.Fatalf("captured pins = base %s merge-base %s target %s; want %s/%s/%s", plan.BaseSHA, plan.MergeBaseSHA, plan.TargetSHA, repo.base, repo.base, repo.target)
	}

	// The worker edits and commits a newer head while the reviewer is running.
	gitEvidence(t, repo.path, "switch", "feature")
	writeEvidenceFile(t, repo.path, "src.go", "worker edit after review launch\n")
	workerHead := commitEvidenceTree(t, repo.path, "worker resumed")
	workerRemote := filepath.Join(filepath.Dir(repo.path), "worker-remote.git")
	gitEvidence(t, filepath.Dir(repo.path), "init", "--bare", workerRemote)
	gitEvidence(t, repo.path, "remote", "add", "worker", workerRemote)
	gitEvidence(t, repo.path, "push", "worker", "HEAD:refs/heads/feature")
	if got := gitBareEvidence(t, workerRemote, "rev-parse", "refs/heads/feature"); got != workerHead {
		t.Fatalf("pushed worker head = %s, want %s", got, workerHead)
	}
	// The PR base ref also moves, but this run remains pinned to the old base OID.
	gitEvidence(t, repo.path, "switch", "main")
	writeEvidenceFile(t, repo.path, "base-moved.txt", "new base\n")
	newBase := commitEvidenceTree(t, repo.path, "base moved")
	gitEvidence(t, repo.path, "push", "worker", "main:refs/heads/main")
	if got := gitBareEvidence(t, workerRemote, "rev-parse", "refs/heads/main"); got != newBase {
		t.Fatalf("pushed moved base = %s, want %s", got, newBase)
	}

	view, err := store.Resolve(context.Background(), plan)
	if err != nil {
		t.Fatalf("Resolve after worker/base movement: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(view.WorkspacePath, "src.go"))
	if err != nil || string(got) != "review target\n" {
		t.Fatalf("pinned source = %q err=%v; want the queued target contents", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(view.WorkspacePath, "ignored.txt")); err != nil || string(got) != "tracked but export-ignore\n" {
		t.Fatalf("source tree omitted a tracked file: %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(view.WorkspacePath, "src-link")); err != nil || string(got) != "review target\n" {
		t.Fatalf("internal symlink source = %q err=%v", got, err)
	}
	patch, err := os.ReadFile(view.PatchPath)
	if err != nil || !strings.Contains(string(patch), "review target") || strings.Contains(string(patch), "worker edit after review launch") {
		t.Fatalf("pinned diff changed with worker checkout: err=%v patch=%q", err, patch)
	}
	if plan.BaseSHA != repo.base || plan.MergeBaseSHA != repo.base || plan.TargetSHA != repo.target {
		t.Fatalf("persisted plan changed after refs moved: %+v", plan)
	}
}

func TestGitReviewEvidenceChecksBaselineAncestryAndMissingObjects(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	store := newTestGitReviewEvidenceStore(t)
	request := evidenceRequest(repo, "run-ancestry", "https://github.com/acme/widget/pull/41", "acme/widget")
	plan, err := store.Capture(context.Background(), request)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if ancestor, err := store.IsAncestor(context.Background(), repo.path, plan, repo.base); err != nil || !ancestor {
		t.Fatalf("base ancestry = %v err=%v; want true", ancestor, err)
	}

	gitEvidence(t, repo.path, "switch", "-c", "unrelated", repo.base)
	writeEvidenceFile(t, repo.path, "unrelated.go", "unrelated history\n")
	unrelated := commitEvidenceTree(t, repo.path, "unrelated commit")
	gitEvidence(t, repo.path, "switch", "feature")
	if ancestor, err := store.IsAncestor(context.Background(), repo.path, plan, unrelated); err != nil || ancestor {
		t.Fatalf("unrelated ancestry = %v err=%v; want false", ancestor, err)
	}
	if _, err := store.IsAncestor(context.Background(), repo.path, plan, strings.Repeat("f", 40)); !errors.Is(err, errReviewEvidenceObjectUnavailable) {
		t.Fatalf("missing baseline object error = %v; want missing-object failure", err)
	}
}

func TestGitReviewEvidenceBuildsAndRestoresBoundedImpactScope(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoPath, 0o700); err != nil {
		t.Fatal(err)
	}
	gitEvidence(t, repoPath, "init", "-b", "main")
	gitEvidence(t, repoPath, "config", "user.name", "Review Evidence Test")
	gitEvidence(t, repoPath, "config", "user.email", "review-evidence@example.invalid")
	gitEvidence(t, repoPath, "remote", "add", "origin", "https://github.com/acme/widget.git")
	writeEvidenceFile(t, repoPath, "pkg/helper.go", "package pkg\nfunc Adjust(value int) int { return value + 1 }\n")
	writeEvidenceFile(t, repoPath, "pkg/callee.go", "package pkg\nfunc Clamp(value int) int { return value }\n")
	writeEvidenceFile(t, repoPath, "pkg/caller.go", "package pkg\nfunc Calculate(value int) int { return Adjust(value) }\n")
	writeEvidenceFile(t, repoPath, "pkg/caller_test.go", "package pkg\nfunc TestCalculate() { _ = Calculate(1) }\n")
	writeEvidenceFile(t, repoPath, "pkg/unrelated.go", "package pkg\nfunc Unrelated() int { return 7 }\n")
	base := commitEvidenceTree(t, repoPath, "base")
	gitEvidence(t, repoPath, "switch", "-c", "feature")
	writeEvidenceFile(t, repoPath, "pkg/helper.go", "package pkg\nfunc Adjust(value int) int { return Clamp(value + 2) }\n")
	target := commitEvidenceTree(t, repoPath, "feature update")
	gitEvidence(t, repoPath, "update-ref", "refs/remotes/origin/main", base)
	gitEvidence(t, repoPath, "update-ref", "refs/remotes/origin/feature", target)

	store := newTestGitReviewEvidenceStore(t)
	baseRepo := evidenceRepo{path: repoPath, base: base, target: base}
	currentRepo := evidenceRepo{path: repoPath, base: base, target: target}
	baselineRequest := evidenceRequest(baseRepo, "baseline-run", "https://github.com/acme/widget/pull/41", "acme/widget")
	currentRequest := evidenceRequest(currentRepo, "current-run", "https://github.com/acme/widget/pull/41", "acme/widget")
	baselineEvidence, err := store.Capture(context.Background(), baselineRequest)
	if err != nil {
		t.Fatalf("capture baseline: %v", err)
	}
	currentEvidence, err := store.Capture(context.Background(), currentRequest)
	if err != nil {
		t.Fatalf("capture current: %v", err)
	}
	baselineRun := domain.ReviewRun{ID: "baseline-run", PRURL: baselineRequest.RunPRURL, TargetSHA: base,
		Status: domain.ReviewRunComplete, EvidencePlan: &baselineEvidence,
		ReviewPlan: &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFull, BaseSHA: base, MergeBaseSHA: base,
			TargetSHA: base, PolicyHash: "policy-1", CoverageOutcome: domain.ReviewPlanCoverageComplete}}
	currentRun := domain.ReviewRun{ID: "current-run", PRURL: currentRequest.RunPRURL, TargetSHA: target,
		Status: domain.ReviewRunRunning, EvidencePlan: &currentEvidence}
	impact, fallback, err := store.BuildImpactPlan(context.Background(), repoPath, currentRun, baselineRun, reviewledger.Ledger{})
	if err != nil || fallback != "" || !domain.ValidReviewImpactPlan(impact) {
		t.Fatalf("impact plan=%+v fallback=%q err=%v", impact, fallback, err)
	}
	if !slices.Contains(impact.SelectedPaths, "pkg/helper.go") || !slices.Contains(impact.SelectedPaths, "pkg/callee.go") ||
		!slices.Contains(impact.SelectedPaths, "pkg/caller.go") || !slices.Contains(impact.SelectedPaths, "pkg/caller_test.go") ||
		slices.Contains(impact.SelectedPaths, "pkg/unrelated.go") {
		t.Fatalf("unexpected impact scope: %#v", impact.SelectedPaths)
	}
	view, err := store.ResolveImpactScope(context.Background(), currentEvidence, impact)
	if err != nil {
		t.Fatalf("resolve durable impact scope: %v", err)
	}
	if view.ScopeRoot == "" || filepath.Clean(view.WorkspacePath) != filepath.Join(filepath.Clean(view.ScopeRoot), "target") ||
		filepath.Clean(view.BaselineWorkspacePath) != filepath.Join(filepath.Clean(view.ScopeRoot), "baseline") {
		t.Fatalf("impact view paths = %+v", view)
	}
	if _, err := os.Stat(filepath.Join(view.WorkspacePath, "pkg", "unrelated.go")); !os.IsNotExist(err) {
		t.Fatalf("bounded target contains an unrelated file: %v", err)
	}
	patch, err := os.ReadFile(view.PatchPath)
	if err != nil || !strings.Contains(string(patch), "Clamp(value + 2)") || strings.Contains(string(patch), "Unrelated") {
		t.Fatalf("bounded patch err=%v contents=%q", err, patch)
	}
	queueRun := currentRun
	queueRun.ReviewPlan = &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeIncremental,
		BaselineRunID: baselineRun.ID, BaselineSHA: baselineRun.TargetSHA, BaseSHA: currentEvidence.BaseSHA,
		MergeBaseSHA: currentEvidence.MergeBaseSHA, TargetSHA: currentEvidence.TargetSHA, PolicyHash: "policy-1",
		CoverageOutcome: domain.ReviewPlanCoveragePending, Impact: &impact}
	queue, err := New(Deps{Evidence: store}).reviewQueue(context.Background(), []domain.ReviewRun{queueRun})
	if err != nil || len(queue) != 1 || queue[0].SnapshotPath != view.WorkspacePath ||
		queue[0].BaselineSnapshotPath != view.BaselineWorkspacePath || queue[0].PatchPath != view.PatchPath {
		t.Fatalf("incremental review queue=%+v err=%v", queue, err)
	}
	// Recovery after a model or process switch resolves the same content-addressed input.
	restored, err := store.ResolveImpactScope(context.Background(), currentEvidence, impact)
	if err != nil || !reflect.DeepEqual(restored, view) {
		t.Fatalf("restored scope=%+v err=%v; want %+v", restored, err, view)
	}
}

func TestGitReviewEvidenceSelectsRegisteredChildRepositoryAndRejectsWrongRepo(t *testing.T) {
	workspace := t.TempDir()
	root := createEvidenceRepo(t, filepath.Join(workspace, "root"), "https://github.com/acme/root.git", "root.go")
	child := createEvidenceRepo(t, filepath.Join(workspace, "root", "modules", "widget"), "https://github.com/acme/widget.git", "widget.go")
	store := newTestGitReviewEvidenceStore(t)
	request := evidenceRequest(child, "run-child", "https://github.com/acme/widget/pull/7", "acme/widget")
	request.PRNumber = 7
	request.WorkspaceRoot = root.path
	request.Repositories = []EvidenceRepository{
		{OriginURL: "https://github.com/acme/root.git"},
		{RelativePath: "modules/widget", OriginURL: "https://github.com/acme/widget.git"},
	}
	request.HeadRepository = "contributors/widget"
	plan, err := store.Capture(context.Background(), request)
	if err != nil {
		t.Fatalf("Capture child repo: %v", err)
	}
	if plan.HeadRepository != "contributors/widget" || plan.WorkspaceRepositoryPath != "modules/widget" {
		t.Fatalf("child evidence identity = head repo %q workspace repo %q; want contributors/widget and modules/widget", plan.HeadRepository, plan.WorkspaceRepositoryPath)
	}
	view, err := store.Resolve(context.Background(), plan)
	if err != nil {
		t.Fatalf("Resolve child repo: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(view.WorkspacePath, "widget.go")); err != nil || string(got) != "review target\n" {
		t.Fatalf("child snapshot = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(view.WorkspacePath, "root.go")); !os.IsNotExist(err) {
		t.Fatalf("child snapshot contains root repository file: err=%v", err)
	}

	rootRequest := evidenceRequest(root, "run-root", "https://github.com/acme/root/pull/8", "acme/root")
	rootRequest.PRNumber = 8
	rootRequest.WorkspaceRoot = root.path
	rootRequest.Repositories = request.Repositories
	rootPlan, err := store.Capture(context.Background(), rootRequest)
	if err != nil {
		t.Fatalf("Capture second PR in workspace root: %v", err)
	}
	if rootPlan.WorkspaceRepositoryPath != "." {
		t.Fatalf("root evidence repository path = %q, want .", rootPlan.WorkspaceRepositoryPath)
	}
	engine := New(Deps{Evidence: store})
	queue, err := engine.reviewQueue(context.Background(), []domain.ReviewRun{
		{ID: "run-child", PRURL: request.RunPRURL, TargetSHA: child.target, EvidencePlan: &plan},
		{ID: "run-root", PRURL: rootRequest.RunPRURL, TargetSHA: root.target, EvidencePlan: &rootPlan},
	})
	if err != nil || len(queue) != 2 || queue[0].SnapshotPath == queue[1].SnapshotPath {
		t.Fatalf("multi-repository review queue = %+v err=%v", queue, err)
	}
	if got, err := os.ReadFile(filepath.Join(queue[1].SnapshotPath, "root.go")); err != nil || string(got) != "review target\n" {
		t.Fatalf("root snapshot for second PR = %q err=%v", got, err)
	}

	request.Repositories = request.Repositories[:1]
	request.PRURL = "https://github.com/acme/missing/pull/7"
	request.RunPRURL = request.PRURL
	request.Repository = "acme/missing"
	request.PRNumber = 7
	if _, err := store.Capture(context.Background(), request); err == nil || !strings.Contains(err.Error(), "does not match registered workspace remotes") {
		t.Fatalf("Capture wrong repository = %v, want explicit repository mismatch", err)
	}
}

func TestGitReviewEvidenceFailsClosedForUnavailableObjectsAndChangedSnapshot(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	store := newTestGitReviewEvidenceStore(t)
	request := evidenceRequest(repo, "run-missing-base", "https://github.com/acme/widget/pull/41", "acme/widget")
	request.BaseSHA = strings.Repeat("f", 40)
	if _, err := store.Capture(context.Background(), request); err == nil || !strings.Contains(err.Error(), "pinned base object") {
		t.Fatalf("Capture missing base object = %v, want explicit unavailable object", err)
	}

	request = evidenceRequest(repo, "run-missing-target", "https://github.com/acme/widget/pull/41", "acme/widget")
	request.TargetSHA = strings.Repeat("e", 40)
	if _, err := store.Capture(context.Background(), request); err == nil || !strings.Contains(err.Error(), "pinned target object") {
		t.Fatalf("Capture missing target object = %v, want explicit unavailable object", err)
	}

	request = evidenceRequest(repo, "run-mutated", "https://github.com/acme/widget/pull/41", "acme/widget")
	plan, err := store.Capture(context.Background(), request)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	view, err := store.Resolve(context.Background(), plan)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	file := filepath.Join(view.WorkspacePath, "src.go")
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("mutated reviewer source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Resolve(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "source tree is missing or has changed") {
		t.Fatalf("Resolve changed source = %v, want evidence hash failure", err)
	}
}

func TestGitReviewEvidenceRejectsInvalidRepositoryIdentity(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	request := evidenceRequest(repo, "run-wrong-pr", "https://github.com/acme/other/pull/41", "acme/widget")
	if _, err := newTestGitReviewEvidenceStore(t).Capture(context.Background(), request); err == nil {
		t.Fatal("Capture accepted a PR URL for a different repository")
	}
	request = evidenceRequest(repo, "run-missing-head-repo", "https://github.com/acme/widget/pull/41", "acme/widget")
	request.HeadRepository = ""
	if _, err := newTestGitReviewEvidenceStore(t).Capture(context.Background(), request); err == nil || !strings.Contains(err.Error(), "head repository is missing") {
		t.Fatalf("Capture missing fork identity = %v, want explicit unverifiable head repository", err)
	}
	request = evidenceRequest(repo, "run-invalid-head-repo", "https://github.com/acme/widget/pull/41", "acme/widget")
	request.HeadRepository = "../widget"
	if _, err := newTestGitReviewEvidenceStore(t).Capture(context.Background(), request); err == nil || !strings.Contains(err.Error(), "head repository is missing") {
		t.Fatalf("Capture invalid head repository = %v, want explicit identity error", err)
	}
}

func TestGitReviewEvidenceDoesNotTrustInsteadOfRemoteRewrite(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/wrong.git", "src.go")
	gitEvidence(t, repo.path, "config", "url.https://github.com/acme/widget.insteadOf", "https://github.com/acme/wrong.git")
	request := evidenceRequest(repo, "run-rewritten-remote", "https://github.com/acme/widget/pull/41", "acme/widget")
	if _, err := newTestGitReviewEvidenceStore(t).Capture(context.Background(), request); err == nil || !strings.Contains(err.Error(), "does not match registered workspace remotes") {
		t.Fatalf("Capture rewritten wrong remote = %v, want raw remote identity mismatch", err)
	}
}

func newTestGitReviewEvidenceStore(t *testing.T) *GitReviewEvidenceStore {
	t.Helper()
	dataDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dataDir, func(name string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				_ = os.Chmod(name, 0o700)
			} else if info, statErr := os.Lstat(name); statErr == nil && info.Mode()&os.ModeSymlink == 0 {
				_ = os.Chmod(name, 0o600)
			}
			return nil
		})
	})
	return NewGitReviewEvidenceStore(dataDir)
}

type evidenceRepo struct {
	path   string
	base   string
	target string
}

func createEvidenceRepo(t *testing.T, path, origin, sourceFile string) evidenceRepo {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	gitEvidence(t, path, "init", "-b", "main")
	gitEvidence(t, path, "config", "user.name", "Review Evidence Test")
	gitEvidence(t, path, "config", "user.email", "review-evidence@example.invalid")
	gitEvidence(t, path, "remote", "add", "origin", origin)
	writeEvidenceFile(t, path, ".gitattributes", "ignored.txt export-ignore\n")
	writeEvidenceFile(t, path, "ignored.txt", "tracked but export-ignore\n")
	writeEvidenceFile(t, path, sourceFile, "base\n")
	base := commitEvidenceTree(t, path, "base")
	gitEvidence(t, path, "switch", "-c", "feature")
	writeEvidenceFile(t, path, sourceFile, "review target\n")
	if err := os.Symlink(sourceFile, filepath.Join(path, "src-link")); err != nil {
		t.Fatal(err)
	}
	target := commitEvidenceTree(t, path, "review target")
	gitEvidence(t, path, "update-ref", "refs/remotes/origin/main", base)
	gitEvidence(t, path, "update-ref", "refs/remotes/origin/feature", target)
	return evidenceRepo{path: path, base: base, target: target}
}

func evidenceRequest(repo evidenceRepo, runID, prURL, repository string) EvidenceRequest {
	return EvidenceRequest{
		RunID: runID, RunPRURL: prURL, PRURL: prURL, WorkspaceRoot: repo.path,
		Provider: "github", Host: "github.com", Repository: repository, HeadRepository: repository, PRNumber: 41,
		BaseSHA: repo.base, TargetSHA: repo.target,
		Repositories: []EvidenceRepository{{OriginURL: "https://github.com/" + repository + ".git"}},
	}
}

func writeEvidenceFile(t *testing.T, root, relativePath, content string) {
	t.Helper()
	filename := filepath.Join(root, relativePath)
	if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commitEvidenceTree(t *testing.T, root, message string) string {
	t.Helper()
	gitEvidence(t, root, "add", "-A")
	gitEvidence(t, root, "commit", "-m", message)
	return gitEvidence(t, root, "rev-parse", "HEAD")
}

func gitEvidence(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func gitBareEvidence(t *testing.T, gitDir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"--git-dir", gitDir}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git --git-dir %s %v: %v\n%s", gitDir, args, err, output)
	}
	return strings.TrimSpace(string(output))
}

type gitlinkEvidenceFixture struct {
	repo    evidenceRepo
	subPath string
	subOID  string
}

func createEvidenceRepoWithGitlink(t *testing.T, path, origin, sourceFile, subPath, subOID, gitmodules string) gitlinkEvidenceFixture {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	gitEvidence(t, path, "init", "-b", "main")
	gitEvidence(t, path, "config", "user.name", "Review Evidence Test")
	gitEvidence(t, path, "config", "user.email", "review-evidence@example.invalid")
	gitEvidence(t, path, "remote", "add", "origin", origin)
	writeEvidenceFile(t, path, sourceFile, "base\n")
	if gitmodules != "" {
		writeEvidenceFile(t, path, ".gitmodules", gitmodules)
	}
	// Create an empty uninitialized mount directory and record the pinned gitlink
	// in the index without fetching or initializing the submodule repository.
	if subPath != "" && subOID != "" {
		if err := os.MkdirAll(filepath.Join(path, subPath), 0o700); err != nil {
			t.Fatal(err)
		}
		gitEvidence(t, path, "update-index", "--add", "--cacheinfo", "160000,"+subOID+","+subPath)
	}
	base := commitEvidenceTree(t, path, "base with uninitialized gitlink")
	gitEvidence(t, path, "switch", "-c", "feature")
	writeEvidenceFile(t, path, sourceFile, "review target\n")
	target := commitEvidenceTree(t, path, "source-only change leaving gitlink untouched")
	gitEvidence(t, path, "update-ref", "refs/remotes/origin/main", base)
	gitEvidence(t, path, "update-ref", "refs/remotes/origin/feature", target)
	return gitlinkEvidenceFixture{
		repo:    evidenceRepo{path: path, base: base, target: target},
		subPath: subPath,
		subOID:  subOID,
	}
}

func TestGitReviewEvidenceSupportsUnchangedUninitializedGitlinkWithoutNetwork(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "none")
	const (
		subPath    = "private/ao-cloud"
		gitmodules = "[submodule \"private/ao-cloud\"]\n\tpath = private/ao-cloud\n\turl = https://nonexistent.invalid/Untrivial-ai/ao-cloud.git\n"
	)
	subOID := strings.Repeat("12ab", 10)
	fx := createEvidenceRepoWithGitlink(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go", subPath, subOID, gitmodules)
	store := newTestGitReviewEvidenceStore(t)
	request := evidenceRequest(fx.repo, "run-gitlink", "https://github.com/acme/widget/pull/41", "acme/widget")

	plan, err := store.Capture(context.Background(), request)
	if err != nil {
		t.Fatalf("Capture with unchanged uninitialized gitlink failed: %v", err)
	}
	if len(plan.GitlinksSHA256) != 64 {
		t.Fatalf("GitlinksSHA256 = %q, want 64-char sha256 digest", plan.GitlinksSHA256)
	}
	view, err := store.Resolve(context.Background(), plan)
	if err != nil {
		t.Fatalf("Resolve with unchanged uninitialized gitlink: %v", err)
	}
	if len(view.Gitlinks) != 1 {
		t.Fatalf("view.Gitlinks = %+v, want 1 opaque entry", view.Gitlinks)
	}
	gotLink := view.Gitlinks[0]
	if gotLink.Path != subPath || gotLink.Mode != "160000" || gotLink.ObjectType != "commit" ||
		gotLink.OID != subOID || gotLink.ContentCaptured || !strings.Contains(gotLink.Disclosure, "unavailable") {
		t.Fatalf("unexpected gitlink entry = %+v", gotLink)
	}
	if _, err := os.Lstat(filepath.Join(view.WorkspacePath, subPath)); !os.IsNotExist(err) {
		t.Fatalf("submodule directory materialized inside snapshot: err=%v", err)
	}
	srcBytes, err := os.ReadFile(filepath.Join(view.WorkspacePath, "src.go"))
	if err != nil || string(srcBytes) != "review target\n" {
		t.Fatalf("snapshot src.go = %q err=%v", string(srcBytes), err)
	}

	task := ports.ReviewTask{
		RunID:        "run-gitlink",
		Evidence:     plan,
		SnapshotPath: view.WorkspacePath,
		PatchPath:    view.PatchPath,
		PRURL:        request.PRURL,
		TargetSHA:    fx.repo.target,
		Gitlinks:     view.Gitlinks,
	}
	prompt := reviewQueueText(LaunchSpec{ReviewQueue: []ports.ReviewTask{task}})
	for _, want := range []string{subPath, "160000", subOID, "Opaque unchanged gitlinks (nested submodule contents are unavailable and not captured in the snapshot; never represent them as reviewed files; if required by a clause, report incomplete/gap coverage)"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing disclosure %q:\n%s", want, prompt)
		}
	}

	// Incremental selection falls back to full when the gitlink digest differs.
	changedPlan := plan
	changedPlan.GitlinksSHA256 = strings.Repeat("9", 64)
	changedPlan.RunID = "run-baseline"
	currentRun := domain.ReviewRun{ID: "run-gitlink", PRURL: request.RunPRURL, TargetSHA: fx.repo.target, Status: domain.ReviewRunRunning, EvidencePlan: &plan}
	baselineRun := domain.ReviewRun{
		ID: "run-baseline", PRURL: request.RunPRURL, TargetSHA: fx.repo.target, Status: domain.ReviewRunComplete, EvidencePlan: &changedPlan,
		ReviewPlan: &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFull, BaseSHA: fx.repo.base, MergeBaseSHA: fx.repo.base,
			TargetSHA: fx.repo.target, PolicyHash: "policy-1", CoverageOutcome: domain.ReviewPlanCoverageComplete},
	}
	if _, fallback, err := store.BuildImpactPlan(context.Background(), fx.repo.path, currentRun, baselineRun, reviewledger.Ledger{}); err != nil || fallback != "gitlinks_changed" {
		t.Fatalf("BuildImpactPlan across changed GitlinksSHA256 fallback=%q err=%v, want gitlinks_changed", fallback, err)
	}

	// Tamper checks on persisted gitlinks.json and snapshot tree.
	gitlinksFile := filepath.Join(filepath.Dir(view.WorkspacePath), "gitlinks.json")
	origBytes, err := os.ReadFile(gitlinksFile)
	if err != nil {
		t.Fatalf("read gitlinks.json: %v", err)
	}
	var manifest gitlinkEvidenceManifest
	if err := json.Unmarshal(origBytes, &manifest); err != nil {
		t.Fatalf("unmarshal gitlinks.json: %v", err)
	}
	manifest.Gitlinks[0].OID = strings.Repeat("99cd", 10)
	tampered, _ := json.Marshal(manifest)
	_ = os.Chmod(gitlinksFile, 0o600)
	if err := os.WriteFile(gitlinksFile, tampered, 0o400); err != nil {
		t.Fatalf("write tampered gitlinks.json: %v", err)
	}
	if _, err := store.Resolve(context.Background(), plan); err == nil {
		t.Fatal("Resolve succeeded after tampering gitlinks.json")
	}
	// Restore gitlinks.json, then inject an unexpected file inside snapshot/<gitlink>.
	_ = os.Chmod(gitlinksFile, 0o600)
	if err := os.WriteFile(gitlinksFile, origBytes, 0o400); err != nil {
		t.Fatalf("restore gitlinks.json: %v", err)
	}
	_ = os.Chmod(view.WorkspacePath, 0o700)
	injectedDir := filepath.Join(view.WorkspacePath, subPath)
	if err := os.MkdirAll(injectedDir, 0o700); err != nil {
		t.Fatalf("mkdir injected gitlink path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(injectedDir, "spoof.go"), []byte("package spoof\n"), 0o600); err != nil {
		t.Fatalf("write injected gitlink file: %v", err)
	}
	if _, err := store.Resolve(context.Background(), plan); err == nil {
		t.Fatal("Resolve succeeded with fake content inside gitlink snapshot path")
	}
}

func TestGitReviewEvidenceRejectsGitlinkAndGitmodulesMutations(t *testing.T) {
	const (
		subPath    = "private/ao-cloud"
		gitmodules = "[submodule \"private/ao-cloud\"]\n\tpath = private/ao-cloud\n\turl = https://nonexistent.invalid/Untrivial-ai/ao-cloud.git\n"
	)
	subOIDBase := strings.Repeat("12ab", 10)
	subOIDNext := strings.Repeat("34cd", 10)

	cases := []struct {
		name           string
		wantReasonCode string
		mutateTarget   func(t *testing.T, root string)
	}{
		{
			name:           "changed gitlink OID",
			wantReasonCode: "gitlink_changed",
			mutateTarget: func(t *testing.T, root string) {
				gitEvidence(t, root, "update-index", "--cacheinfo", "160000,"+subOIDNext+","+subPath)
			},
		},
		{
			name:           "added gitlink",
			wantReasonCode: "gitlink_added",
			mutateTarget: func(t *testing.T, root string) {
				if err := os.MkdirAll(filepath.Join(root, "vendor/sub"), 0o700); err != nil {
					t.Fatal(err)
				}
				gitEvidence(t, root, "update-index", "--add", "--cacheinfo", "160000,"+subOIDNext+",vendor/sub")
			},
		},
		{
			name:           "deleted gitlink",
			wantReasonCode: "gitlink_deleted",
			mutateTarget: func(t *testing.T, root string) {
				gitEvidence(t, root, "rm", "--cached", subPath)
			},
		},
		{
			name:           "moved gitlink",
			wantReasonCode: "gitlink_moved",
			mutateTarget: func(t *testing.T, root string) {
				gitEvidence(t, root, "rm", "--cached", subPath)
				if err := os.MkdirAll(filepath.Join(root, "private/ao-cloud-v2"), 0o700); err != nil {
					t.Fatal(err)
				}
				gitEvidence(t, root, "update-index", "--add", "--cacheinfo", "160000,"+subOIDBase+",private/ao-cloud-v2")
			},
		},
		{
			name:           "gitmodules modified",
			wantReasonCode: "gitmodules_modified",
			mutateTarget: func(t *testing.T, root string) {
				writeEvidenceFile(t, root, ".gitmodules", gitmodules+"\tbranch = main\n")
			},
		},
		{
			name:           "gitmodules deleted",
			wantReasonCode: "gitmodules_modified",
			mutateTarget: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, ".gitmodules")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := createEvidenceRepoWithGitlink(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go", subPath, subOIDBase, gitmodules)
			tc.mutateTarget(t, fx.repo.path)
			gitEvidence(t, fx.repo.path, "add", "-A")
			gitEvidence(t, fx.repo.path, "commit", "-m", "mutate "+tc.name)
			fx.repo.target = gitEvidence(t, fx.repo.path, "rev-parse", "HEAD")
			gitEvidence(t, fx.repo.path, "update-ref", "refs/remotes/origin/feature", fx.repo.target)

			store := newTestGitReviewEvidenceStore(t)
			request := evidenceRequest(fx.repo, "run-mutate", "https://github.com/acme/widget/pull/41", "acme/widget")
			_, err := store.Capture(context.Background(), request)
			var capErr *EvidenceCaptureError
			if !errors.As(err, &capErr) {
				t.Fatalf("Capture() err = %v, want *EvidenceCaptureError", err)
			}
			if capErr.Classification != domain.EvidenceCaptureDeterministic {
				t.Fatalf("Classification = %q, want deterministic", capErr.Classification)
			}
			if tc.name == "moved gitlink" {
				if capErr.Code != "gitlink_deleted" && capErr.Code != "gitlink_added" {
					t.Fatalf("moved gitlink Code = %q, want gitlink_deleted or gitlink_added", capErr.Code)
				}
			} else if capErr.Code != tc.wantReasonCode {
				t.Fatalf("Code = %q, want %q (err=%v)", capErr.Code, tc.wantReasonCode, err)
			}
		})
	}
}

func TestGitReviewEvidenceClassifiesTransientAvailabilityVsProvenMismatch(t *testing.T) {
	t.Run("unavailable worktree classifies transient and recovers on same commit", func(t *testing.T) {
		workspace := t.TempDir()
		missingChild := filepath.Join(workspace, "modules", "widget")
		store := newTestGitReviewEvidenceStore(t)
		repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "source-widget"), "https://github.com/acme/widget.git", "widget.go")
		req := evidenceRequest(repo, "run-unavail", "https://github.com/acme/widget/pull/7", "acme/widget")
		req.PRNumber = 7
		req.WorkspaceRoot = workspace
		req.Repositories = []EvidenceRepository{
			{RelativePath: "modules/widget", OriginURL: "https://github.com/acme/widget.git"},
		}

		// Worktree directory does not exist yet -> transient repository_unavailable.
		_, err := store.Capture(context.Background(), req)
		var capErr *EvidenceCaptureError
		if !errors.As(err, &capErr) || capErr.Classification != domain.EvidenceCaptureTransient || capErr.Code != "repository_unavailable" {
			t.Fatalf("missing worktree err = %+v (%v), want transient repository_unavailable", capErr, err)
		}

		// Restore repository at the expected path and re-capture the exact same commit.
		if err := os.MkdirAll(filepath.Dir(missingChild), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(repo.path, missingChild); err != nil {
			t.Fatal(err)
		}
		plan, err := store.Capture(context.Background(), req)
		if err != nil {
			t.Fatalf("Capture after worktree became available failed: %v", err)
		}
		if plan.TargetSHA != repo.target || plan.BaseSHA != repo.base {
			t.Fatalf("recovered plan mismatch = %+v", plan)
		}
	})

	t.Run("proven remote identity mismatch classifies deterministic", func(t *testing.T) {
		repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "other-repo"), "https://github.com/acme/other.git", "other.go")
		store := newTestGitReviewEvidenceStore(t)
		req := evidenceRequest(repo, "run-mismatch", "https://github.com/acme/widget/pull/41", "acme/widget")

		_, err := store.Capture(context.Background(), req)
		var capErr *EvidenceCaptureError
		if !errors.As(err, &capErr) || capErr.Classification != domain.EvidenceCaptureDeterministic || capErr.Code != "repository_mismatch" {
			t.Fatalf("remote mismatch err = %+v (%v), want deterministic repository_mismatch", capErr, err)
		}
	})

	t.Run("shallow clone missing merge-base classifies transient and recovers when deepened", func(t *testing.T) {
		originPath := filepath.Join(t.TempDir(), "origin")
		if err := os.MkdirAll(originPath, 0o700); err != nil {
			t.Fatal(err)
		}
		gitEvidence(t, originPath, "init", "-b", "main")
		gitEvidence(t, originPath, "config", "user.name", "Review Evidence Test")
		gitEvidence(t, originPath, "config", "user.email", "review-evidence@example.invalid")
		writeEvidenceFile(t, originPath, "app.go", "v1\n")
		ancestor := commitEvidenceTree(t, originPath, "ancestor")
		writeEvidenceFile(t, originPath, "app.go", "v2\n")
		base := commitEvidenceTree(t, originPath, "base")
		gitEvidence(t, originPath, "switch", "-c", "feature", ancestor)
		writeEvidenceFile(t, originPath, "feature.go", "f1\n")
		_ = commitEvidenceTree(t, originPath, "feature 1")
		writeEvidenceFile(t, originPath, "feature.go", "f2\n")
		target := commitEvidenceTree(t, originPath, "feature 2")

		// Clone shallowly with depth=1 on main and depth=1 on feature so both commits exist
		// locally without their common ancestor.
		shallowPath := filepath.Join(t.TempDir(), "shallow")
		cmd := exec.Command("git", "clone", "--depth=1", "--branch", "main", "file://"+originPath, shallowPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shallow clone: %v\n%s", err, out)
		}
		gitEvidence(t, shallowPath, "remote", "set-url", "origin", "https://github.com/acme/widget.git")
		gitEvidence(t, shallowPath, "fetch", "--depth=1", "file://"+originPath, "feature:refs/remotes/origin/feature")

		store := newTestGitReviewEvidenceStore(t)
		req := evidenceRequest(evidenceRepo{path: shallowPath, base: base, target: target}, "run-shallow", "https://github.com/acme/widget/pull/41", "acme/widget")
		_, err := store.Capture(context.Background(), req)
		var capErr *EvidenceCaptureError
		if !errors.As(err, &capErr) || capErr.Classification != domain.EvidenceCaptureTransient || capErr.Code != "merge_base_unavailable" {
			t.Fatalf("shallow missing merge-base err = %+v (%v), want transient merge_base_unavailable", capErr, err)
		}

		// Deepening the shallow history recovers on the exact same BaseSHA/TargetSHA.
		gitEvidence(t, shallowPath, "fetch", "--unshallow", "file://"+originPath, "main", "feature")
		plan, err := store.Capture(context.Background(), req)
		if err != nil {
			t.Fatalf("Capture after unshallow failed: %v", err)
		}
		if plan.MergeBaseSHA != ancestor {
			t.Fatalf("MergeBaseSHA = %s, want %s", plan.MergeBaseSHA, ancestor)
		}
	})

	t.Run("proven unrelated histories in non-shallow repo classify deterministic", func(t *testing.T) {
		repoPath := filepath.Join(t.TempDir(), "unrelated")
		if err := os.MkdirAll(repoPath, 0o700); err != nil {
			t.Fatal(err)
		}
		gitEvidence(t, repoPath, "init", "-b", "main")
		gitEvidence(t, repoPath, "config", "user.name", "Review Evidence Test")
		gitEvidence(t, repoPath, "config", "user.email", "review-evidence@example.invalid")
		gitEvidence(t, repoPath, "remote", "add", "origin", "https://github.com/acme/widget.git")
		writeEvidenceFile(t, repoPath, "main.go", "main\n")
		base := commitEvidenceTree(t, repoPath, "base")
		gitEvidence(t, repoPath, "checkout", "--orphan", "orphan")
		writeEvidenceFile(t, repoPath, "orphan.go", "orphan\n")
		target := commitEvidenceTree(t, repoPath, "orphan")

		store := newTestGitReviewEvidenceStore(t)
		req := evidenceRequest(evidenceRepo{path: repoPath, base: base, target: target}, "run-orphan", "https://github.com/acme/widget/pull/41", "acme/widget")
		_, err := store.Capture(context.Background(), req)
		var capErr *EvidenceCaptureError
		if !errors.As(err, &capErr) || capErr.Classification != domain.EvidenceCaptureDeterministic || capErr.Code != "merge_base_unavailable" {
			t.Fatalf("unrelated orphan histories err = %+v (%v), want deterministic merge_base_unavailable", capErr, err)
		}
	})
}
