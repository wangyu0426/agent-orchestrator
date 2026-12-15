// Package museremote holds the experimental contract for a remote Muse
// worker: the task envelope sent over ACP, transport outcome
// classification, SCM observation classification, and single-flight pool
// occupancy semantics.
//
// It deliberately contains no dispatch wiring and no daemon
// configuration: nothing here is registered as a harness, chat driver,
// reviewer, or routing target, and no environment variable enables it.
// The authoritative delegated lifecycle, durable journal, and admission
// belong to issue #151/#153; SCM observation belongs to the existing
// observer (#155). This package only defines how a Muse ACP transport
// and independently observed GitHub facts map onto that contract, so it
// cannot become a second lifecycle or evidence authority.
//
// The remote worker executes in its own filesystem under its own GitHub
// identity with its own native tools. ACP is communication only: AO
// sends repository identity, never local worktree paths, local MCP
// servers, or daemon credentials.
package museremote

import (
	"fmt"
	"regexp"
	"strings"
)

// Config is the contract input a future opt-in route would supply after
// owner-approved configuration exists. It is not loaded from the
// environment and enables nothing by itself.
type Config struct {
	// WorkerLogin is the expected GitHub login that authors remote
	// branches and pull requests.
	WorkerLogin string
	// Repositories is the allowlist of owner/repo slugs the remote
	// worker may be dispatched against.
	Repositories []string
}

var (
	githubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	repositoryPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// Validate enforces fail-closed contract inputs.
func (c Config) Validate() error {
	if !githubLoginPattern.MatchString(c.WorkerLogin) {
		return fmt.Errorf("invalid worker login %q: not a GitHub login", c.WorkerLogin)
	}
	if len(c.Repositories) == 0 {
		return fmt.Errorf("repository allowlist must contain at least one owner/repo")
	}
	for _, repo := range c.Repositories {
		if !repositoryPattern.MatchString(repo) {
			return fmt.Errorf("invalid repository %q: want owner/repo", repo)
		}
	}
	return nil
}

// AllowsRepository reports whether repo (owner/repo) is on the allowlist.
// GitHub slugs are case-insensitive.
func (c Config) AllowsRepository(repo string) bool {
	for _, allowed := range c.Repositories {
		if strings.EqualFold(allowed, strings.TrimSpace(repo)) {
			return true
		}
	}
	return false
}
