package review

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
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
	if err != nil || restored != view {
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
