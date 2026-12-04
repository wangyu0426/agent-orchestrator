package externalreview

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// CheckoutPreparer provisions an isolated, review-only checkout of the exact
// admitted PR head commit. It must never create or mutate a native worker
// session, worker runtime, or worker worktree.
type CheckoutPreparer interface {
	PrepareReviewCheckout(ctx context.Context, project domain.ProjectRecord, admission domain.ExternalPRAdmission) (string, error)
}

// GitCheckoutPreparer creates a detached git checkout under
// <dataDir>/external-reviews/<admissionID>/checkout from the project's local
// repository clone or remote origin.
type GitCheckoutPreparer struct {
	DataDir string
}

// PrepareReviewCheckout checks out the exact admitted head SHA into an
// isolated review-only directory under DataDir.
func (p *GitCheckoutPreparer) PrepareReviewCheckout(ctx context.Context, project domain.ProjectRecord, admission domain.ExternalPRAdmission) (string, error) {
	if strings.TrimSpace(p.DataDir) == "" {
		return "", fmt.Errorf("external review checkout: data directory is required")
	}
	if strings.TrimSpace(admission.ID) == "" || !validSHA(admission.ExpectedHeadSHA) {
		return "", fmt.Errorf("external review checkout: admission id and full head SHA are required")
	}
	checkoutDir := filepath.Join(p.DataDir, "external-reviews", admission.ID, "checkout")
	if err := os.MkdirAll(filepath.Dir(checkoutDir), 0o700); err != nil {
		return "", fmt.Errorf("create external review checkout parent: %w", err)
	}
	source := strings.TrimSpace(project.Path)
	if source == "" {
		source = strings.TrimSpace(project.RepoOriginURL)
	}
	if source == "" {
		return "", fmt.Errorf("external review checkout: project %q has no repository path or origin", project.ID)
	}
	if _, err := os.Stat(filepath.Join(checkoutDir, ".git")); err != nil {
		if err := os.RemoveAll(checkoutDir); err != nil {
			return "", fmt.Errorf("reset external review checkout: %w", err)
		}
		if err := runGit(ctx, "", "init", checkoutDir); err != nil {
			return "", fmt.Errorf("init external review checkout: %w", err)
		}
		if err := runGit(ctx, checkoutDir, "remote", "add", "origin", source); err != nil {
			return "", fmt.Errorf("add external review origin: %w", err)
		}
	}
	// Fetch the exact reviewed commit (or PR head ref when fetching from a remote)
	// and check it out in detached HEAD mode so no local branch is fabricated.
	if err := runGit(ctx, checkoutDir, "fetch", "--depth", "1", "origin", admission.ExpectedHeadSHA); err != nil {
		prRef := fmt.Sprintf("refs/pull/%d/head", admission.PRNumber)
		if prErr := runGit(ctx, checkoutDir, "fetch", "--depth", "1", "origin", prRef); prErr != nil {
			return "", fmt.Errorf("fetch admitted commit %s: %w", admission.ExpectedHeadSHA, err)
		}
	}
	if err := runGit(ctx, checkoutDir, "checkout", "--detach", "--force", admission.ExpectedHeadSHA); err != nil {
		return "", fmt.Errorf("checkout admitted head %s: %w", admission.ExpectedHeadSHA, err)
	}
	return checkoutDir, nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
