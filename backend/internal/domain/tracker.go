package domain

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TrackerProvider identifies an issue-tracker provider implementation.
type TrackerProvider string

// TrackerProviderGitHub and TrackerProviderGitLab are the supported issue-tracker
// providers.
const (
	TrackerProviderGitHub TrackerProvider = "github"
	TrackerProviderGitLab TrackerProvider = "gitlab"
)

// TrackerID identifies one issue. Native is the provider's own canonical form
// ("owner/repo#123" for GitHub, "group/project#123" for GitLab) and is
// parsed by the adapter.
//
// Host is the GitLab instance host (e.g. "gitlab.example.com"). The zero value
// "" means the default host gitlab.com, so all existing call sites that
// construct TrackerID without setting Host continue to work unchanged.
type TrackerID struct {
	Provider TrackerProvider `json:"provider"`
	Native   string          `json:"native"`
	// Host is the GitLab instance host; "" means gitlab.com.
	Host string `json:"host,omitempty"`
}

// NormalizedIssueState is the cross-provider issue-state vocabulary every
// adapter must implement. The closed list is intentional — adding a value
// here is a port-level decision because every adapter must map it.
type NormalizedIssueState string

// The normalized cross-provider issue states.
const (
	IssueOpen       NormalizedIssueState = "open"
	IssueInProgress NormalizedIssueState = "in_progress"
	IssueInReview   NormalizedIssueState = "review"
	IssueDone       NormalizedIssueState = "done"
	IssueCancelled  NormalizedIssueState = "cancelled"
)

// Issue is the minimum projection every tracker can produce. Provider-specific
// metadata stays inside provider-specific code paths.
type Issue struct {
	ID        TrackerID            `json:"id"`
	Title     string               `json:"title"`
	Body      string               `json:"body"`
	State     NormalizedIssueState `json:"state"`
	URL       string               `json:"url"`
	Labels    []string             `json:"labels,omitempty"`
	Assignees []string             `json:"assignees,omitempty"`
}

// TrackerRepo identifies a repository for cross-issue queries like Tracker.List.
// Native is the provider's canonical owner/project form, e.g. "owner/repo"
// for GitHub or "group/project" for GitLab.
//
// Host is the GitLab instance host (e.g. "gitlab.example.com"). The zero value
// "" means the default host gitlab.com, so all existing call sites that
// construct TrackerRepo without setting Host continue to work unchanged.
type TrackerRepo struct {
	Provider TrackerProvider `json:"provider"`
	Native   string          `json:"native"`
	// Host is the GitLab instance host; "" means gitlab.com.
	Host string `json:"host,omitempty"`
}

// ResolveGitHubDependencyRepository returns the canonical owner/repository
// scope used by dependency resolution. A configured tracker repo takes
// precedence over the project's origin URL, matching the resolver's scan
// scope.
func ResolveGitHubDependencyRepository(repoOriginURL string, cfg TrackerIntakeConfig) (string, error) {
	provider := cfg.Provider
	if provider == "" {
		provider = InferTrackerProvider(repoOriginURL)
	}
	if provider != TrackerProviderGitHub {
		return "", fmt.Errorf("dependency roots require GitHub, project resolves to %q", provider)
	}

	native := strings.TrimSpace(cfg.Repo)
	if native == "" {
		raw := strings.TrimSpace(repoOriginURL)
		if strings.HasPrefix(raw, "git@") {
			if _, rest, ok := strings.Cut(raw, "@"); ok {
				if _, path, ok := strings.Cut(rest, ":"); ok {
					native = path
				}
			}
		} else if parsed, err := url.Parse(raw); err == nil {
			native = strings.TrimPrefix(parsed.Path, "/")
		}
		native = strings.TrimSuffix(native, ".git")
	}
	owner, repo, ok := strings.Cut(native, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(native, "# \t\n\r") {
		return "", fmt.Errorf("project has no valid GitHub repository scope")
	}
	return owner + "/" + repo, nil
}

// ListStateFilter narrows Tracker.List results by the provider's coarse
// state (open vs closed). It is intentionally NOT the 5-value normalized
// enum — finer filtering (e.g. "only in-review issues") goes through the
// Labels field of ListFilter.
type ListStateFilter string

// Coarse list-state filters for Tracker.List.
const (
	// ListAll is the zero value and returns issues in any state.
	ListAll    ListStateFilter = ""
	ListOpen   ListStateFilter = "open"
	ListClosed ListStateFilter = "closed"
)

// ListFilter is the query the Session Manager passes to Tracker.List.
// Empty / zero values mean "no filter on this dimension".
//
// Limit is an optional total-result cap. Adapters choose their own provider
// page size.
type ListFilter struct {
	State    ListStateFilter `json:"state,omitempty"`
	Labels   []string        `json:"labels,omitempty"`
	Assignee string          `json:"assignee,omitempty"`
	Limit    int             `json:"limit,omitempty"`
}

// TrackerIntakeConfig controls issue-driven worker spawning for a project.
// Enabled requires an explicit assignee eligibility rule so turning intake on
// cannot accidentally drain an entire issue backlog.
type TrackerIntakeConfig struct {
	Enabled bool `json:"enabled,omitempty"`
	// Disabled explicitly opts this project out of tracker intake even when a
	// daemon-wide default enables intake for new projects.
	Disabled bool `json:"disabled,omitempty"`
	// Provider defaults to github when Enabled is true. Supported values:
	// "github" and "gitlab".
	Provider TrackerProvider `json:"provider,omitempty" enum:"github,gitlab"`
	// Repo is the provider-native repository key ("owner/repo" for GitHub,
	// "group/project" for GitLab). When empty, the intake loop derives it from
	// the project's repo origin URL.
	Repo string `json:"repo,omitempty"`
	// Assignee narrows eligible issues to one assignee. Provider-specific values
	// such as "*" are passed through unchanged.
	Assignee string `json:"assignee,omitempty"`
	// NoPRCompletionPolicy controls whether a closed-as-completed issue with no
	// linked implementation PR can complete dependencies. Empty defaults to
	// closed_completed for opted-in intake; never requires merged PR evidence.
	NoPRCompletionPolicy TrackerNoPRCompletionPolicy `json:"noPRCompletionPolicy,omitempty" enum:"closed_completed,never"`
	// DependencyRoots opts this project into bounded GitHub sub-issue
	// reconciliation. Each root is a discovery scope and names the human account
	// to add when a descendant is ready. Roots never imply dependency edges.
	DependencyRoots []TrackerDependencyRoot `json:"dependencyRoots,omitempty"`
}

// TrackerIntakeQuotaDeferral is durable retry state for one authorized tracker
// issue whose automatic worker routes were confirmed quota-exhausted. ResetHintAt
// is an admission recheck hint; it does not establish that quota recovered.
type TrackerIntakeQuotaDeferral struct {
	ProjectID              ProjectID                  `json:"projectId"`
	IssueID                IssueID                    `json:"issueId"`
	RouteConstraints       []WorkerQuotaTarget        `json:"routeConstraints"`
	QuotaWindows           []TrackerIntakeQuotaWindow `json:"quotaWindows,omitempty"`
	Decision               string                     `json:"decision,omitempty"`
	Reason                 string                     `json:"reason"`
	ResetHintAt            time.Time                  `json:"resetHintAt,omitempty"`
	NextCheckAt            time.Time                  `json:"nextCheckAt"`
	LastQuotaObservationAt time.Time                  `json:"lastQuotaObservationAt,omitempty"`
	UpdatedAt              time.Time                  `json:"updatedAt"`
}

// TrackerIntakeQuotaWindow is the safe, normalized quota evidence retained for
// a pending issue. It contains no provider credentials or raw payloads.
type TrackerIntakeQuotaWindow struct {
	Target          WorkerQuotaTarget `json:"target"`
	BucketID        string            `json:"bucketId,omitempty"`
	ObservedAt      time.Time         `json:"observedAt,omitempty"`
	ValidUntil      time.Time         `json:"validUntil,omitempty"`
	ResetAt         time.Time         `json:"resetAt,omitempty"`
	Remaining       float64           `json:"remaining"`
	RemainingKnown  bool              `json:"remainingKnown"`
	ReserveFloor    float64           `json:"reserveFloor"`
	HasReserveFloor bool              `json:"hasReserveFloor"`
	Fresh           bool              `json:"fresh"`
	Decision        string            `json:"decision,omitempty"`
	Exhausted       bool              `json:"exhausted"`
}

// TrackerScheduledIntakeStatus is the durable lifecycle state of a one-shot
// scheduled tracker intake entry.
type TrackerScheduledIntakeStatus string

const (
	// TrackerScheduledIntakeScheduled means the entry is waiting for NotBefore
	// (or waiting for issue eligibility/dependencies/concurrency at or after NotBefore).
	TrackerScheduledIntakeScheduled TrackerScheduledIntakeStatus = "scheduled"
	// TrackerScheduledIntakePendingQuota means NotBefore passed and the issue was
	// deferred for quota recovery via the existing #110 quota deferral mechanism.
	TrackerScheduledIntakePendingQuota TrackerScheduledIntakeStatus = "pending_quota"
	// TrackerScheduledIntakeDispatched means a worker session was spawned once.
	TrackerScheduledIntakeDispatched TrackerScheduledIntakeStatus = "dispatched"
	// TrackerScheduledIntakeCancelled means the entry was cancelled by the owner
	// or closed out because the issue was closed or already has a session.
	TrackerScheduledIntakeCancelled TrackerScheduledIntakeStatus = "cancelled"
)

// IsActive reports whether the scheduled intake still governs admission for its issue.
func (s TrackerScheduledIntakeStatus) IsActive() bool {
	return s == TrackerScheduledIntakeScheduled || s == TrackerScheduledIntakePendingQuota
}

// TrackerScheduledIntake is an owner-authorized one-shot scheduled intake entry
// with an explicit not-before admission instant and optional route constraints.
// A SessionID on an active entry records an ambiguous launch hold.
type TrackerScheduledIntake struct {
	ID              string                       `json:"id"`
	ProjectID       ProjectID                    `json:"projectId"`
	IssueID         IssueID                      `json:"issueId"`
	NotBefore       time.Time                    `json:"notBefore"`
	Harness         AgentHarness                 `json:"harness,omitempty"`
	Model           string                       `json:"model,omitempty"`
	Effort          string                       `json:"effort,omitempty"`
	AllowFallback   bool                         `json:"allowFallback"`
	Status          TrackerScheduledIntakeStatus `json:"status"`
	StatusReason    string                       `json:"statusReason,omitempty"`
	SessionID       SessionID                    `json:"sessionId,omitempty"`
	CreatedAt       time.Time                    `json:"createdAt"`
	UpdatedAt       time.Time                    `json:"updatedAt"`
	LastEvaluatedAt time.Time                    `json:"lastEvaluatedAt,omitempty"`
	DispatchedAt    time.Time                    `json:"dispatchedAt,omitempty"`
	CancelledAt     time.Time                    `json:"cancelledAt,omitempty"`

	AssignmentAssignee  string `json:"assignmentAssignee,omitempty"`
	AssignmentConfirmed bool   `json:"assignmentConfirmed,omitempty"`
}

// TrackerNoPRCompletionPolicy controls whether completed issues without an
// implementation PR can satisfy dependency edges.
type TrackerNoPRCompletionPolicy string

const (
	// TrackerNoPRCompletionClosedCompleted allows a closed-as-completed issue without a linked PR to satisfy dependencies.
	TrackerNoPRCompletionClosedCompleted TrackerNoPRCompletionPolicy = "closed_completed"
	// TrackerNoPRCompletionNever requires verified merged-PR evidence for every completed dependency.
	TrackerNoPRCompletionNever TrackerNoPRCompletionPolicy = "never"
	// MaxTrackerDependencyRoots bounds opt-in root scans per project.
	MaxTrackerDependencyRoots = 20
)

// TrackerDependencyRoot opts one GitHub issue into dependency resolution and
// configures the human account used as the assignment-driven release signal.
type TrackerDependencyRoot struct {
	Issue           int    `json:"issue"`
	ReleaseAssignee string `json:"releaseAssignee"`
	// ApprovedManifestHash is the owner-approved revision of the root issue's
	// ao-dag manifest (its Manifest.Hash, 64 lowercase hex). The root body can
	// be edited by anyone with write access, so a syntactically valid manifest
	// is not authority: the scheduler runs a root only while its manifest hash
	// equals this value, and a root with no approved hash, or a different one,
	// releases and claims nothing (fail closed). Only the owner changes it, via
	// the manifest-approval operation or an owner-approved plan Apply.
	ApprovedManifestHash string `json:"approvedManifestHash,omitempty"`
}

// WithDefaults leaves the provider empty when not explicitly set so the
// caller can infer it from the project's repo origin URL at use time (see
// InferTrackerProvider). Disabled intake leaves the zero value untouched so
// empty project configs still store as NULL.
func (c TrackerIntakeConfig) WithDefaults() TrackerIntakeConfig {
	if c.Enabled && c.NoPRCompletionPolicy == "" {
		c.NoPRCompletionPolicy = TrackerNoPRCompletionClosedCompleted
	}
	return c
}

// InferTrackerProvider guesses the tracker provider from a repo origin URL.
// GitHub hosts (github.com, *.github.com, *.ghe.io) map to github; any other
// host maps to gitlab (self-managed GitLab uses arbitrary hostnames). The
// empty-string fallback is github for backward compatibility.
func InferTrackerProvider(repoURL string) TrackerProvider {
	raw := strings.TrimSpace(repoURL)
	if raw == "" {
		return TrackerProviderGitHub
	}
	// SSH form git@host:path → normalise to https://host/path
	if strings.HasPrefix(raw, "git@") {
		if _, rest, ok := strings.Cut(raw, "@"); ok {
			if host, path, ok := strings.Cut(rest, ":"); ok {
				raw = "https://" + host + "/" + path
			}
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return TrackerProviderGitHub
	}
	host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
	if host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.io") {
		return TrackerProviderGitHub
	}
	return TrackerProviderGitLab
}

// validManifestHash reports whether value is a sha256 hex digest as produced
// by dagmanifest.Manifest.Hash.
func validManifestHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' && r < 'a' || r > 'f' {
			return false
		}
	}
	return true
}

// ValidManifestHash is the exported form of validManifestHash for callers that
// accept an approval hash as input.
func ValidManifestHash(value string) bool { return validManifestHash(value) }

// ResolveDependencyRootReleaseAssignee infers the release assignee for a newly
// registered dependency root from existing project configuration, matching the
// owner registration script: use the single shared releaseAssignee from
// existing roots, or fall back to trackerIntake.assignee when no roots exist.
// Multiple distinct assignees or a missing/wildcard assignee fail closed.
func ResolveDependencyRootReleaseAssignee(intake TrackerIntakeConfig) (string, error) {
	seen := make(map[string]string)
	for _, root := range intake.DependencyRoots {
		login := strings.TrimSpace(root.ReleaseAssignee)
		if login == "" {
			continue
		}
		key := strings.ToLower(login)
		if _, ok := seen[key]; !ok {
			seen[key] = login
		}
	}
	if len(seen) > 1 {
		return "", ErrDependencyRootAssigneeAmbiguous
	}
	var assignee string
	for _, login := range seen {
		assignee = login
	}
	if assignee == "" {
		assignee = strings.TrimSpace(intake.Assignee)
	}
	if assignee == "" || assignee == "*" || strings.EqualFold(assignee, "none") || strings.ContainsAny(assignee, " \t\n\r") {
		return "", ErrDependencyRootAssigneeMissing
	}
	return assignee, nil
}

// Validate rejects accidental broad intake and unknown providers. An empty
// provider is accepted here and inferred from the repo URL at use time.
func (c TrackerIntakeConfig) Validate() error {
	if c.Enabled && c.Disabled {
		return fmt.Errorf("trackerIntake: cannot be both enabled and disabled")
	}
	seenRoots := make(map[int]bool, len(c.DependencyRoots))
	for i, root := range c.DependencyRoots {
		if root.Issue <= 0 {
			return fmt.Errorf("trackerIntake.dependencyRoots[%d].issue: must be positive", i)
		}
		if seenRoots[root.Issue] {
			return fmt.Errorf("trackerIntake.dependencyRoots[%d].issue: duplicate root %d", i, root.Issue)
		}
		seenRoots[root.Issue] = true
		if hash := root.ApprovedManifestHash; hash != "" && !validManifestHash(hash) {
			return fmt.Errorf("trackerIntake.dependencyRoots[%d].approvedManifestHash: must be 64 lowercase hex characters", i)
		}
		login := strings.TrimSpace(root.ReleaseAssignee)
		if login == "" || login != root.ReleaseAssignee || strings.ContainsAny(login, " \t\n\r") {
			return fmt.Errorf("trackerIntake.dependencyRoots[%d].releaseAssignee: GitHub login is required without whitespace", i)
		}
		assignee := strings.TrimSpace(c.Assignee)
		if assignee == "" || strings.EqualFold(assignee, "none") || assignee != "*" && !strings.EqualFold(assignee, login) {
			return fmt.Errorf("trackerIntake.dependencyRoots[%d].releaseAssignee: must match trackerIntake.assignee or use assignee=*", i)
		}
	}
	if len(c.DependencyRoots) > 0 && (!c.Enabled || c.Disabled) {
		return fmt.Errorf("trackerIntake.dependencyRoots: requires tracker intake to be explicitly enabled")
	}
	if len(c.DependencyRoots) > MaxTrackerDependencyRoots {
		return fmt.Errorf("trackerIntake.dependencyRoots: maximum is %d roots", MaxTrackerDependencyRoots)
	}
	if !c.Enabled || c.Disabled {
		return nil
	}
	if c.Provider != "" && c.Provider != TrackerProviderGitHub && c.Provider != TrackerProviderGitLab {
		return fmt.Errorf("trackerIntake.provider: unsupported provider %q", c.Provider)
	}
	if c.NoPRCompletionPolicy != "" && c.NoPRCompletionPolicy != TrackerNoPRCompletionClosedCompleted && c.NoPRCompletionPolicy != TrackerNoPRCompletionNever {
		return fmt.Errorf("trackerIntake.noPRCompletionPolicy: unsupported policy %q", c.NoPRCompletionPolicy)
	}
	if len(c.DependencyRoots) > 0 && c.Provider == TrackerProviderGitLab {
		return fmt.Errorf("trackerIntake.dependencyRoots: supported only for GitHub")
	}
	if err := validateNoWhitespaceField("trackerIntake.repo", c.Repo); err != nil {
		return err
	}
	if err := validateNoWhitespaceField("trackerIntake.assignee", c.Assignee); err != nil {
		return err
	}
	if strings.TrimSpace(c.Assignee) == "" {
		return fmt.Errorf("trackerIntake: assignee is required when enabled")
	}
	return nil
}
