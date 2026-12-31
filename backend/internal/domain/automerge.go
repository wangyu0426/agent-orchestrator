package domain

import (
	"fmt"
	"strings"
	"time"
)

// AutoMergeConfig is a project's auto-merge policy as stored in its config, the
// boot default under any AutoMergeOverride. Only owner routes write it: generic
// project writes keep whatever is stored, so an agent can neither opt a project
// in nor lift its kill switch.
type AutoMergeConfig struct {
	// Enabled opts the project in. Default off.
	Enabled bool `json:"enabled"`
	// Paused is the kill switch: nothing auto-merges while it is set. Dispatch
	// and review are unaffected.
	Paused bool `json:"paused,omitempty"`
	// RequiredChecks names the CI checks that must pass when they report on the
	// merged head: a skipped one blocks, unlike other checks. One that never
	// reports, such as from a path-filtered workflow, does not block. At least
	// one is needed to enable.
	RequiredChecks []string `json:"requiredChecks,omitempty"`
}

const maxAutoMergeRequiredChecks = 50

// Validate rejects a policy that could not be evaluated.
func (c AutoMergeConfig) Validate() error {
	if len(c.RequiredChecks) > maxAutoMergeRequiredChecks {
		return fmt.Errorf("autoMerge.requiredChecks: at most %d", maxAutoMergeRequiredChecks)
	}
	for i, name := range c.RequiredChecks {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name || len(name) > 255 {
			return fmt.Errorf("autoMerge.requiredChecks[%d]: invalid check name", i)
		}
	}
	if c.Enabled && len(c.RequiredChecks) == 0 {
		return fmt.Errorf("autoMerge.requiredChecks: name at least one check to enable auto-merge")
	}
	return nil
}

// Active reports whether the policy lets the project auto-merge right now.
func (c AutoMergeConfig) Active() bool { return c.Enabled && !c.Paused }

// AutoMergeOverride is what the switch API has set for a project. A set field
// wins over config and survives daemon restarts; a nil one follows config.
type AutoMergeOverride struct {
	ProjectID ProjectID
	// ProjectRegisteredAt ties the override to one registration, so removing a
	// project and adding it again starts from config.
	ProjectRegisteredAt time.Time
	Enabled             *bool
	Paused              *bool
}

// AutoMergeSource says where a switch's current value comes from.
type AutoMergeSource string

// Switch sources.
const (
	AutoMergeSourceDefault AutoMergeSource = "default"
	AutoMergeSourceConfig  AutoMergeSource = "config"
	AutoMergeSourceAPI     AutoMergeSource = "api"
)

// AutoMergeState is the policy in force and where its switches came from.
type AutoMergeState struct {
	AutoMergeConfig
	EnabledSource AutoMergeSource `json:"enabledSource" enum:"default,config,api"`
	PausedSource  AutoMergeSource `json:"pausedSource" enum:"default,config,api"`
}

// EffectiveAutoMerge applies the API override, if it belongs to this
// registration of the project, over the config boot default.
func EffectiveAutoMerge(project ProjectRecord, override AutoMergeOverride) AutoMergeState {
	state := AutoMergeState{EnabledSource: AutoMergeSourceDefault, PausedSource: AutoMergeSourceDefault}
	if project.Config.AutoMerge != nil {
		state.AutoMergeConfig = *project.Config.AutoMerge
		state.EnabledSource, state.PausedSource = AutoMergeSourceConfig, AutoMergeSourceConfig
	}
	if !override.ProjectRegisteredAt.Equal(project.RegisteredAt) {
		return state
	}
	if override.Enabled != nil {
		state.Enabled, state.EnabledSource = *override.Enabled, AutoMergeSourceAPI
	}
	if override.Paused != nil {
		state.Paused, state.PausedSource = *override.Paused, AutoMergeSourceAPI
	}
	return state
}

// AutoMergePolicyChange is the audit record of one owner policy write.
type AutoMergePolicyChange struct {
	ID        string    `json:"id"`
	ProjectID ProjectID `json:"projectId"`
	// Actor is "operator:" and a fingerprint of the token that authorized it.
	Actor string `json:"actor"`
	// Target is what was written: the API switch or the config boot default.
	Target    string         `json:"target" enum:"switch,config"`
	Before    AutoMergeState `json:"before"`
	After     AutoMergeState `json:"after"`
	ChangedAt time.Time      `json:"changedAt"`
}

// AutoMergeGate names one condition a PR must meet to auto-merge.
type AutoMergeGate string

// The auto-merge gates, in the order they are reported.
const (
	// AutoMergeGatePolicy is the project's opt-in and kill switch.
	AutoMergeGatePolicy AutoMergeGate = "policy"
	// AutoMergeGateEligible limits auto-merge to open, same-repository PRs on
	// AO session branches, targeting the default branch.
	AutoMergeGateEligible AutoMergeGate = "eligible"
	// AutoMergeGateHead pins the head that was reviewed.
	AutoMergeGateHead AutoMergeGate = "head"
	// AutoMergeGateCI requires every check reported on that head to be green.
	AutoMergeGateCI AutoMergeGate = "ci"
	// AutoMergeGateReview requires the AO reviewer's approval of that head.
	AutoMergeGateReview AutoMergeGate = "review"
	// AutoMergeGateThreads requires zero unresolved review threads.
	AutoMergeGateThreads AutoMergeGate = "threads"
	// AutoMergeGateCloses requires the PR body to close the session's issue.
	AutoMergeGateCloses AutoMergeGate = "closes_issue"
	// AutoMergeGateMergeable requires no conflicts or branch-protection block.
	AutoMergeGateMergeable AutoMergeGate = "mergeable"
	// AutoMergeGateHold is the owner's label or comment hold.
	AutoMergeGateHold AutoMergeGate = "owner_hold"
)

// AutoMergeGateState is one gate's outcome for one head.
type AutoMergeGateState struct {
	Gate   AutoMergeGate `json:"gate"`
	Passed bool          `json:"passed"`
	Detail string        `json:"detail,omitempty"`
}

// AutoMergeOutcome is what became of one auto-merge attempt.
type AutoMergeOutcome string

// Audit outcomes. An attempt is recorded before the merge call, so a record
// left attempting means the daemon stopped before learning the result.
const (
	AutoMergeAttempting AutoMergeOutcome = "attempting"
	AutoMergeMerged     AutoMergeOutcome = "merged"
	AutoMergeFailed     AutoMergeOutcome = "failed"
	// AutoMergeUnknown is a merge call whose result was lost.
	AutoMergeUnknown AutoMergeOutcome = "unknown"
)

// AutoMergeRecord is the audit record of one auto-merge attempt.
type AutoMergeRecord struct {
	ID             string               `json:"id"`
	ProjectID      ProjectID            `json:"projectId"`
	SessionID      SessionID            `json:"sessionId"`
	PRURL          string               `json:"prUrl"`
	PRNumber       int                  `json:"prNumber"`
	HeadSHA        string               `json:"headSha"`
	Gates          []AutoMergeGateState `json:"gates"`
	Outcome        AutoMergeOutcome     `json:"outcome" enum:"attempting,merged,failed,unknown"`
	MergeCommitSHA string               `json:"mergeCommitSha,omitempty"`
	Error          string               `json:"error,omitempty"`
	CreatedAt      time.Time            `json:"createdAt"`
}

// AutoMergeEvaluation is the latest gate result for one open PR: what the
// review queue shows as the reason it has not merged.
type AutoMergeEvaluation struct {
	PRURL     string               `json:"prUrl"`
	ProjectID ProjectID            `json:"projectId"`
	SessionID SessionID            `json:"sessionId"`
	PRNumber  int                  `json:"prNumber"`
	HeadSHA   string               `json:"headSha"`
	Gates     []AutoMergeGateState `json:"gates"`
	// FailingGate is the first gate that blocked, empty when all passed.
	FailingGate AutoMergeGate `json:"failingGate,omitempty"`
	Detail      string        `json:"detail,omitempty"`
	// Fingerprint identifies the facts this result was computed from. A PR is
	// not evaluated again until they change.
	Fingerprint string    `json:"-"`
	EvaluatedAt time.Time `json:"evaluatedAt"`
}
