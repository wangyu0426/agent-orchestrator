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

const (
	// ExternalReviewBaseRef is the pinned local git ref for the admitted PR base commit.
	ExternalReviewBaseRef = "refs/ao/external-review/base"
	// ExternalReviewHeadRef is the pinned local git ref for the admitted PR head commit.
	ExternalReviewHeadRef = "refs/ao/external-review/head"
	// ExternalReviewMergeBaseRef is the pinned local git ref for the verified merge-base.
	ExternalReviewMergeBaseRef = "refs/ao/external-review/merge-base"
)

// CheckoutPreparer provisions an isolated, review-only checkout of the exact
// admitted PR head commit with verified base and merge-base ancestry so the
// reviewer can compute a reliable PR diff. It must never create or mutate a
// native worker session, worker runtime, or worker worktree.
type CheckoutPreparer interface {
	PrepareReviewCheckout(ctx context.Context, project domain.ProjectRecord, admission domain.ExternalPRAdmission) (string, error)
}

// GitCheckoutPreparer creates a detached git checkout under
// <dataDir>/external-reviews/<admissionID>/checkout with full ancestry for
// both the admitted base and head commits.
type GitCheckoutPreparer struct {
	DataDir string
}

// PrepareReviewCheckout fetches the admitted base and head commits (from the
// project's local clone and/or remote origin), verifies both commits and their
// merge-base, pins local review refs, and checks out the exact admitted head
// SHA in detached HEAD mode.
func (p *GitCheckoutPreparer) PrepareReviewCheckout(ctx context.Context, project domain.ProjectRecord, admission domain.ExternalPRAdmission) (string, error) {
	if strings.TrimSpace(p.DataDir) == "" {
		return "", fmt.Errorf("external review checkout: data directory is required")
	}
	if strings.TrimSpace(admission.ID) == "" || !validSHA(admission.ExpectedBaseSHA) || !validSHA(admission.ExpectedHeadSHA) {
		return "", fmt.Errorf("external review checkout: admission id, full base SHA, and full head SHA are required")
	}
	checkoutDir := filepath.Join(p.DataDir, "external-reviews", admission.ID, "checkout")
	if err := os.MkdirAll(filepath.Dir(checkoutDir), 0o700); err != nil {
		return "", fmt.Errorf("create external review checkout parent: %w", err)
	}
	sources := resolveGitSources(ctx, project, admission)
	if len(sources) == 0 {
		return "", fmt.Errorf("external review checkout: project %q has no repository path or origin", project.ID)
	}
	if _, err := os.Stat(filepath.Join(checkoutDir, ".git")); err != nil {
		if err := os.RemoveAll(checkoutDir); err != nil {
			return "", fmt.Errorf("reset external review checkout: %w", err)
		}
		if err := runGit(ctx, "", "init", checkoutDir); err != nil {
			return "", fmt.Errorf("init external review checkout: %w", err)
		}
	}

	baseSpecs := commitFetchSpecs(admission.ExpectedBaseSHA, admission.TargetBranch, 0)
	if err := ensureCommitAvailable(ctx, checkoutDir, sources, admission.ExpectedBaseSHA, baseSpecs); err != nil {
		return "", fmt.Errorf("fetch admitted base commit %s: %w", admission.ExpectedBaseSHA, err)
	}

	headSpecs := commitFetchSpecs(admission.ExpectedHeadSHA, admission.SourceBranch, admission.PRNumber)
	if err := ensureCommitAvailable(ctx, checkoutDir, sources, admission.ExpectedHeadSHA, headSpecs); err != nil {
		return "", fmt.Errorf("fetch admitted head commit %s: %w", admission.ExpectedHeadSHA, err)
	}

	// Verify both pinned commits exist locally.
	if err := verifyCommitObject(ctx, checkoutDir, admission.ExpectedBaseSHA); err != nil {
		return "", fmt.Errorf("verify admitted base commit %s: %w", admission.ExpectedBaseSHA, err)
	}
	if err := verifyCommitObject(ctx, checkoutDir, admission.ExpectedHeadSHA); err != nil {
		return "", fmt.Errorf("verify admitted head commit %s: %w", admission.ExpectedHeadSHA, err)
	}

	// Verify merge-base is reachable so the reviewer can obtain an accurate PR diff.
	mergeBase, err := computeMergeBase(ctx, checkoutDir, admission.ExpectedBaseSHA, admission.ExpectedHeadSHA)
	if err != nil {
		// Attempt deeper history fetch across sources in case a source was shallow.
		for _, src := range sources {
			_ = runGit(ctx, checkoutDir, "fetch", "--no-tags", src, "+refs/heads/*:refs/remotes/ao-src/*")
			if admission.PRNumber > 0 {
				_ = runGit(ctx, checkoutDir, "fetch", "--no-tags", src, fmt.Sprintf("refs/pull/%d/head", admission.PRNumber))
			}
		}
		mergeBase, err = computeMergeBase(ctx, checkoutDir, admission.ExpectedBaseSHA, admission.ExpectedHeadSHA)
		if err != nil {
			return "", fmt.Errorf("establish PR diff merge-base between %s and %s: %w", admission.ExpectedBaseSHA, admission.ExpectedHeadSHA, err)
		}
	}

	if err := runGit(ctx, checkoutDir, "update-ref", ExternalReviewBaseRef, admission.ExpectedBaseSHA); err != nil {
		return "", fmt.Errorf("pin external review base ref: %w", err)
	}
	if err := runGit(ctx, checkoutDir, "update-ref", ExternalReviewHeadRef, admission.ExpectedHeadSHA); err != nil {
		return "", fmt.Errorf("pin external review head ref: %w", err)
	}
	if err := runGit(ctx, checkoutDir, "update-ref", ExternalReviewMergeBaseRef, mergeBase); err != nil {
		return "", fmt.Errorf("pin external review merge-base ref: %w", err)
	}

	if err := runGit(ctx, checkoutDir, "checkout", "--detach", "--force", admission.ExpectedHeadSHA); err != nil {
		return "", fmt.Errorf("checkout admitted head %s: %w", admission.ExpectedHeadSHA, err)
	}
	actualHead, err := runGitOutput(ctx, checkoutDir, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(actualHead, admission.ExpectedHeadSHA) {
		return "", fmt.Errorf("verify checked-out HEAD: got %q, want %s (%v)", actualHead, admission.ExpectedHeadSHA, err)
	}
	if _, err := runGitOutput(ctx, checkoutDir, "diff", "--stat", mergeBase+".."+admission.ExpectedHeadSHA); err != nil {
		return "", fmt.Errorf("verify PR diff %s..%s: %w", mergeBase, admission.ExpectedHeadSHA, err)
	}
	return checkoutDir, nil
}

func resolveGitSources(ctx context.Context, project domain.ProjectRecord, admission domain.ExternalPRAdmission) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 4)
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if _, ok := seen[raw]; ok {
			return
		}
		seen[raw] = struct{}{}
		out = append(out, raw)
	}
	localPath := strings.TrimSpace(project.Path)
	if localPath != "" {
		if info, err := os.Stat(localPath); err == nil && info.IsDir() {
			add(localPath)
			if originURL, err := runGitOutput(ctx, localPath, "remote", "get-url", "origin"); err == nil {
				add(originURL)
			}
		}
	}
	add(project.RepoOriginURL)
	add(project.Config.CanonicalRepoURL)
	if len(out) == 0 && admission.Host != "" && admission.Repo != "" {
		add(fmt.Sprintf("https://%s/%s.git", admission.Host, admission.Repo))
	}
	return out
}

func commitFetchSpecs(sha, branch string, prNumber int) []string {
	specs := []string{sha}
	if prNumber > 0 {
		specs = append(specs, fmt.Sprintf("refs/pull/%d/head", prNumber))
	}
	if b := strings.TrimSpace(branch); b != "" {
		specs = append(specs, "refs/heads/"+b)
	}
	return specs
}

func ensureCommitAvailable(ctx context.Context, checkoutDir string, sources []string, sha string, specs []string) error {
	if verifyCommitObject(ctx, checkoutDir, sha) == nil {
		return nil
	}
	var lastErr error
	for _, src := range sources {
		for _, spec := range specs {
			if err := runGit(ctx, checkoutDir, "fetch", "--no-tags", src, spec); err != nil {
				lastErr = err
				continue
			}
			if verifyCommitObject(ctx, checkoutDir, sha) == nil {
				return nil
			}
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("commit %s not found in any configured repository source", sha)
}

func verifyCommitObject(ctx context.Context, checkoutDir, sha string) error {
	resolved, err := runGitOutput(ctx, checkoutDir, "rev-parse", "--verify", sha+"^{commit}")
	if err != nil {
		return err
	}
	if !strings.EqualFold(resolved, sha) {
		return fmt.Errorf("resolved %q does not match expected %s", resolved, sha)
	}
	return nil
}

func computeMergeBase(ctx context.Context, checkoutDir, baseSHA, headSHA string) (string, error) {
	out, err := runGitOutput(ctx, checkoutDir, "merge-base", baseSHA, headSHA)
	if err != nil {
		return "", err
	}
	if !validSHA(out) {
		return "", fmt.Errorf("unexpected merge-base %q", out)
	}
	return strings.ToLower(out), nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	_, err := runGitOutput(ctx, dir, args...)
	return err
}

func runGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, trimmed)
	}
	return trimmed, nil
}
