package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

func evidenceTreeStats(t *testing.T, root string) (files int, bytes int64) {
	t.Helper()
	_ = filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files++
			if info, e := entry.Info(); e == nil {
				bytes += info.Size()
			}
		}
		return nil
	})
	return files, bytes
}

func TestEphemeralEvidenceIsRebuiltFromGitAfterReconcileWithoutArchive(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	store := newTestGitReviewEvidenceStore(t)
	plan, err := store.Capture(context.Background(), evidenceRequest(repo, "run-eph", "https://github.com/acme/widget/pull/41", "acme/widget"))
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if plan.SourceRepositoryRoot == "" {
		t.Fatal("plan must record the source repository locator")
	}
	if _, err := os.Stat(filepath.Join(store.evidenceDir(plan.EvidenceID), "snapshot.tar")); !os.IsNotExist(err) {
		t.Fatalf("snapshot.tar must not be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.evidenceDir(plan.EvidenceID), "manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("durable manifest must not be written: %v", err)
	}

	// A young, inactive entry is protected by the grace window (concurrent reader).
	now := time.Now()
	report, err := store.ReconcileEphemeral(context.Background(), nil, nil, time.Hour, now)
	if err != nil || report.Removed != 0 || report.Protected == 0 {
		t.Fatalf("young entry report=%+v err=%v; want protected", report, err)
	}
	// An active run's input is kept even when old.
	report, err = store.ReconcileEphemeral(context.Background(), map[string]struct{}{plan.EvidenceID: {}}, nil, time.Hour, now.Add(48*time.Hour))
	if err != nil || report.Removed != 0 {
		t.Fatalf("active entry report=%+v err=%v; want kept", report, err)
	}
	// Inactive and old: reclaimed, and the footprint returns to zero files.
	report, err = store.ReconcileEphemeral(context.Background(), nil, nil, time.Hour, now.Add(48*time.Hour))
	if err != nil || report.Removed != 1 || report.BytesReclaimed == 0 {
		t.Fatalf("old entry report=%+v err=%v; want one removal", report, err)
	}
	if files, _ := evidenceTreeStats(t, store.root); files != 0 {
		t.Fatalf("%d files left after reconcile", files)
	}

	// Recovery rebuilds exactly the same verified input from Git.
	view, err := store.Resolve(context.Background(), plan)
	if err != nil {
		t.Fatalf("Resolve after sweep: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(view.WorkspacePath, "src.go")); err != nil || string(got) != "review target\n" {
		t.Fatalf("rebuilt source = %q err=%v", got, err)
	}
}

func TestRepeatedCapturesAndResolvesDoNotGrowFootprint(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	store := newTestGitReviewEvidenceStore(t)
	request := evidenceRequest(repo, "run-repeat", "https://github.com/acme/widget/pull/41", "acme/widget")
	plan, err := store.Capture(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	files, size := evidenceTreeStats(t, store.root)
	for i := 0; i < 5; i++ {
		again, err := store.Capture(context.Background(), request)
		if err != nil || again.EvidenceID != plan.EvidenceID {
			t.Fatalf("recapture %d: id=%s err=%v", i, again.EvidenceID, err)
		}
		if _, err := store.Resolve(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
		if f, b := evidenceTreeStats(t, store.root); f != files || b != size {
			t.Fatalf("footprint grew to %d files/%d bytes from %d/%d", f, b, files, size)
		}
	}
	// No staging leftovers.
	entries, _ := os.ReadDir(store.root)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("staging leftover %s", entry.Name())
		}
	}
}

func TestResolveFailsExplicitlyForMissingObjectsLegacyPlansAndForeignRepos(t *testing.T) {
	repo := createEvidenceRepo(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/acme/widget.git", "src.go")
	store := newTestGitReviewEvidenceStore(t)
	plan, err := store.Capture(context.Background(), evidenceRequest(repo, "run-fail", "https://github.com/acme/widget/pull/41", "acme/widget"))
	if err != nil {
		t.Fatal(err)
	}
	sweep := func() {
		if _, err := store.ReconcileEphemeral(context.Background(), nil, nil, 0, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	sweep()

	// Legacy plan with no locator: explicit recoverable failure, no fabricated input.
	legacy := plan
	legacy.SourceRepositoryRoot = ""
	if _, err := store.Resolve(context.Background(), legacy); err == nil || !strings.Contains(err.Error(), "captured before ephemeral inputs") {
		t.Fatalf("legacy plan Resolve = %v", err)
	}
	if class, code, _ := ClassifyEvidenceCaptureError(func() error { _, e := store.Resolve(context.Background(), legacy); return e }()); class != domain.EvidenceCaptureTransient || code != "source_repository_unknown" {
		t.Fatalf("classification=%s code=%s", class, code)
	}

	// A locator that points elsewhere is rejected.
	foreign := plan
	foreign.SourceRepositoryRoot = t.TempDir()
	if _, err := store.Resolve(context.Background(), foreign); err == nil {
		t.Fatal("Resolve accepted a non-repository locator")
	}

	// Pinned OID gone from the repository: explicit failure.
	other := createEvidenceRepo(t, filepath.Join(t.TempDir(), "other"), "https://github.com/acme/widget.git", "other.go")
	moved := plan
	moved.SourceRepositoryRoot = other.path
	if _, err := store.Resolve(context.Background(), moved); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("Resolve with missing objects = %v", err)
	}
	if files, _ := evidenceTreeStats(t, store.root); files != 0 {
		t.Fatalf("failed resolves left %d files", files)
	}
}

func TestImpactScopeRebuildsAfterSweepAndStagingLeftoversAreReclaimed(t *testing.T) {
	// Reuses the impact fixture through the existing test, then sweeps and re-resolves.
	repoPath := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoPath, 0o700); err != nil {
		t.Fatal(err)
	}
	gitEvidence(t, repoPath, "init", "-b", "main")
	gitEvidence(t, repoPath, "config", "user.name", "Review Evidence Test")
	gitEvidence(t, repoPath, "config", "user.email", "review-evidence@example.invalid")
	gitEvidence(t, repoPath, "remote", "add", "origin", "https://github.com/acme/widget.git")
	writeEvidenceFile(t, repoPath, "pkg/helper.go", "package pkg\nfunc Adjust(value int) int { return value + 1 }\n")
	writeEvidenceFile(t, repoPath, "pkg/caller.go", "package pkg\nfunc Calculate(value int) int { return Adjust(value) }\n")
	base := commitEvidenceTree(t, repoPath, "base")
	gitEvidence(t, repoPath, "switch", "-c", "feature")
	writeEvidenceFile(t, repoPath, "pkg/helper.go", "package pkg\nfunc Adjust(value int) int { return value + 2 }\n")
	target := commitEvidenceTree(t, repoPath, "feature")
	gitEvidence(t, repoPath, "update-ref", "refs/remotes/origin/main", base)
	gitEvidence(t, repoPath, "update-ref", "refs/remotes/origin/feature", target)
	store := newTestGitReviewEvidenceStore(t)
	pr := "https://github.com/acme/widget/pull/41"
	baseline, err := store.Capture(context.Background(), evidenceRequest(evidenceRepo{path: repoPath, base: base, target: base}, "b", pr, "acme/widget"))
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.Capture(context.Background(), evidenceRequest(evidenceRepo{path: repoPath, base: base, target: target}, "c", pr, "acme/widget"))
	if err != nil {
		t.Fatal(err)
	}
	baselineRun := domain.ReviewRun{ID: "b", PRURL: pr, TargetSHA: base, Status: domain.ReviewRunComplete, EvidencePlan: &baseline,
		ReviewPlan: &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFull, BaseSHA: base, MergeBaseSHA: base, TargetSHA: base, PolicyHash: "p", CoverageOutcome: domain.ReviewPlanCoverageComplete}}
	currentRun := domain.ReviewRun{ID: "c", PRURL: pr, TargetSHA: target, Status: domain.ReviewRunRunning, EvidencePlan: &current}
	impact, fallback, err := store.BuildImpactPlan(context.Background(), repoPath, currentRun, baselineRun, reviewledger.Ledger{})
	if err != nil || fallback != "" {
		t.Fatalf("impact=%+v fallback=%q err=%v", impact, fallback, err)
	}
	first, err := store.ResolveImpactScope(context.Background(), current, impact)
	if err != nil {
		t.Fatal(err)
	}
	// Crash leftovers in staging are reclaimed once old; the active scope is kept.
	if err := os.MkdirAll(filepath.Join(store.root, ".capture-crash", "snapshot"), 0o700); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(48 * time.Hour)
	active := map[string]struct{}{strings.TrimPrefix(impact.Digest, "sha256:"): {}}
	if _, err := store.ReconcileEphemeral(context.Background(), nil, active, time.Hour, later); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.root, ".capture-crash")); !os.IsNotExist(err) {
		t.Fatalf("staging leftover survived: %v", err)
	}
	if _, err := os.Stat(first.ScopeRoot); err != nil {
		t.Fatalf("active scope was removed: %v", err)
	}
	if _, err := store.ReconcileEphemeral(context.Background(), nil, nil, time.Hour, later); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.ScopeRoot); !os.IsNotExist(err) {
		t.Fatalf("inactive scope survived: %v", err)
	}
	rebuilt, err := store.ResolveImpactScope(context.Background(), current, impact)
	if err != nil || rebuilt.ScopeRoot != first.ScopeRoot {
		t.Fatalf("rebuilt=%+v err=%v", rebuilt, err)
	}
}
