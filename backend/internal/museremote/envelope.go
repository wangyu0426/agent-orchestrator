package museremote

import (
	"fmt"
	"regexp"
	"strings"
)

// MaxInstructionsBytes bounds one task envelope's instruction text. The
// adapter side applies its own prompt bound; AO must not hand it an
// unbounded payload.
const MaxInstructionsBytes = 64 * 1024

var (
	commitSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	// Branch names are AO-generated ownership keys for PR discovery. Keep
	// them to a conservative ref subset: no leading dash (option
	// injection), no "..", no trailing ".lock" or slash.
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// Envelope is the complete task description sent to the remote worker.
// It carries repository identity only: no local worktree path, no local
// MCP server, no daemon credential, and no reviewer/operator identity.
// The remote worker clones the repository itself, under its own GitHub
// identity, and delivers evidence as a branch and pull request.
type Envelope struct {
	// TaskID correlates the submission with AO's task/attempt lineage.
	TaskID string
	// IdempotencyKey is persisted with submission intent before dispatch
	// so a lost acknowledgement reconciles instead of resubmitting.
	IdempotencyKey string
	// Repository is the owner/repo slug; must be allowlisted in Config.
	Repository string
	// BaseRef is the branch the work is based on (e.g. "main").
	BaseRef string
	// BaseSHA pins the exact base commit the task was cut from.
	BaseSHA string
	// Branch is the AO-generated branch the remote worker must push.
	// Branch ownership is what SCM PR discovery keys on.
	Branch string
	// IssueNumber optionally links the originating issue. When set,
	// SCM reconciliation requires the observed PR to link the same
	// issue; correlation metadata alone never authorizes binding.
	IssueNumber int
	// IssueURL optionally links the originating issue for context.
	IssueURL string
	// Instructions is the task text. It must not assume any local path
	// exists on the remote side.
	Instructions string
}

// Validate checks the envelope against the contract configuration.
func (e Envelope) Validate(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(e.TaskID) == "" {
		return fmt.Errorf("task ID is required")
	}
	if strings.TrimSpace(e.IdempotencyKey) == "" {
		return fmt.Errorf("idempotency key is required")
	}
	if !repositoryPattern.MatchString(e.Repository) {
		return fmt.Errorf("invalid repository %q: want owner/repo", e.Repository)
	}
	if !cfg.AllowsRepository(e.Repository) {
		return fmt.Errorf("repository %q is not in the allowlist", e.Repository)
	}
	if strings.TrimSpace(e.BaseRef) == "" {
		return fmt.Errorf("base ref is required")
	}
	if !commitSHAPattern.MatchString(e.BaseSHA) {
		return fmt.Errorf("base SHA must be a full 40-hex commit SHA")
	}
	if !validBranch(e.Branch) {
		return fmt.Errorf("invalid branch %q", e.Branch)
	}
	if e.Branch == e.BaseRef {
		return fmt.Errorf("branch must differ from base ref %q", e.BaseRef)
	}
	if e.IssueNumber < 0 {
		return fmt.Errorf("issue number must not be negative")
	}
	if strings.TrimSpace(e.Instructions) == "" {
		return fmt.Errorf("instructions are required")
	}
	if len(e.Instructions) > MaxInstructionsBytes {
		return fmt.Errorf("instructions exceed %d bytes", MaxInstructionsBytes)
	}
	for _, field := range []struct{ name, value string }{
		{"task ID", e.TaskID},
		{"idempotency key", e.IdempotencyKey},
		{"repository", e.Repository},
		{"base ref", e.BaseRef},
		{"branch", e.Branch},
		{"issue URL", e.IssueURL},
	} {
		if looksLikeLocalPath(field.value) {
			return fmt.Errorf("%s must not be a local path: remote execution has its own filesystem", field.name)
		}
	}
	return nil
}

func validBranch(branch string) bool {
	if branch == "" || len(branch) > 255 {
		return false
	}
	if !branchPattern.MatchString(branch) {
		return false
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "//") ||
		strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".lock") {
		return false
	}
	return true
}

// looksLikeLocalPath rejects values that name a path on AO's host. Such a
// path does not exist in the remote worker's filesystem; sending it leaks
// host layout and invites action on a wrong or nonexistent tree.
func looksLikeLocalPath(value string) bool {
	v := strings.TrimSpace(value)
	if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~/") ||
		strings.HasPrefix(v, "file://") {
		return true
	}
	// Windows drive path, e.g. C:\ or C:/.
	if len(v) >= 3 && v[1] == ':' && (v[2] == '\\' || v[2] == '/') {
		return true
	}
	return false
}
