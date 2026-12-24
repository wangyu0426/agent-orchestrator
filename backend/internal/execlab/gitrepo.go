package execlab

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// scrubbedEnv drops every inherited GIT_* variable (GIT_DIR, GIT_WORK_TREE,
// GIT_INDEX_FILE, ...) so fixture commands stay confined to their directory.
func scrubbedEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return env
}

func git(dir string, args ...string) (string, error) {
	cmd := process.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(scrubbedEnv(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=lab", "GIT_AUTHOR_EMAIL=lab@example.invalid",
		"GIT_COMMITTER_NAME=lab", "GIT_COMMITTER_EMAIL=lab@example.invalid",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// newRepo creates a scratch repository with one commit.
func newRepo(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := git(dir, "init", "-q", "-b", "main"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("lab\n"), 0o600); err != nil {
		return err
	}
	if _, err := git(dir, "add", "README"); err != nil {
		return err
	}
	_, err := git(dir, "commit", "-q", "-m", "init")
	return err
}

// addWorktree creates a worktree on a new branch and returns its HEAD.
func addWorktree(repo, path, branch string) (string, error) {
	if _, err := git(repo, "worktree", "add", "-q", "-b", branch, path); err != nil {
		return "", err
	}
	return git(path, "rev-parse", "HEAD")
}
