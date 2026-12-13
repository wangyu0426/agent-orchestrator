//go:build e2e

package cli_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// isolatedSubmit runs the same request either on the host (portable CI) or,
// when explicitly opted in, from a real Codex read-only sandbox. This is
// intentionally *not* a reviewer launch; it tests the sandboxed transport and
// the real durable daemon boundary without creating a GitHub review.
func isolatedSubmit(t *testing.T, e env, workerID, runID, body, reviewID string, hostArgs []string) (string, int) {
	t.Helper()
	if os.Getenv("AO_E2E_CODEX_SANDBOX") != "1" {
		return e.run(t, hostArgs...)
	}
	args := []string{
		"sandbox", "-P", "ao-review-loopback", "--", "env",
		"AO_RUN_FILE=" + e.runFile,
		"AO_DATA_DIR=" + e.dataDir,
		"AO_PORT=" + strconv.Itoa(e.port),
		"AO_CLI_PROXY_LOOPBACK=1",
		aoBin, "review", "submit", workerID,
		"--run", runID, "--verdict", "changes_requested",
		"--body", "-", "--review-id", reviewID,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", args...)
	cmd.Env = e.environ("")
	cmd.Stdin = strings.NewReader(body)
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if ctx.Err() != nil {
		t.Fatalf("Codex sandbox submit timed out or was cancelled: %v; output=%s", ctx.Err(), out)
	}
	if err == nil {
		t.Logf("sandboxed AO review submit: exit 0\n%s", out)
		return out, 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		t.Logf("sandboxed AO review submit: exit %d\n%s", exitErr.ExitCode(), out)
		return out, exitErr.ExitCode()
	}
	t.Fatalf("launch Codex sandbox: %v; output=%s", err, out)
	return "", 1
}

// TestE2E_ReviewSubmitDurableAcrossDaemonRestart exercises the real CLI,
// daemon HTTP controller, review service, and SQLite store without posting
// to GitHub or touching another AO instance. A provider-free run with real
// local Git evidence is inserted before starting the isolated daemon.
// This is not a real TUI Reviewer acceptance test.
func TestE2E_ReviewSubmitDurableAcrossDaemonRestart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	const runID = "e2e-review-run"
	const bodyText = "Isolated review transport test: changes requested."
	const githubReviewID = "e2e-local-only-123"
	prURL := "https://github.com/example/isolated-review-test/pull/1"

	store, err := sqlitetest.Open(e.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	baseSHA, targetSHA := seedReviewEvidenceRepository(t, workspace)
	evidence := reviewcore.NewGitReviewEvidenceStore(e.dataDir)
	evidencePlan, err := evidence.Capture(ctx, reviewcore.EvidenceRequest{
		RunID: runID, RunPRURL: prURL, PRURL: prURL, WorkspaceRoot: workspace,
		Provider: "github", Host: "github.com", Repository: "example/isolated-review-test",
		HeadRepository: "example/isolated-review-test", PRNumber: 1,
		BaseSHA: baseSHA, TargetSHA: targetSHA,
		Repositories: []reviewcore.EvidenceRepository{{OriginURL: "https://github.com/example/isolated-review-test.git"}},
	})
	if err != nil {
		t.Fatalf("capture review evidence: %v", err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(e.dataDir, func(name string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				_ = os.Chmod(name, 0o700)
			} else if info, statErr := os.Lstat(name); statErr == nil && info.Mode()&os.ModeSymlink == 0 {
				_ = os.Chmod(name, 0o600)
			}
			return nil
		})
	})
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "scratch-review", Kind: domain.ProjectKindScratch,
		Path: workspace, RegisteredAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	worker, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "scratch-review", Kind: domain.KindWorker,
		Harness: domain.HarnessCodex, Mode: domain.SessionModeChat,
		HibernatedAt: &now,
		Activity:     domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		Metadata:     domain.SessionMetadata{WorkspacePath: workspace},
		CreatedAt:    now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	const reviewID = "e2e-codex-review"
	// review_runs.review_id is a foreign key to the per-worker reviewer row.
	// The test must mirror the real review lifecycle: project -> worker ->
	// reviewer -> run. Never disable SQLite foreign-key enforcement.
	if err := store.UpsertReview(ctx, domain.Review{
		ID: reviewID, SessionID: worker.ID, ProjectID: worker.ProjectID,
		Harness: domain.ReviewerCodex, InterfaceMode: domain.ReviewerInterfaceTUI,
		PRURL: prURL, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed reviewer parent: %v", err)
	}
	if err := store.InsertReviewRun(ctx, domain.ReviewRun{
		ID: runID, ReviewID: reviewID, SessionID: worker.ID, BatchID: "e2e-batch",
		Harness: domain.ReviewerCodex, PRURL: prURL,
		TargetSHA: targetSHA, Status: domain.ReviewRunRunning,
		EvidencePlan: &evidencePlan, CreatedAt: now,
	}); err != nil {
		t.Fatalf("seed review run: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reviewBody := filepath.Join(t.TempDir(), "review.md")
	if err := os.WriteFile(reviewBody, []byte(bodyText), 0o600); err != nil {
		t.Fatal(err)
	}
	submit := []string{
		"review", "submit", string(worker.ID),
		"--run", runID, "--verdict", "changes_requested",
		"--body", reviewBody, "--review-id", githubReviewID,
	}

	e.startDaemon(t)
	for attempt := 0; attempt < 2; attempt++ {
		out, code := isolatedSubmit(t, e, string(worker.ID), runID, bodyText, githubReviewID, submit)
		if code != 0 || !strings.Contains(out, "recorded changes_requested review") {
			t.Fatalf("submit %d: exit %d output %s", attempt+1, code, out)
		}
	}

	// An incompatible retry must be rejected rather than mutate a completed run.
	otherBody := filepath.Join(t.TempDir(), "conflicting-review.md")
	if err := os.WriteFile(otherBody, []byte("Different review body"), 0o600); err != nil {
		t.Fatal(err)
	}
	conflict := append([]string(nil), submit...)
	for i := 0; i < len(conflict)-1; i++ {
		if conflict[i] == "--body" {
			conflict[i+1] = otherBody
			break
		}
	}
	if out, code := e.run(t, conflict...); code == 0 {
		t.Fatalf("different review payload was accepted: %s", out)
	}

	if out, code := e.run(t, "stop"); code != 0 {
		t.Fatalf("stop scratch daemon: exit %d: %s", code, out)
	}

	// Reboot against the same temporary SQLite directory, then repeat the
	// exact result: it should be idempotent even after a process restart.
	e.startDaemon(t)
	if out, code := isolatedSubmit(t, e, string(worker.ID), runID, bodyText, githubReviewID, submit); code != 0 ||
		!strings.Contains(out, "recorded changes_requested review") {
		t.Fatalf("resubmit after restart: exit %d: %s", code, out)
	}
	if out, code := e.run(t, "stop"); code != 0 {
		t.Fatalf("second stop scratch daemon: exit %d: %s", code, out)
	}

	reopened, err := sqlite.Open(e.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, ok, err := reopened.GetReviewRun(ctx, runID)
	if err != nil || !ok {
		t.Fatalf("persisted review: ok=%v err=%v", ok, err)
	}
	if got.SessionID != worker.ID || got.PRURL != prURL ||
		got.TargetSHA != targetSHA ||
		got.Status != domain.ReviewRunComplete ||
		got.Verdict != domain.VerdictChangesRequested ||
		got.Body != bodyText || got.GithubReviewID != githubReviewID {
		t.Fatalf("persisted review differs from submitted result: %+v", got)
	}
}

func seedReviewEvidenceRepository(t *testing.T, repositoryPath string) (baseSHA, targetSHA string) {
	t.Helper()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repositoryPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=AO E2E",
			"GIT_AUTHOR_EMAIL=ao-e2e@example.invalid",
			"GIT_COMMITTER_NAME=AO E2E",
			"GIT_COMMITTER_EMAIL=ao-e2e@example.invalid",
		)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init")
	git("config", "user.name", "AO E2E")
	git("config", "user.email", "ao-e2e@example.invalid")
	git("remote", "add", "origin", "https://github.com/example/isolated-review-test.git")
	if err := os.WriteFile(filepath.Join(repositoryPath, "reviewed.txt"), []byte("base evidence\n"), 0o600); err != nil {
		t.Fatalf("write base evidence: %v", err)
	}
	git("add", "reviewed.txt")
	git("commit", "-m", "base evidence")
	baseSHA = git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repositoryPath, "reviewed.txt"), []byte("target evidence\n"), 0o600); err != nil {
		t.Fatalf("write target evidence: %v", err)
	}
	git("commit", "-am", "target evidence")
	targetSHA = git("rev-parse", "HEAD")
	return baseSHA, targetSHA
}
