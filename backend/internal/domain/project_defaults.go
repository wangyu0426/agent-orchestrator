package domain

import "strings"

// DefaultAutoReviewRoundLimit bounds completed automatic verdicts per PR when
// no daemon, project, or per-PR owner override is configured.
const DefaultAutoReviewRoundLimit = 3

// ProjectDefaults holds daemon-wide default settings inherited by projects when
// a project leaves the corresponding field unset. Secrets and account bindings
// never live here and are never copied into per-project config.
type ProjectDefaults struct {
	// WorkspaceRoot is the approved parent directory used when bootstrapping a
	// remote repository without an explicit destination parent.
	WorkspaceRoot string
	// WorkerAgent is the default worker harness when neither project config nor
	// global worker quota primary specifies one.
	WorkerAgent AgentHarness
	// WorkerPermissions is the daemon-wide default approval policy for worker
	// sessions when neither per-spawn nor project/role config sets one.
	WorkerPermissions PermissionMode
	// WorkerSandbox is the daemon-wide default sandbox/access policy for worker
	// sessions when neither per-spawn nor project/role config sets one.
	WorkerSandbox SandboxMode
	// OrchestratorAgent is the default orchestrator harness when neither project
	// config nor global orchestrator quota primary specifies one.
	OrchestratorAgent AgentHarness
	// Reviewers is the default reviewer list when neither project config nor
	// global reviewer quota primary specifies one.
	Reviewers []ReviewerConfig
	// AutoReview is the daemon-wide default for automatic PR review on new
	// worker sessions. AutoReviewSet distinguishes an explicit daemon setting
	// from unset.
	AutoReview    bool
	AutoReviewSet bool
	// AutoReviewRoundLimit is the daemon-wide per-PR automatic review cap.
	// Zero in manually constructed configs uses DefaultAutoReviewRoundLimit.
	AutoReviewRoundLimit int
	// TrackerIntakeEnabled is the daemon-wide default for per-project tracker
	// intake when a project does not explicitly enable or disable it.
	// Still gated by the daemon-wide AO_TRACKER_INTAKE kill switch.
	TrackerIntakeEnabled  bool
	TrackerIntakeSet      bool
	TrackerIntakeProvider TrackerProvider
	TrackerIntakeAssignee string
}

// EffectiveAutoReviewRoundLimit resolves pull request, project, and global
// policy in that order and reports the winning source.
func (c ProjectConfig) EffectiveAutoReviewRoundLimit(defaults ProjectDefaults, pullRequestOverride *int) (int, string) {
	if pullRequestOverride != nil {
		return *pullRequestOverride, "pull_request"
	}
	if c.AutoReviewRoundLimit != nil {
		return *c.AutoReviewRoundLimit, "project"
	}
	if defaults.AutoReviewRoundLimit > 0 {
		return defaults.AutoReviewRoundLimit, "global"
	}
	return DefaultAutoReviewRoundLimit, "default"
}

// EffectiveAutoReview resolves the effective auto-review setting for a project
// and reports its precedence source ("project", "global", or "default").
func (c ProjectConfig) EffectiveAutoReview(defaults ProjectDefaults) (bool, string) {
	if c.AutoReview {
		return true, "project"
	}
	if c.AutoReviewOverride != nil {
		return *c.AutoReviewOverride, "project"
	}
	if defaults.AutoReviewSet {
		return defaults.AutoReview, "global"
	}
	return false, "default"
}

// EffectiveTrackerIntake resolves the effective tracker-intake configuration for
// a project and reports its precedence source ("project", "global", or "default").
// Explicit project disable (Disabled: true) always wins over global defaults.
func (c ProjectConfig) EffectiveTrackerIntake(defaults ProjectDefaults) (TrackerIntakeConfig, string) {
	if c.TrackerIntake.Disabled {
		return TrackerIntakeConfig{Disabled: true}, "project"
	}
	if c.TrackerIntake.Enabled {
		out := c.TrackerIntake.WithDefaults()
		if out.Provider == "" {
			out.Provider = defaults.TrackerIntakeProvider
		}
		if strings.TrimSpace(out.Assignee) == "" {
			out.Assignee = defaults.TrackerIntakeAssignee
		}
		return out, "project"
	}
	if defaults.TrackerIntakeSet {
		if !defaults.TrackerIntakeEnabled {
			return TrackerIntakeConfig{}, "global"
		}
		out := TrackerIntakeConfig{
			Enabled:  true,
			Provider: c.TrackerIntake.Provider,
			Repo:     c.TrackerIntake.Repo,
			Assignee: c.TrackerIntake.Assignee,
		}
		if out.Provider == "" {
			out.Provider = defaults.TrackerIntakeProvider
		}
		if strings.TrimSpace(out.Assignee) == "" {
			out.Assignee = defaults.TrackerIntakeAssignee
		}
		return out, "global"
	}
	return c.TrackerIntake, "default"
}

// EffectiveWorkerAgent resolves the effective worker harness and its source
// ("quota_primary", "project", "global", or "default").
// When daemon-wide worker quota failover configures a primary target,
// runtime quota routing takes precedence over per-project role overrides.
func (c ProjectConfig) EffectiveWorkerAgent(defaults ProjectDefaults, quotaPrimary AgentHarness) (AgentHarness, string) {
	if quotaPrimary != "" {
		return quotaPrimary, "quota_primary"
	}
	if c.Worker.Harness != "" {
		return c.Worker.Harness, "project"
	}
	if defaults.WorkerAgent != "" {
		return defaults.WorkerAgent, "global"
	}
	return "", "default"
}

// EffectiveOrchestratorAgent resolves the effective orchestrator harness and its
// source ("quota_primary", "project", "global", or "default").
// When daemon-wide orchestrator quota failover configures a primary target,
// runtime quota routing takes precedence over per-project role overrides.
func (c ProjectConfig) EffectiveOrchestratorAgent(defaults ProjectDefaults, quotaPrimary AgentHarness) (AgentHarness, string) {
	if quotaPrimary != "" {
		return quotaPrimary, "quota_primary"
	}
	if c.Orchestrator.Harness != "" {
		return c.Orchestrator.Harness, "project"
	}
	if defaults.OrchestratorAgent != "" {
		return defaults.OrchestratorAgent, "global"
	}
	return "", "default"
}

// EffectiveReviewers resolves the effective reviewer list and its source
// ("quota_primary", "project", "global", "worker_inherited", or "default").
// When daemon-wide reviewer quota failover configures a primary target,
// runtime quota routing takes precedence over per-project reviewer selection.
func (c ProjectConfig) EffectiveReviewers(defaults ProjectDefaults, quotaPrimary ReviewerHarness) ([]ReviewerConfig, string) {
	if quotaPrimary != "" {
		return []ReviewerConfig{{Harness: quotaPrimary}}, "quota_primary"
	}
	if len(c.Reviewers) > 0 {
		out := make([]ReviewerConfig, len(c.Reviewers))
		copy(out, c.Reviewers)
		return out, "project"
	}
	if len(defaults.Reviewers) > 0 {
		out := make([]ReviewerConfig, len(defaults.Reviewers))
		copy(out, defaults.Reviewers)
		return out, "global"
	}
	if h, cfg := c.DefaultWorkerReviewer(); h != "" {
		return []ReviewerConfig{{Harness: h, AgentConfig: cfg}}, "worker_inherited"
	}
	return []ReviewerConfig{{Harness: FallbackReviewerHarness}}, "default"
}
