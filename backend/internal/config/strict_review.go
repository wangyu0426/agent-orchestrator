package config

import (
	"os"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
)

const (
	// StrictFullReviewEnabledEnv enables the bounded strict full-review pilot
	// selector when explicitly set to "on". Defaults to off.
	StrictFullReviewEnabledEnv = "AO_STRICT_FULL_REVIEW_ENABLED"
	// StrictFullReviewCohortEnv configures comma-separated owner-selected
	// project/PR cohort bindings (<project-id>[@<github-pr-url>]=<source-id>).
	StrictFullReviewCohortEnv = "AO_STRICT_FULL_REVIEW_COHORT"
)

func loadStrictFullReviewPilot() (reviewauthority.StrictPilotConfig, error) {
	var cfg reviewauthority.StrictPilotConfig
	if raw := os.Getenv(StrictFullReviewEnabledEnv); raw != "" {
		enabled, err := parseToggleEnv(StrictFullReviewEnabledEnv, raw)
		if err != nil {
			return reviewauthority.StrictPilotConfig{}, err
		}
		cfg.Enabled = enabled
	}
	if raw := os.Getenv(StrictFullReviewCohortEnv); raw != "" {
		cohort, err := reviewauthority.ParseStrictCohort(raw)
		if err != nil {
			return reviewauthority.StrictPilotConfig{}, err
		}
		cfg.Cohort = cohort
	}
	return cfg, nil
}
