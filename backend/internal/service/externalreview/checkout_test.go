package externalreview_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/externalreview"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestGitCheckoutPreparer_DivergentBranchesAndRemoteOnlyPRHead(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Create a bare remote repository with a common ancestor, a divergent
	// main branch (baseSHA), and a remote-only PR head at refs/pull/10/head.
	remoteDir := filepath.Join(tmp, "remote.git")
	runGitTest(t, "", "init", "--bare", remoteDir)

	workDir := filepath.Join(tmp, "work")
	runGitTest(t, "", "clone", remoteDir, workDir)
	runGitTest(t, workDir, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "base.txt"), []byte("ancestor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "add", "base.txt")
	runGitTest(t, workDir, "commit", "-m", "ancestor commit")
	ancestorSHA := runGitTest(t, workDir, "rev-parse", "HEAD")

	// Branch PR off ancestor and add pr_feature.txt, pushing ONLY to refs/pull/10/head.
	runGitTest(t, workDir, "checkout", "-b", "ext-pr-branch")
	if err := os.WriteFile(filepath.Join(workDir, "pr_feature.txt"), []byte("external PR change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "add", "pr_feature.txt")
	runGitTest(t, workDir, "commit", "-m", "external PR commit")
	headSHA := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "HEAD:refs/pull/10/head")

	// Advance main so base and head have diverged.
	runGitTest(t, workDir, "checkout", "main")
	if err := os.WriteFile(filepath.Join(workDir, "main_only.txt"), []byte("unrelated main commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "add", "main_only.txt")
	runGitTest(t, workDir, "commit", "-m", "advance main")
	baseSHA := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "main")

	// 2. Create a local project clone that ONLY has main (does NOT have headSHA).
	localClone := filepath.Join(tmp, "local-project")
	runGitTest(t, "", "clone", "--no-local", "--single-branch", "--branch", "main", remoteDir, localClone)
	if err := exec.Command("git", "-C", localClone, "cat-file", "-e", headSHA+"^{commit}").Run(); err == nil {
		t.Fatalf("test setup error: local clone should not contain remote-only PR head")
	}

	// 3. Prepare isolated review checkout.
	preparer := &externalreview.GitCheckoutPreparer{DataDir: filepath.Join(tmp, "ao-data")}
	project := domain.ProjectRecord{
		ID:            "eval-lab",
		Path:          localClone,
		RepoOriginURL: remoteDir,
	}
	admission := domain.ExternalPRAdmission{
		ID:              "extrev-git-1",
		PRNumber:        10,
		ExpectedBaseSHA: baseSHA,
		ExpectedHeadSHA: headSHA,
		TargetBranch:    "main",
	}

	checkoutDir, err := preparer.PrepareReviewCheckout(ctx, project, admission)
	if err != nil {
		t.Fatalf("PrepareReviewCheckout: %v", err)
	}

	// Verify exact HEAD, pinned refs, and accurate three-dot PR diff.
	if got := runGitTest(t, checkoutDir, "rev-parse", "HEAD"); got != headSHA {
		t.Fatalf("HEAD = %s, want %s", got, headSHA)
	}
	if got := runGitTest(t, checkoutDir, "rev-parse", externalreview.ExternalReviewBaseRef); got != baseSHA {
		t.Fatalf("base ref = %s, want %s", got, baseSHA)
	}
	if got := runGitTest(t, checkoutDir, "rev-parse", externalreview.ExternalReviewMergeBaseRef); got != ancestorSHA {
		t.Fatalf("merge-base ref = %s, want %s", got, ancestorSHA)
	}
	diffFiles := runGitTest(t, checkoutDir, "diff", "--name-only", baseSHA+"..."+headSHA)
	if diffFiles != "pr_feature.txt" {
		t.Fatalf("PR diff files = %q, want %q", diffFiles, "pr_feature.txt")
	}
}

func TestGitCheckoutPreparer_FailsWhenMergeBaseCannotBeEstablished(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	repoDir := filepath.Join(tmp, "unrelated")
	runGitTest(t, "", "init", repoDir)
	runGitTest(t, repoDir, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repoDir, "add", "a.txt")
	runGitTest(t, repoDir, "commit", "-m", "main root")
	baseSHA := runGitTest(t, repoDir, "rev-parse", "HEAD")

	// Create an unrelated orphan commit with no shared merge-base.
	runGitTest(t, repoDir, "checkout", "--orphan", "orphan-pr")
	runGitTest(t, repoDir, "rm", "-rf", ".")
	if err := os.WriteFile(filepath.Join(repoDir, "b.txt"), []byte("b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repoDir, "add", "b.txt")
	runGitTest(t, repoDir, "commit", "-m", "orphan root")
	headSHA := runGitTest(t, repoDir, "rev-parse", "HEAD")

	preparer := &externalreview.GitCheckoutPreparer{DataDir: filepath.Join(tmp, "ao-data")}
	_, err := preparer.PrepareReviewCheckout(ctx, domain.ProjectRecord{
		ID:   "eval-lab",
		Path: repoDir,
	}, domain.ExternalPRAdmission{
		ID:              "extrev-orphan",
		PRNumber:        10,
		ExpectedBaseSHA: baseSHA,
		ExpectedHeadSHA: headSHA,
	})
	if err == nil || !strings.Contains(err.Error(), "merge-base") {
		t.Fatalf("PrepareReviewCheckout(unrelated histories) err = %v, want merge-base error", err)
	}
}
